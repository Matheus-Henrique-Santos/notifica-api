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
)

// ChannelEmail é o único canal por enquanto (WhatsApp e push entram na fase E).
const ChannelEmail = "email"

// ErrNotFound indica mensagem inexistente ou de outro cliente.
var ErrNotFound = errors.New("messages: não encontrada")

// Message é um pedido de notificação de um cliente.
type Message struct {
	ID              string
	ClientID        string
	Channel         string
	Recipient       string // endereço efetivo (e-mail)
	RecipientID     string // external_id do destinatário cadastrado, se usado
	Template        string
	TemplateVersion int
	Data            map[string]any
	Status          string
	Error           string
	DedupeKey       string     // opcional; única por cliente
	SendAt          *time.Time // agendamento; nil = o quanto antes
	Attempts        int
	CreatedAt       time.Time
	SentAt          *time.Time
}

// MaxDedupeKey é o tamanho máximo de dedupe_key / Idempotency-Key.
const MaxDedupeKey = 128

// MaxSchedule é o quanto send_at pode estar no futuro.
const MaxSchedule = 30 * 24 * time.Hour
