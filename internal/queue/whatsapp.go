package queue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

// WhatsAppSender envia uma mensagem do canal whatsapp de um cliente e devolve o id no provedor.
type WhatsAppSender interface {
	Send(ctx context.Context, clientID, messageID string, m whatsapp.Message) (string, error)
}

// AccountStore é o que os drivers precisam do banco.
type AccountStore interface {
	WhatsAppAccount(ctx context.Context, clientID string) (phoneNumberID, sealedToken string, err error)
	AddDevOutbox(ctx context.Context, clientID string, e whatsapp.OutboxEntry) error
}

// CloudWhatsApp envia pela Graph API com as credenciais do cliente (token decifrado só na hora).
type CloudWhatsApp struct {
	Accounts AccountStore
	Sealer   *whatsapp.Sealer
	Cloud    whatsapp.Sender
}

func (c CloudWhatsApp) Send(ctx context.Context, clientID, _ string, m whatsapp.Message) (string, error) {
	id, sealed, err := c.Accounts.WhatsAppAccount(ctx, clientID)
	if err != nil {
		// Sem conta configurada não adianta tentar de novo; erro de banco tenta.
		if errors.Is(err, whatsapp.ErrNoAccount) {
			return "", &whatsapp.Error{Message: "cliente sem conta do WhatsApp configurada (PUT /v1/channels/whatsapp)"}
		}
		return "", err
	}
	if c.Sealer == nil {
		return "", &whatsapp.Error{Message: "servidor sem WHATSAPP_TOKEN_KEY"}
	}
	token, err := c.Sealer.Open(sealed, clientID)
	if err != nil {
		return "", &whatsapp.Error{Message: err.Error()}
	}
	return c.Cloud.Send(ctx, whatsapp.Credentials{PhoneNumberID: id, AccessToken: token}, m)
}

// FakeWhatsApp grava na caixa de saída de desenvolvimento em vez de chamar a Meta.
type FakeWhatsApp struct {
	Accounts AccountStore
}

func (f FakeWhatsApp) Send(ctx context.Context, clientID, messageID string, m whatsapp.Message) (string, error) {
	if err := m.Validate(); err != nil {
		return "", &whatsapp.Error{Message: err.Error()}
	}
	if err := f.Accounts.AddDevOutbox(ctx, clientID, whatsapp.OutboxEntry{
		MessageID: messageID, To: m.To, Template: m.Template, Language: m.Language, Params: m.Params,
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("wamid.fake.%d", time.Now().UnixNano()), nil
}
