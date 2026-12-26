package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestPadroes(t *testing.T) {
	segredo := strings.Repeat("s", 32)
	c, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "UNSUBSCRIBE_SECRET": segredo}))
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicBaseURL != "http://localhost:8090" || c.UnsubscribeSecret != segredo {
		t.Fatalf("links públicos: %+v", c)
	}
	if c.Port != 8090 || c.AppEnv != "production" || c.DevSeed || c.AutoMigrate || c.SMTPHost != "localhost" || c.SMTPPort != 1025 {
		t.Fatalf("padrões inesperados: %+v", c)
	}
}

func TestDevSeedRecusadoEmProducao(t *testing.T) {
	for _, appEnv := range []string{"", "production", " Production "} {
		_, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "DEV_SEED": "true", "APP_ENV": appEnv}))
		if err == nil || !strings.Contains(err.Error(), "DEV_SEED") {
			t.Fatalf("APP_ENV=%q: esperava recusa do DEV_SEED, veio %v", appEnv, err)
		}
	}
}

func TestDevSeedEmLocal(t *testing.T) {
	c, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "DEV_SEED": "true", "APP_ENV": "local", "PORT": "9000"}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.DevSeed || c.Port != 9000 {
		t.Fatalf("config inesperada: %+v", c)
	}
}

func TestErros(t *testing.T) {
	casos := []map[string]string{
		{},
		{"DATABASE_URL": "postgres://x", "PORT": "abc"},
		{"DATABASE_URL": "postgres://x", "PORT": "70000"},
		{"DATABASE_URL": "postgres://x", "AUTO_MIGRATE": "talvez"},
		{"DATABASE_URL": "postgres://x", "SMTP_PORT": "0"},
		{"DATABASE_URL": "postgres://x", "MAIL_FROM": "sem arroba"},
		{"DATABASE_URL": "postgres://x", "QUEUE_WORKERS": "0"},
		{"DATABASE_URL": "postgres://x", "QUEUE_WORKERS": "4", "QUEUE_CLIENT_MAX_RUNNING": "5"},
		{"DATABASE_URL": "postgres://x", "QUEUE_SWEEP_INTERVAL": "1s"},
		{"DATABASE_URL": "postgres://x", "QUEUE_SWEEP_INTERVAL": "cinco"},
	}
	for _, m := range casos {
		if _, err := Load(env(m)); err == nil {
			t.Errorf("esperava erro para %v", m)
		}
	}
}

func TestSegredoDoDescadastro(t *testing.T) {
	// Em production é obrigatório (e longo); fora dela há um padrão de desenvolvimento.
	for _, v := range []string{"", "curto"} {
		if _, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "UNSUBSCRIBE_SECRET": v})); err == nil || !strings.Contains(err.Error(), "UNSUBSCRIBE_SECRET") {
			t.Fatalf("segredo %q aceito em production: %v", v, err)
		}
	}
	c, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "APP_ENV": "local"}))
	if err != nil || len(c.UnsubscribeSecret) < 32 {
		t.Fatalf("padrão local: %v", err)
	}
	if _, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "APP_ENV": "local", "PUBLIC_BASE_URL": "notifica.exemplo.com"})); err == nil {
		t.Fatal("aceitou PUBLIC_BASE_URL sem esquema")
	}
}

func TestWebhooksERedeInterna(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://x", "UNSUBSCRIBE_SECRET": strings.Repeat("s", 32)}
	c, err := Load(env(base))
	if err != nil || c.WebhookAllowPrivate {
		t.Fatalf("production deve recusar rede interna por padrão: %v %v", c.WebhookAllowPrivate, err)
	}
	if c.WhatsAppAppSecret != "" || c.WhatsAppVerifyToken != "" {
		t.Fatal("segredos de desenvolvimento da Meta vazaram para production")
	}
	prod := map[string]string{"WEBHOOK_ALLOW_PRIVATE": "true"}
	for k, v := range base {
		prod[k] = v
	}
	if _, err := Load(env(prod)); err == nil || !strings.Contains(err.Error(), "WEBHOOK_ALLOW_PRIVATE") {
		t.Fatalf("WEBHOOK_ALLOW_PRIVATE=true aceito em production: %v", err)
	}
	local, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "APP_ENV": "local"}))
	if err != nil || !local.WebhookAllowPrivate || local.WhatsAppAppSecret == "" || local.WhatsAppVerifyToken == "" {
		t.Fatalf("padrões locais: %+v %v", local, err)
	}
}

