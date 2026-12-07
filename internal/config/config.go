// Package config lê a configuração do ambiente (12-factor).
package config

import (
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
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
}

// devUnsubscribeSecret só vale fora de production (lá UNSUBSCRIBE_SECRET é obrigatório).
const devUnsubscribeSecret = "dev-unsubscribe-secret-nao-use-em-producao"

// devWhatsAppTokenKey só vale fora de production ("dev-whatsapp-key-nao-use-em-prod" em base64).
const devWhatsAppTokenKey = "ZGV2LXdoYXRzYXBwLWtleS1uYW8tdXNlLWVtLXByb2Q="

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
	}
	if c.AppEnv == "" {
		c.AppEnv = "production"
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
	if c.DevSeed, err = parseBool(getenv, "DEV_SEED"); err != nil {
		return c, err
	}
	if c.AutoMigrate, err = parseBool(getenv, "AUTO_MIGRATE"); err != nil {
		return c, err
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
