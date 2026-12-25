// Package webhooks avisa os sistemas clientes quando o status de uma mensagem
// muda (enviada, falhou, suprimida, entregue, lida).
//
// Cada evento vira uma entrega por webhook inscrito, gravada na MESMA transação
// que muda a mensagem; o envio sai pela fila (River) com backoff. O corpo é
// assinado com HMAC-SHA256 no cabeçalho Notifica-Signature: t=<unix>,v1=<hex>,
// calculado sobre "t.corpo" com o segredo whsec_ do webhook — o mesmo formato
// usado pelo doc-forge e pela agenda-api.
package webhooks

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Eventos de mensagem.
const (
	EventSent       = "message.sent"
	EventFailed     = "message.failed"
	EventSuppressed = "message.suppressed"
	EventDelivered  = "message.delivered" // confirmação do provedor (WhatsApp)
	EventRead       = "message.read"      // confirmação de leitura (WhatsApp)
	// EventUnknown: o envio ficou sem resultado por mais de um dia e virou unknown.
	EventUnknown = "message.unknown"
)

// Events lista os eventos aceitos na inscrição.
var Events = []string{EventSent, EventFailed, EventSuppressed, EventDelivered, EventRead, EventUnknown}

// Cabeçalhos enviados em cada entrega.
const (
	SignatureHeader = "Notifica-Signature"
	EventHeader     = "Notifica-Event"
	DeliveryHeader  = "Notifica-Delivery"
)

// MaxAttempts é o total de tentativas de uma entrega antes de virar failed.
const MaxAttempts = 8

// Tolerance é a janela padrão para aceitar a assinatura (proteção contra replay).
const Tolerance = 5 * time.Minute

// Estados de uma entrega.
const (
	DeliveryPending   = "pending"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
)

// ErrNotFound indica webhook inexistente, removido ou de outro cliente.
var ErrNotFound = errors.New("webhooks: não encontrado")

// Webhook é a inscrição de um cliente para receber eventos numa URL.
type Webhook struct {
	ID        string
	ClientID  string
	URL       string
	Events    []string
	Secret    string // whsec_…; só é mostrado na criação
	CreatedAt time.Time
}

// Delivery é uma tentativa (com retentativas) de entregar um evento a um webhook.
type Delivery struct {
	ID             string
	WebhookID      string
	EventID        string
	EventType      string
	Payload        []byte
	Status         string
	Attempts       int
	LastStatusCode *int
	LastError      string
	CreatedAt      time.Time
	DeliveredAt    *time.Time
}

// ValidEvent diz se o evento existe.
func ValidEvent(e string) bool { return slices.Contains(Events, e) }

// NewSecret gera o segredo de assinatura (whsec_ + 32 bytes aleatórios).
func NewSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("webhooks: gerar segredo: %w", err)
	}
	return "whsec_" + base64.RawURLEncoding.EncodeToString(b), nil
}

// Sign monta o valor do cabeçalho Notifica-Signature.
func Sign(secret string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	return "t=" + ts + ",v1=" + mac(secret, ts, body)
}

func mac(secret, ts string, body []byte) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(ts))
	h.Write([]byte("."))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// Erros de verificação.
var (
	ErrBadSignature = errors.New("webhooks: assinatura inválida")
	ErrExpired      = errors.New("webhooks: assinatura fora da janela de tempo")
)

// Verify confere o cabeçalho recebido (como o sistema cliente deve fazer):
// HMAC em tempo constante e timestamp dentro da tolerância.
func Verify(secret, header string, body []byte, now time.Time, tolerance time.Duration) error {
	var ts string
	var sigs []string
	for part := range strings.SplitSeq(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return ErrBadSignature
	}
	if d := now.Sub(time.Unix(sec, 0)); d > tolerance || d < -tolerance {
		return ErrExpired
	}
	want := mac(secret, ts, body)
	for _, s := range sigs {
		if hmac.Equal([]byte(s), []byte(want)) {
			return nil
		}
	}
	return ErrBadSignature
}

// Event é o corpo JSON entregue ao webhook.
type Event struct {
	ID        string      `json:"id"`
	Type      string      `json:"type"`
	CreatedAt time.Time   `json:"createdAt"`
	Data      MessageData `json:"data"`
}

// MessageData é o retrato da mensagem no momento do evento.
type MessageData struct {
	ID                string     `json:"id"`
	Channel           string     `json:"channel"`
	To                string     `json:"to"`
	Recipient         string     `json:"recipient,omitempty"`
	Template          string     `json:"template"`
	TemplateVersion   int        `json:"templateVersion"`
	Status            string     `json:"status"`
	Error             string     `json:"error,omitempty"`
	DedupeKey         string     `json:"dedupeKey,omitempty"`
	Attempts          int        `json:"attempts"`
	ProviderMessageID string     `json:"providerMessageId,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	SentAt            *time.Time `json:"sentAt,omitempty"`
	DeliveredAt       *time.Time `json:"deliveredAt,omitempty"`
	ReadAt            *time.Time `json:"readAt,omitempty"`
}
