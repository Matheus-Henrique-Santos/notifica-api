package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

// SetWhatsAppAccount grava (ou troca) o número remetente e o token cifrado do cliente.
func (s *Store) SetWhatsAppAccount(ctx context.Context, clientID, phoneNumberID, sealedToken string) error {
	_, err := s.Pool.Exec(ctx,
		`INSERT INTO whatsapp_accounts (client_id, phone_number_id, token_sealed) VALUES ($1, $2, $3)
		 ON CONFLICT (client_id) DO UPDATE SET phone_number_id = EXCLUDED.phone_number_id,
		        token_sealed = EXCLUDED.token_sealed, updated_at = now()`,
		clientID, phoneNumberID, sealedToken)
	if err != nil {
		return fmt.Errorf("store: salvar conta do WhatsApp: %w", err)
	}
	return nil
}

// WhatsAppAccount devolve o número e o token ainda cifrado (whatsapp.ErrNoAccount se não houver).
func (s *Store) WhatsAppAccount(ctx context.Context, clientID string) (string, string, error) {
	var id, sealed string
	err := s.Pool.QueryRow(ctx,
		`SELECT phone_number_id, token_sealed FROM whatsapp_accounts WHERE client_id = $1`, clientID,
	).Scan(&id, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", whatsapp.ErrNoAccount
	}
	if err != nil {
		return "", "", fmt.Errorf("store: ler conta do WhatsApp: %w", err)
	}
	return id, sealed, nil
}

// AddDevOutbox registra o "envio" do driver fake.
func (s *Store) AddDevOutbox(ctx context.Context, clientID string, e whatsapp.OutboxEntry) error {
	params := e.Params
	if params == nil {
		params = []string{}
	}
	_, err := s.Pool.Exec(ctx,
		`INSERT INTO whatsapp_dev_outbox (client_id, message_id, recipient, template, language, params)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		clientID, e.MessageID, e.To, e.Template, e.Language, params)
	if err != nil {
		return fmt.Errorf("store: gravar caixa de saída: %w", err)
	}
	return nil
}

// DevOutbox lista os envios do driver fake do cliente, mais novos primeiro.
func (s *Store) DevOutbox(ctx context.Context, clientID string, limit int) ([]whatsapp.OutboxEntry, error) {
	rows, err := s.Pool.Query(ctx,
		`SELECT message_id::text, recipient, template, language, params, created_at FROM whatsapp_dev_outbox
		 WHERE client_id = $1 ORDER BY id DESC LIMIT $2`, clientID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: ler caixa de saída: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (whatsapp.OutboxEntry, error) {
		var e whatsapp.OutboxEntry
		err := r.Scan(&e.MessageID, &e.To, &e.Template, &e.Language, &e.Params, &e.CreatedAt)
		return e, err
	})
}

// SetProviderID guarda o id da mensagem no provedor (wamid).
func (s *Store) SetProviderID(ctx context.Context, messageID, providerID string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE messages SET provider_message_id = $2 WHERE id = $1`, messageID, providerID)
	if err != nil {
		return fmt.Errorf("store: gravar id do provedor: %w", err)
	}
	return nil
}
