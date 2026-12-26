// Package config lê a configuração do ambiente (12-factor).
package config

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config reúne as variáveis de ambiente do serviço.
type Config struct {
	Port        int
	DatabaseURL string
	AppEnv      string
	DevSeed     bool
	AutoMigrate bool

	SMTPHost     string
	SMTPPort     int
	SMTPUsername string
	SMTPPassword string
	MailFrom     string

	// PublicBaseURL monta links públicos (descadastro); UnsubscribeSecret assina esses links.
	PublicBaseURL     string
	UnsubscribeSecret string

	// WhatsApp: driver "cloud" (Graph API da Meta) ou "fake" (caixa de saída local, só fora de production).
	WhatsAppDriver       string
	WhatsAppGraphURL     string
	WhatsAppGraphVersion string
	// WhatsAppTokenKey (32 bytes em base64) cifra os tokens dos clientes; vazio = credenciais desligadas.
	WhatsAppTokenKey string
	// Callback de status da Meta: App Secret (assinatura X-Hub-Signature-256) e
	// verify token do cadastro da URL. Sem App Secret a rota fica desligada.
	WhatsAppAppSecret   string
	WhatsAppVerifyToken string

	// WebhookAllowPrivate aceita webhooks em http:// e rede local (receptor no
	// próprio PC). Padrão true fora de production; recusado em production (SSRF).
	WebhookAllowPrivate bool

	// Fila: envios simultâneos, teto por cliente (sem a variável = metade dos
	// workers; 0 = sem teto) e intervalo da varredura de mensagens presas.
	QueueWorkers          int
	QueueClientMaxRunning int
	QueueSweepInterval    time.Duration
	// QueueAging: prazo para mensagem de prioridade menor passar a normal (0 = desligado).
	QueueAging time.Duration

	// MetricsAddr liga GET /metrics (Prometheus) num listener próprio, para ficar
	// só na rede interna (ex.: ":9464", sem publicar a porta). Vazio = desligado.
	MetricsAddr string
}

// devUnsubscribeSecret só vale fora de production (lá UNSUBSCRIBE_SECRET é obrigatório).
const devUnsubscribeSecret = "dev-unsubscribe-secret-nao-use-em-producao"

// devWhatsAppTokenKey só vale fora de production ("dev-whatsapp-key-nao-use-em-prod" em base64).
const devWhatsAppTokenKey = "ZGV2LXdoYXRzYXBwLWtleS1uYW8tdXNlLWVtLXByb2Q="

// Segredos do callback da Meta usados só fora de production (dev e CI).
const (
	devWhatsAppAppSecret   = "dev-whatsapp-app-secret"
	devWhatsAppVerifyToken = "dev-verify-token"
)

// DevKey é a chave do cliente de desenvolvimento "Matheus" (só com DEV_SEED=true fora de production).
const DevKey = "nt_dev_matheus_123"

