package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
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
		var wa templates.WhatsApp
		if t.WhatsApp != nil {
			wa = *t.WhatsApp
		}
		waParams := wa.Params
		if waParams == nil {
			waParams = []string{}
		}
		var row waRow
		defer func() { row.apply(&saved) }()
		return tx.QueryRow(ctx,
			`INSERT INTO templates (client_id, name, version, subject, body_text, body_html, wa_name, wa_language, wa_params)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			 RETURNING `+templateColumns,
			clientID, t.Name, latest.Version+1, t.Subject, t.Text, t.HTML, wa.Name, wa.Language, waParams,
		).Scan(templateDest(&saved, &row)...)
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
	var row waRow
	err := q.QueryRow(ctx,
		`SELECT `+templateColumns+` FROM templates
		 WHERE client_id = $1 AND name = $2 ORDER BY version DESC LIMIT 1`,
		clientID, name,
	).Scan(templateDest(&t, &row)...)
	row.apply(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return templates.Template{}, templates.ErrNotFound
	}
	if err != nil {
		return templates.Template{}, fmt.Errorf("store: ler template: %w", err)
	}
	return t, nil
}

const templateColumns = `name, version, subject, body_text, body_html, wa_name, wa_language, wa_params, created_at`

// waRow recebe as colunas wa_* e vira Template.WhatsApp (nil quando o template não tem a parte do WhatsApp).
type waRow struct {
	name, language string
	params         []string
}

func (r waRow) apply(t *templates.Template) {
	if r.name == "" {
		t.WhatsApp = nil
		return
	}
	t.WhatsApp = &templates.WhatsApp{Name: r.name, Language: r.language, Params: r.params}
}

func templateDest(t *templates.Template, r *waRow) []any {
	return []any{&t.Name, &t.Version, &t.Subject, &t.Text, &t.HTML, &r.name, &r.language, &r.params, &t.CreatedAt}
}

const messageColumns = `id::text, client_id::text, channel, recipient, template_name, template_version, data,
	status, error, coalesce(dedupe_key, ''), send_at, attempts, coalesce(recipient_external_id, ''),
	coalesce(provider_message_id, ''), created_at, sent_at, delivered_at, read_at`

func scanMessage(row pgx.Row) (messages.Message, error) {
	var m messages.Message
	err := row.Scan(&m.ID, &m.ClientID, &m.Channel, &m.Recipient, &m.Template, &m.TemplateVersion,
		&m.Data, &m.Status, &m.Error, &m.DedupeKey, &m.SendAt, &m.Attempts, &m.RecipientID, &m.ProviderID, &m.CreatedAt, &m.SentAt, &m.DeliveredAt, &m.ReadAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return messages.Message{}, messages.ErrNotFound
	}
	return m, err
}

// EnqueueFunc agenda o envio dentro da transação que grava a mensagem.
type EnqueueFunc func(ctx context.Context, tx pgx.Tx, m messages.Message) error

// InsertMessage grava a mensagem (status queued, ou suppressed quando o
// destinatário desligou o canal — aí sem job) e chama enqueue na MESMA
// transação: ou nascem os dois, ou nenhum. Com DedupeKey já usada pelo cliente,
// devolve a mensagem existente com created=false e não agenda nada (também sob
// concorrência: o índice único parcial decide quem ganha).
func (s *Store) InsertMessage(ctx context.Context, m messages.Message, enqueue EnqueueFunc) (messages.Message, bool, error) {
	if m.Data == nil {
		m.Data = map[string]any{}
	}
	if m.Status == "" {
		m.Status = messages.StatusQueued
	}
	var out messages.Message
	created := false
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		out, err = scanMessage(tx.QueryRow(ctx,
			`INSERT INTO messages (client_id, channel, recipient, template_name, template_version, data, status,
			                       dedupe_key, send_at, recipient_external_id)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, NULLIF($10, ''))
			 ON CONFLICT (client_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING
			 RETURNING `+messageColumns,
			m.ClientID, m.Channel, m.Recipient, m.Template, m.TemplateVersion, m.Data, m.Status,
			m.DedupeKey, m.SendAt, m.RecipientID,
		))
		if errors.Is(err, messages.ErrNotFound) {
			out, err = scanMessage(tx.QueryRow(ctx,
				`SELECT `+messageColumns+` FROM messages WHERE client_id = $1 AND dedupe_key = $2`, m.ClientID, m.DedupeKey))
			return err
		}
		if err != nil {
			return err
		}
		created = true
		if out.Status == messages.StatusSuppressed {
			return s.emit(ctx, tx, webhooks.EventSuppressed, out)
		}
		if out.Status != messages.StatusQueued {
			return nil
		}
		return enqueue(ctx, tx, out)
	})
	if err != nil {
		return messages.Message{}, false, fmt.Errorf("store: gravar mensagem: %w", err)
	}
	return out, created, nil
}

