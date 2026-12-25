// Package messages define a mensagem enviada a um destinatário e seus estados.
package messages

import (
	"errors"
	"time"
)

// Estados de uma mensagem.
const (
	StatusQueued = "queued"
	StatusSent   = "sent"
	StatusFailed = "failed"
	// StatusSuppressed: o destinatário desligou o canal; nada é enviado.
	StatusSuppressed = "suppressed"
	// StatusUnknown: o envio começou e o resultado nunca foi gravado (processo ou
	// banco caiu depois de chamar o provedor). A mensagem pode ter saído; não é
	// reenviada para não duplicar. Final: confira no provedor antes de reenviar.
	StatusUnknown = "unknown"
)

// Canais de envio.
const (
	ChannelEmail    = "email"
	ChannelWhatsApp = "whatsapp"
)

// ErrNotFound indica mensagem inexistente ou de outro cliente.
var ErrNotFound = errors.New("messages: não encontrada")

// Message é um pedido de notificação de um cliente.
type Message struct {
	ID              string
	ClientID        string
	Channel         string
	Recipient       string // endereço efetivo (e-mail ou telefone E.164)
	RecipientID     string // external_id do destinatário cadastrado, se usado
	Template        string
	TemplateVersion int
	Data            map[string]any
	Status          string
	Error           string
	DedupeKey       string     // opcional; única por cliente
	SendAt          *time.Time // agendamento; nil = o quanto antes
	Attempts        int
	ProviderID      string // id da mensagem no provedor (wamid do WhatsApp)
	CreatedAt       time.Time
	SentAt          *time.Time
	DeliveredAt     *time.Time // confirmação de entrega do provedor (WhatsApp)
	ReadAt          *time.Time // confirmação de leitura do provedor (WhatsApp)
	// Traceparent é o contexto W3C do pedido que criou a mensagem: o envio feito
	// pelo worker continua o mesmo rastreio. Não vai para a resposta da API.
	Traceparent string
	// Tracestate é o tracestate W3C que veio junto (repassado sem alteração).
	Tracestate string
}

// MaxDedupeKey é o tamanho máximo de dedupe_key / Idempotency-Key.
const MaxDedupeKey = 128

// MaxSchedule é o quanto send_at pode estar no futuro.
const MaxSchedule = 30 * 24 * time.Hour
