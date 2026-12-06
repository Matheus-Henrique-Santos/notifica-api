// Package config lê a configuração do ambiente (12-factor).
package config

import (
	"errors"
	"fmt"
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
}

// DevKey é a chave do cliente de desenvolvimento "Matheus" (só com DEV_SEED=true fora de production).
const DevKey = "nt_dev_matheus_123"

// Load lê e valida a configuração usando getenv (os.Getenv em produção; mapa nos testes).
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		Port:        8090,
		DatabaseURL: getenv("DATABASE_URL"),
		AppEnv:      strings.ToLower(strings.TrimSpace(getenv("APP_ENV"))),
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
	var err error
	if c.DevSeed, err = parseBool(getenv, "DEV_SEED"); err != nil {
		return c, err
	}
	if c.AutoMigrate, err = parseBool(getenv, "AUTO_MIGRATE"); err != nil {
		return c, err
	}
	return c, c.validate()
}

// FromEnv é Load com as variáveis do processo.
func FromEnv() (Config, error) { return Load(os.Getenv) }

func (c Config) validate() error {
	if c.DatabaseURL == "" {
		return errors.New("config: DATABASE_URL é obrigatória")
	}
	if c.DevSeed && c.AppEnv == "production" {
		return errors.New("config: DEV_SEED=true é recusado com APP_ENV=production (a chave de desenvolvimento é pública)")
	}
	return nil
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