// Delivery traz a mensagem e a versão do template gravada nela (usado pelo worker).
func (s *Store) Delivery(ctx context.Context, id string) (messages.Message, templates.Template, error) {
	var t templates.Template
	var m messages.Message
	var row waRow
	err := s.Pool.QueryRow(ctx,
		`SELECT m.id::text, m.client_id::text, m.channel, m.recipient, COALESCE(m.recipient_external_id, ''), m.data, m.status,
		        t.name, t.version, t.subject, t.body_text, t.body_html, t.wa_name, t.wa_language, t.wa_params
		 FROM messages m JOIN templates t
		   ON t.client_id = m.client_id AND t.name = m.template_name AND t.version = m.template_version
		 WHERE m.id = $1`, id,
	).Scan(&m.ID, &m.ClientID, &m.Channel, &m.Recipient, &m.RecipientID, &m.Data, &m.Status,
		&t.Name, &t.Version, &t.Subject, &t.Text, &t.HTML, &row.name, &row.language, &row.params)
	row.apply(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return messages.Message{}, templates.Template{}, messages.ErrNotFound
	}
	if err != nil {
		return messages.Message{}, templates.Template{}, fmt.Errorf("store: ler entrega: %w", err)
	}
	m.Template, m.TemplateVersion = t.Name, t.Version
	return m, t, nil
}

// RecordAttempt registra uma tentativa de envio. status queued = vai tentar de
// novo; sent e failed são finais (uma mensagem final não volta a mudar) e geram
// o evento message.sent / message.failed na mesma transação.
func (s *Store) RecordAttempt(ctx context.Context, id, status, errText string, attempt int) error {
	return s.recordAttempt(ctx, id, status, errText, "", attempt)
}

// RecordSent marca a mensagem como enviada e guarda o id do provedor (wamid) na
// MESMA transação do evento message.sent: ou fica tudo gravado, ou nada.
func (s *Store) RecordSent(ctx context.Context, id, providerID string, attempt int) error {
	return s.recordAttempt(ctx, id, messages.StatusSent, "", providerID, attempt)
}

func (s *Store) recordAttempt(ctx context.Context, id, status, errText, providerID string, attempt int) error {
	errText = cleanText(errText)
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		m, err := scanMessage(tx.QueryRow(ctx,
			`UPDATE messages SET status = $2, error = $3, attempts = GREATEST(attempts, $4), updated_at = now(),
			        sent_at = CASE WHEN $2 = 'sent' THEN now() END,
			        provider_message_id = COALESCE(NULLIF($5, ''), provider_message_id)
			 WHERE id = $1 AND status = 'queued'
			 RETURNING `+messageColumns,
			id, status, errText, attempt, providerID))
		if errors.Is(err, messages.ErrNotFound) {
			return nil // já finalizada: nada muda, nenhum evento
		}
		if err != nil {
			return err
		}
		switch m.Status {
		case messages.StatusSent:
			return s.emit(ctx, tx, webhooks.EventSent, m)
		case messages.StatusFailed:
			return s.emit(ctx, tx, webhooks.EventFailed, m)
		case messages.StatusSuppressed:
			return s.emit(ctx, tx, webhooks.EventSuppressed, m)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("store: registrar tentativa: %w", err)
	}
	return nil
}

// cleanText deixa um texto que veio de fora (resposta do SMTP, da Meta ou do
// receptor do webhook) aceitável para o PostgreSQL, que recusa UTF-8 inválido e
// U+0000. Sem isso, um "550 Usuário" em Latin-1 impede gravar a falha e a
// mensagem fica queued para sempre.
func cleanText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "?"), "\x00", "?")
}

// MessageByDedupeKey devolve a mensagem que já usou a chave neste cliente.
func (s *Store) MessageByDedupeKey(ctx context.Context, clientID, key string) (messages.Message, error) {
	m, err := scanMessage(s.Pool.QueryRow(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE client_id = $1 AND dedupe_key = $2`, clientID, key))
	if err != nil && !errors.Is(err, messages.ErrNotFound) {
		return messages.Message{}, fmt.Errorf("store: ler mensagem pela dedupe_key: %w", err)
	}
	return m, err
}

// ChannelOptedOut diz se o destinatário cadastrado desligou o canal (descadastro
// ou preferência) — conferido de novo na hora do envio, porque a mensagem pode
// ter ficado na fila (send_at, horário de silêncio, retentativas) depois do pedido.
func (s *Store) ChannelOptedOut(ctx context.Context, clientID, externalID, channel string) (bool, error) {
	var ligado bool
	err := s.Pool.QueryRow(ctx,
		`SELECT CASE $3 WHEN 'email' THEN email_enabled WHEN 'whatsapp' THEN whatsapp_enabled ELSE push_enabled END
		 FROM recipients WHERE client_id = $1 AND external_id = $2`, clientID, externalID, channel).Scan(&ligado)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: ler preferência do destinatário: %w", err)
	}
	return !ligado, nil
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