// Load lê e valida a configuração usando getenv (os.Getenv em produção; mapa nos testes).
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		Port:        8090,
		DatabaseURL: getenv("DATABASE_URL"),
		AppEnv:      strings.ToLower(strings.TrimSpace(getenv("APP_ENV"))),

		SMTPHost:     orDefault(getenv("SMTP_HOST"), "localhost"),
		SMTPPort:     1025,
		SMTPUsername: getenv("SMTP_USERNAME"),
		SMTPPassword: getenv("SMTP_PASSWORD"),
		MailFrom:     orDefault(getenv("MAIL_FROM"), "notifica-api <nao-responda@notifica.test>"),

		PublicBaseURL:     strings.TrimRight(orDefault(getenv("PUBLIC_BASE_URL"), "http://localhost:8090"), "/"),
		UnsubscribeSecret: getenv("UNSUBSCRIBE_SECRET"),

		WhatsAppDriver:       strings.ToLower(strings.TrimSpace(getenv("WHATSAPP_DRIVER"))),
		WhatsAppGraphURL:     orDefault(getenv("WHATSAPP_GRAPH_URL"), "https://graph.facebook.com"),
		WhatsAppGraphVersion: orDefault(getenv("WHATSAPP_GRAPH_VERSION"), "v23.0"),
		WhatsAppTokenKey:     strings.TrimSpace(getenv("WHATSAPP_TOKEN_KEY")),
		WhatsAppAppSecret:    strings.TrimSpace(getenv("WHATSAPP_APP_SECRET")),
		WhatsAppVerifyToken:  strings.TrimSpace(getenv("WHATSAPP_VERIFY_TOKEN")),
	}
	if c.AppEnv == "" {
		c.AppEnv = "production"
	}
	// Valores fora da lista são recusados ANTES de decidir os padrões: um "prod" ou
	// "producao" digitado errado ligaria os segredos e o driver de desenvolvimento.
	switch c.AppEnv {
	case "production", "local", "development", "test":
	default:
		return c, fmt.Errorf("config: APP_ENV deve ser production, local, development ou test, veio %q", c.AppEnv)
	}
	if p := getenv("PORT"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return c, fmt.Errorf("config: PORT inválida %q", p)
		}
		c.Port = n
	}
	if p := getenv("SMTP_PORT"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return c, fmt.Errorf("config: SMTP_PORT inválida %q", p)
		}
		c.SMTPPort = n
	}
	var err error
	if c.QueueWorkers, err = intRange(getenv, "QUEUE_WORKERS", 10, 1, 500); err != nil {
		return c, err
	}
	if c.QueueClientMaxRunning, err = intRange(getenv, "QUEUE_CLIENT_MAX_RUNNING", max(1, c.QueueWorkers/2), 0, c.QueueWorkers); err != nil {
		return c, err
	}
	c.QueueSweepInterval = 5 * time.Minute
	if v := strings.TrimSpace(getenv("QUEUE_SWEEP_INTERVAL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 10*time.Second || d > 24*time.Hour {
			return c, fmt.Errorf("config: QUEUE_SWEEP_INTERVAL deve ser uma duração entre 10s e 24h (ex.: 5m), veio %q", v)
		}
		c.QueueSweepInterval = d
	}
	c.QueueAging = 5 * time.Minute
	if v := strings.TrimSpace(getenv("QUEUE_AGING")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || (d != 0 && (d < 10*time.Second || d > 24*time.Hour)) {
			return c, fmt.Errorf("config: QUEUE_AGING deve ser 0 (desligado) ou uma duração entre 10s e 24h (ex.: 5m), veio %q", v)
		}
		c.QueueAging = d
	}
	if v := strings.TrimSpace(getenv("METRICS_ADDR")); v != "" {
		_, port, err := net.SplitHostPort(v)
		if n, perr := strconv.Atoi(port); err != nil || perr != nil || n < 1 || n > 65535 {
			return c, fmt.Errorf("config: METRICS_ADDR deve ser host:porta ou :porta (ex.: :9464), veio %q", v)
		}
		if n, _ := strconv.Atoi(port); n == c.Port {
			return c, fmt.Errorf("config: METRICS_ADDR não pode usar a porta da API (%d)", c.Port)
		}
		c.MetricsAddr = v
	}
	if c.DevSeed, err = parseBool(getenv, "DEV_SEED"); err != nil {
		return c, err
	}
	if c.AutoMigrate, err = parseBool(getenv, "AUTO_MIGRATE"); err != nil {
		return c, err
	}
	c.WebhookAllowPrivate = c.AppEnv != "production"
	if strings.TrimSpace(getenv("WEBHOOK_ALLOW_PRIVATE")) != "" {
		if c.WebhookAllowPrivate, err = parseBool(getenv, "WEBHOOK_ALLOW_PRIVATE"); err != nil {
			return c, err
		}
	}
	if c.AppEnv != "production" {
		c.WhatsAppAppSecret = orDefault(c.WhatsAppAppSecret, devWhatsAppAppSecret)
		c.WhatsAppVerifyToken = orDefault(c.WhatsAppVerifyToken, devWhatsAppVerifyToken)
	}
	if c.UnsubscribeSecret == "" && c.AppEnv != "production" {
		c.UnsubscribeSecret = devUnsubscribeSecret
	}
	if c.WhatsAppDriver == "" {
		c.WhatsAppDriver = "fake"
		if c.AppEnv == "production" {
			c.WhatsAppDriver = "cloud"
		}
	}
	if c.WhatsAppTokenKey == "" && c.AppEnv != "production" {
		c.WhatsAppTokenKey = devWhatsAppTokenKey
	}
	return c, c.validate()
}

// FromEnv é Load com as variáveis do processo.
func FromEnv() (Config, error) { return Load(os.Getenv) }

func (c Config) validate() error {
	if c.DatabaseURL == "" {
		return errors.New("config: DATABASE_URL é obrigatória")
	}
	if _, err := mail.ParseAddress(c.MailFrom); err != nil {
		return fmt.Errorf("config: MAIL_FROM inválido %q", c.MailFrom)
	}
	if u, err := url.Parse(c.PublicBaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("config: PUBLIC_BASE_URL inválida %q (ex.: https://notifica.exemplo.com)", c.PublicBaseURL)
	}
	if c.DevSeed && c.AppEnv == "production" {
		return errors.New("config: DEV_SEED=true é recusado com APP_ENV=production (a chave de desenvolvimento é pública)")
	}
	switch {
	case c.WhatsAppDriver != "fake" && c.WhatsAppDriver != "cloud":
		return fmt.Errorf("config: WHATSAPP_DRIVER deve ser cloud ou fake, veio %q", c.WhatsAppDriver)
	case c.WhatsAppDriver == "fake" && c.AppEnv == "production":
		return errors.New("config: WHATSAPP_DRIVER=fake é recusado com APP_ENV=production")
	}
	if c.WebhookAllowPrivate && c.AppEnv == "production" {
		return errors.New("config: WEBHOOK_ALLOW_PRIVATE=true é recusado com APP_ENV=production (webhooks para a rede interna abrem SSRF)")
	}
	if len(c.UnsubscribeSecret) < 32 {
		return errors.New("config: UNSUBSCRIBE_SECRET deve ter ao menos 32 caracteres (obrigatório em production)")
	}
	return nil
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// intRange lê um inteiro opcional entre lo e hi (vazio = def).
func intRange(getenv func(string) string, name string, def, lo, hi int) (int, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("config: %s deve ser um inteiro entre %d e %d, veio %q", name, lo, hi, v)
	}
	return n, nil
}

func parseBool(getenv func(string) string, name string) (bool, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("config: %s deve ser true/false, veio %q", name, v)
	}
	return b, nil
}
