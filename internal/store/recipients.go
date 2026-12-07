package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
)

const recipientColumns = `external_id, email, phone, timezone, email_enabled, whatsapp_enabled, push_enabled,
	quiet_start, quiet_end, created_at, updated_at`

func scanRecipient(row pgx.Row) (recipients.Recipient, error) {
	var r recipients.Recipient
	var qs, qe *int16
	err := row.Scan(&r.ExternalID, &r.Email, &r.Phone, &r.Timezone, &r.Channels.Email, &r.Channels.WhatsApp,
		&r.Channels.Push, &qs, &qe, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return recipients.Recipient{}, recipients.ErrNotFound
	}
	if err != nil {
		return recipients.Recipient{}, fmt.Errorf("store: ler destinatário: %w", err)
	}
	if qs != nil && qe != nil {
		r.Quiet = &recipients.QuietHours{Start: recipients.Clock(*qs), End: recipients.Clock(*qe)}
	}
	return r, nil
}

// UpsertRecipient cria ou atualiza contatos e fuso (preferências ficam como estão).
func (s *Store) UpsertRecipient(ctx context.Context, clientID string, r recipients.Recipient) (recipients.Recipient, bool, error) {
	var created bool
	var out recipients.Recipient
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		out, err = scanRecipient(tx.QueryRow(ctx,
			`INSERT INTO recipients (client_id, external_id, email, phone, timezone) VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (client_id, external_id) DO UPDATE
			   SET email = EXCLUDED.email, phone = EXCLUDED.phone, timezone = EXCLUDED.timezone, updated_at = now()
			 RETURNING `+recipientColumns,
			clientID, r.ExternalID, r.Email, r.Phone, r.Timezone))
		if err != nil {
			return err
		}
		// created_at = updated_at só na inserção.
		created = out.CreatedAt.Equal(out.UpdatedAt)
		return nil
	})
	return out, created, err
}

// Recipient devolve o destinatário do cliente.
func (s *Store) Recipient(ctx context.Context, clientID, externalID string) (recipients.Recipient, error) {
	return scanRecipient(s.Pool.QueryRow(ctx,
		`SELECT `+recipientColumns+` FROM recipients WHERE client_id = $1 AND external_id = $2`, clientID, externalID))
}

// UpdatePreferences aplica só os campos presentes no patch, num único UPDATE: um descadastro
// que chega ao mesmo tempo (DisableChannel) não é desfeito por quem alterou outro campo.
func (s *Store) UpdatePreferences(ctx context.Context, clientID, externalID string, p recipients.PreferencesPatch) (recipients.Recipient, error) {
	var qs, qe *int16
	if p.Quiet != nil {
		a, b := int16(p.Quiet.Start), int16(p.Quiet.End)
		qs, qe = &a, &b
	}
	return scanRecipient(s.Pool.QueryRow(ctx,
		`UPDATE recipients SET
		        email_enabled    = COALESCE($3::boolean, email_enabled),
		        whatsapp_enabled = COALESCE($4::boolean, whatsapp_enabled),
		        push_enabled     = COALESCE($5::boolean, push_enabled),
		        quiet_start = CASE WHEN $6::boolean THEN $7::smallint ELSE quiet_start END,
		        quiet_end   = CASE WHEN $6::boolean THEN $8::smallint ELSE quiet_end END,
		        updated_at = now()
		 WHERE client_id = $1 AND external_id = $2 RETURNING `+recipientColumns,
		clientID, externalID, p.Email, p.WhatsApp, p.Push, p.SetQuiet, qs, qe))
}

// DisableChannel desliga um canal (link de descadastro). Idempotente.
func (s *Store) DisableChannel(ctx context.Context, clientID, externalID, channel string) (recipients.Recipient, error) {
	col := map[string]string{
		recipients.ChannelEmail: "email_enabled", recipients.ChannelWhatsApp: "whatsapp_enabled", recipients.ChannelPush: "push_enabled",
	}[channel]
	if col == "" {
		return recipients.Recipient{}, recipients.ErrNotFound
	}
	return scanRecipient(s.Pool.QueryRow(ctx,
		`UPDATE recipients SET `+col+` = false, updated_at = now()
		 WHERE client_id = $1 AND external_id = $2 RETURNING `+recipientColumns, clientID, externalID))
}

// ClientName devolve o nome do cliente (página de descadastro).
func (s *Store) ClientName(ctx context.Context, clientID string) (string, error) {
	var n string
	err := s.Pool.QueryRow(ctx, `SELECT name FROM api_clients WHERE id = $1`, clientID).Scan(&n)
	return n, err
}
