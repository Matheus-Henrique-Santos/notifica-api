// Package optout gera e confere o token do link de descadastro: o destinatário
// desliga um canal sem login, e ninguém forja o link de outra pessoa sem o
// segredo do servidor (HMAC-SHA256).
package optout

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// ErrInvalid indica token adulterado ou malformado.
var ErrInvalid = errors.New("optout: token inválido")

// Target é quem se descadastra e de qual canal.
type Target struct {
	ClientID   string
	ExternalID string
	Channel    string
}

// Signer assina e confere tokens com um segredo.
type Signer struct{ secret []byte }

// NewSigner cria o assinador.
func NewSigner(secret string) Signer { return Signer{secret: []byte(secret)} }

var enc = base64.RawURLEncoding

// Token devolve "payload.assinatura" (base64url, seguro em URL).
func (s Signer) Token(t Target) string {
	payload := []byte(t.ClientID + "\n" + t.ExternalID + "\n" + t.Channel)
	return enc.EncodeToString(payload) + "." + enc.EncodeToString(s.mac(payload))
}

// Verify confere a assinatura em tempo constante e devolve o alvo.
func (s Signer) Verify(token string) (Target, error) {
	p, sig, ok := strings.Cut(token, ".")
	if !ok || len(token) > 1024 {
		return Target{}, ErrInvalid
	}
	payload, err := enc.DecodeString(p)
	if err != nil {
		return Target{}, ErrInvalid
	}
	got, err := enc.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(payload)) {
		return Target{}, ErrInvalid
	}
	parts := strings.Split(string(payload), "\n")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return Target{}, ErrInvalid
	}
	return Target{ClientID: parts[0], ExternalID: parts[1], Channel: parts[2]}, nil
}

func (s Signer) mac(payload []byte) []byte {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte("notifica-optout-v1\n"))
	m.Write(payload)
	return m.Sum(nil)
}
