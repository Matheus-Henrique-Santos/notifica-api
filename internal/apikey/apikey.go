// Package apikey gera, valida o formato e calcula o hash das chaves de API.
//
// A chave só é mostrada ao cliente uma vez; o banco guarda apenas o SHA-256
// (a busca é por igualdade do hash, então não há comparação de segredo em
// tempo variável) e um prefixo curto para identificação em logs e telas.
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// Prefix identifica chaves deste serviço (ag_ = agenda, df_ = doc-forge, lg_ = ledger).
const Prefix = "nt_"

const (
	minLen     = len(Prefix) + 12
	maxLen     = 128
	displayLen = 12
)

// ErrMalformed indica que o texto não tem o formato de uma chave do serviço.
var ErrMalformed = errors.New("apikey: formato inválido")

// Generate cria uma chave nova com 192 bits aleatórios.
func Generate() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return Prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// Validate confere prefixo, tamanho e alfabeto (base64url e '_').
func Validate(key string) error {
	if !strings.HasPrefix(key, Prefix) || len(key) < minLen || len(key) > maxLen {
		return ErrMalformed
	}
	for _, c := range key[len(Prefix):] {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
		if !ok {
			return ErrMalformed
		}
	}
	return nil
}

// Hash devolve o SHA-256 da chave, que é o que vai para o banco.
func Hash(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// Display devolve o começo da chave para exibição (nunca a chave inteira).
func Display(key string) string {
	if len(key) <= displayLen {
		return key
	}
	return key[:displayLen]
}

// FromAuthorization extrai a chave de um cabeçalho "Authorization: Bearer nt_...".
func FromAuthorization(header string) (string, error) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", ErrMalformed
	}
	token = strings.TrimSpace(token)
	if err := Validate(token); err != nil {
		return "", err
	}
	return token, nil
}
