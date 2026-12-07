package whatsapp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Sealer cifra o token de acesso de cada cliente em repouso (AES-256-GCM).
// O id do cliente entra como dado associado: um token copiado para a linha de
// outro cliente não abre.
type Sealer struct{ aead cipher.AEAD }

const sealPrefix = "v1:"

// NewSealer recebe a chave do servidor em base64 (32 bytes, ex.: openssl rand -base64 32).
func NewSealer(keyB64 string) (*Sealer, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyB64))
	if err != nil || len(key) != 32 {
		return nil, errors.New("whatsapp: WHATSAPP_TOKEN_KEY deve ser 32 bytes em base64 (openssl rand -base64 32)")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead}, nil
}

// Seal cifra o token (nonce aleatório a cada chamada).
func (s *Sealer) Seal(token, clientID string) (string, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := s.aead.Seal(nonce, nonce, []byte(token), []byte(clientID))
	return sealPrefix + base64.StdEncoding.EncodeToString(out), nil
}

// Open decifra; falha se o texto foi adulterado, é de outro cliente ou de outra chave.
func (s *Sealer) Open(sealed, clientID string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, sealPrefix))
	if !strings.HasPrefix(sealed, sealPrefix) || err != nil || len(raw) < s.aead.NonceSize() {
		return "", errors.New("whatsapp: token cifrado em formato inválido")
	}
	n := s.aead.NonceSize()
	plain, err := s.aead.Open(nil, raw[:n], raw[n:], []byte(clientID))
	if err != nil {
		return "", fmt.Errorf("whatsapp: não foi possível decifrar o token (chave trocada ou dado adulterado)")
	}
	return string(plain), nil
}