func TestAppEnvDesconhecidoRecusado(t *testing.T) {
	for _, appEnv := range []string{"prod", "producao", "staging", "dev"} {
		_, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "APP_ENV": appEnv}))
		if err == nil || !strings.Contains(err.Error(), "APP_ENV") {
			t.Fatalf("APP_ENV=%q: esperava recusa, veio %v", appEnv, err)
		}
	}
	for _, appEnv := range []string{"local", "development", "test"} {
		if _, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x", "APP_ENV": appEnv})); err != nil {
			t.Fatalf("APP_ENV=%q: %v", appEnv, err)
		}
	}
}

func TestFila(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://x", "UNSUBSCRIBE_SECRET": strings.Repeat("s", 32)}
	c, err := Load(env(base))
	if err != nil {
		t.Fatal(err)
	}
	if c.QueueWorkers != 10 || c.QueueClientMaxRunning != 5 || c.QueueSweepInterval.String() != "5m0s" {
		t.Fatalf("padrões da fila: %+v", c)
	}
	base["QUEUE_WORKERS"], base["QUEUE_CLIENT_MAX_RUNNING"], base["QUEUE_SWEEP_INTERVAL"] = "20", "3", "30s"
	if c, err = Load(env(base)); err != nil || c.QueueWorkers != 20 || c.QueueClientMaxRunning != 3 || c.QueueSweepInterval.String() != "30s" {
		t.Fatalf("fila configurada: %+v %v", c, err)
	}
	// 0 explícito desliga o teto por cliente (não é "use o padrão").
	base["QUEUE_CLIENT_MAX_RUNNING"] = "0"
	if c, err = Load(env(base)); err != nil || c.QueueClientMaxRunning != 0 {
		t.Fatalf("QUEUE_CLIENT_MAX_RUNNING=0: %+v %v", c, err)
	}
	// Envelhecimento: 5 min por padrão, 0 desliga, fora da faixa é recusado.
	if c.QueueAging != 5*time.Minute {
		t.Fatalf("QUEUE_AGING padrão: %s", c.QueueAging)
	}
	for v, want := range map[string]time.Duration{"0": 0, "2m": 2 * time.Minute} {
		base["QUEUE_AGING"] = v
		if c, err = Load(env(base)); err != nil || c.QueueAging != want {
			t.Fatalf("QUEUE_AGING=%s: %s %v", v, c.QueueAging, err)
		}
	}
	for _, v := range []string{"5s", "25h", "cinco"} {
		base["QUEUE_AGING"] = v
		if _, err = Load(env(base)); err == nil || !strings.Contains(err.Error(), "QUEUE_AGING") {
			t.Fatalf("QUEUE_AGING=%s deveria ser recusado: %v", v, err)
		}
	}
	delete(base, "QUEUE_AGING")
	// Sem a variável, um único worker ainda tem teto 1.
	delete(base, "QUEUE_CLIENT_MAX_RUNNING")
	base["QUEUE_WORKERS"] = "1"
	if c, err = Load(env(base)); err != nil || c.QueueClientMaxRunning != 1 {
		t.Fatalf("padrão com 1 worker: %+v %v", c, err)
	}
}

func TestMetricsAddr(t *testing.T) {
	segredo := strings.Repeat("s", 32)
	base := func(v string) map[string]string {
		return map[string]string{"DATABASE_URL": "postgres://x", "UNSUBSCRIBE_SECRET": segredo, "METRICS_ADDR": v}
	}
	c, err := Load(env(base("")))
	if err != nil || c.MetricsAddr != "" {
		t.Fatalf("padrão deveria ser desligado: %q %v", c.MetricsAddr, err)
	}
	for _, ok := range []string{":9464", "0.0.0.0:9464", "127.0.0.1:9100"} {
		if c, err := Load(env(base(ok))); err != nil || c.MetricsAddr != ok {
			t.Errorf("METRICS_ADDR=%q: %q %v", ok, c.MetricsAddr, err)
		}
	}
	for _, bad := range []string{"9464", ":0", ":http", "host:", ":8090", ":70000"} {
		if _, err := Load(env(base(bad))); err == nil || !strings.Contains(err.Error(), "METRICS_ADDR") {
			t.Errorf("METRICS_ADDR=%q deveria ser recusado, veio %v", bad, err)
		}
	}
}
