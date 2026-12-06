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
)

// ChannelEmail é o único canal da fase B (WhatsApp e push entram na fase E).
const ChannelEmail = "email"

// ErrNotFound indica mensagem inexistente ou de outro cliente.
var ErrNotFound = errors.New("messages: não encontrada")

// Message é um pedido de notificação de um cliente.
type Message struct {
	ID              string
	ClientID        string
	Channel         string
	Recipient       string
	Template        string
	TemplateVersion int
	Data            map[string]any
	Status          string
	Error           string
	CreatedAt       time.Time
	SentAt          *time.Time
}
