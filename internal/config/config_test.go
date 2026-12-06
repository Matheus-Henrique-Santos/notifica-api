package config

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestPadroes(t *testing.T) {
	c, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x"}))
	if err != nil {
		t.Fatal(err)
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
	}
	for _, m := range casos {
		if _, err := Load(env(m)); err == nil {
			t.Errorf("esperava erro para %v", m)
		}
	}
}
