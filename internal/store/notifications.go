package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
)

// SaveTemplate grava uma versão nova se o conteúdo mudou; se for igual à última,
// devolve a última (created=false). Uma trava por cliente+nome serializa PUTs
// concorrentes do mesmo template.
func (s *Store) SaveTemplate(ctx context.Context, clientID string, t templates.Template) (templates.Template, bool, error) {
	var saved templates.Template
	created := false
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1 || '/' || $2, 0))`, clientID, t.Name); err != nil {
			return err
		}
		latest, err := latestTemplate(ctx, tx, clientID, t.Name)
		switch {
		case err == nil && latest.SameContent(t):
			saved = latest
			return nil
		case err != nil && !errors.Is(err, templates.ErrNotFound):
			return err
		}
		created = true
		return tx.QueryRow(ctx,
			`INSERT INTO templates (client_id, name, version, subject, body_text, body_html)
			 VALUES ($1, $2, $3, $4, $5, $6)
			 RETURNING name, version, subject, body_text, body_html, created_at`,
			clientID, t.Name, latest.Version+1, t.Subject, t.Text, t.HTML,
		).Scan(&saved.Name, &saved.Version, &saved.Subject, &saved.Text, &saved.HTML, &saved.CreatedAt)
	})
	if err != nil {
		return templates.Template{}, false, fmt.Errorf("store: salvar template: %w", err)
	}
	return saved, created, nil
}

// LatestTemplate devolve a versão mais recente do template do cliente.
func (s *Store) LatestTemplate(ctx context.Context, clientID, name string) (templates.Template, error) {
	return latestTemplate(ctx, s.Pool, clientID, name)
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func latestTemplate(ctx context.Context, q querier, clientID, name string) (templates.Template, error) {
	var t templates.Template
	err := q.QueryRow(ctx,
		`SELECT name, version, subject, body_text, body_html, created_at FROM templates
		 WHERE client_id = $1 AND name = $2 ORDER BY version DESC LIMIT 1`,
		clientID, name,
	).Scan(&t.Name, &t.Version, &t.Subject, &t.Text, &t.HTML, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return templates.Template{}, templates.ErrNotFound
	}
	if err != nil {
		return templates.Template{}, fmt.Errorf("store: ler template: %w", err)
	}
	return t, nil
}

const messageColumns = `id::text, client_id::text, channel, recipient, template_name, template_version, data, status, error, created_at, sent_at`

func scanMessage(row pgx.Row) (messages.Message, error) {
	var m messages.Message
	err := row.Scan(&m.ID, &m.ClientID, &m.Channel, &m.Recipient, &m.Template, &m.TemplateVersion,
		&m.Data, &m.Status, &m.Error, &m.CreatedAt, &m.SentAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return messages.Message{}, messages.ErrNotFound
	}
	return m, err
}

// CreateMessage grava o pedido (status queued).
func (s *Store) CreateMessage(ctx context.Context, m messages.Message) (messages.Message, error) {
	if m.Data == nil {
		m.Data = map[string]any{}
	}
	out, err := scanMessage(s.Pool.QueryRow(ctx,
		`INSERT INTO messages (client_id, channel, recipient, template_name, template_version, data, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+messageColumns,
		m.ClientID, m.Channel, m.Recipient, m.Template, m.TemplateVersion, m.Data, m.Status,
	))
	if err != nil {
		return messages.Message{}, fmt.Errorf("store: gravar mensagem: %w", err)
	}
	return out, nil
}

// FinishMessage registra o resultado do envio.
func (s *Store) FinishMessage(ctx context.Context, clientID, id, status, errText string) (messages.Message, error) {
	m, err := scanMessage(s.Pool.QueryRow(ctx,
		`UPDATE messages SET status = $3, error = $4,
		        sent_at = CASE WHEN $3 = 'sent' THEN now() END
		 WHERE id = $1 AND client_id = $2 RETURNING `+messageColumns,
		id, clientID, status, errText,
	))
	if err != nil && !errors.Is(err, messages.ErrNotFound) {
		return messages.Message{}, fmt.Errorf("store: atualizar mensagem: %w", err)
	}
	return m, err
}

// MessageByID devolve a mensagem se ela for do cliente.
func (s *Store) MessageByID(ctx context.Context, clientID, id string) (messages.Message, error) {
	m, err := scanMessage(s.Pool.QueryRow(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = $1 AND client_id = $2`, id, clientID))
	if err != nil && !errors.Is(err, messages.ErrNotFound) {
		return messages.Message{}, fmt.Errorf("store: ler mensagem: %w", err)
	}
	return m, err
}
