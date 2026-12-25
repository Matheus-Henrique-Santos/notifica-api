package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/tracing"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

// DeliveryScheduler agenda o envio das entregas de webhook dentro da transação
// que as criou (o job só existe se o evento existir).
type DeliveryScheduler func(ctx context.Context, tx pgx.Tx, deliveryIDs []string) error

// SetDeliveryScheduler liga o agendamento das entregas (chamado por queue.New,
// antes de o servidor aceitar requisições).
func (s *Store) SetDeliveryScheduler(f DeliveryScheduler) { s.deliveries = f }

// emit grava uma entrega por webhook ativo do dono da mensagem inscrito no
// evento e agenda o envio — tudo na transação da mudança de status.
func (s *Store) emit(ctx context.Context, tx pgx.Tx, eventType string, m messages.Message) error {
	var eventID string
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text, now()`).Scan(&eventID, &now); err != nil {
		return err
	}
	payload, err := json.Marshal(webhooks.Event{
		ID: eventID, Type: eventType, CreatedAt: now.UTC(),
		Data: webhooks.MessageData{
			ID: m.ID, Channel: m.Channel, To: m.Recipient, Recipient: m.RecipientID,
			Template: m.Template, TemplateVersion: m.TemplateVersion, Status: m.Status, Error: m.Error,
			DedupeKey: m.DedupeKey, Attempts: m.Attempts, ProviderMessageID: m.ProviderID,
			CreatedAt: m.CreatedAt, SentAt: m.SentAt, DeliveredAt: m.DeliveredAt, ReadAt: m.ReadAt,
		},
	})
	if err != nil {
		return err
	}
	trace := eventTrace(ctx, m)
	rows, err := tx.Query(ctx,
		`INSERT INTO webhook_deliveries (webhook_id, event_id, event_type, payload, traceparent, tracestate)
		 SELECT id, $2::uuid, $3, $4, NULLIF($5, ''), NULLIF($6, '') FROM webhooks
		 WHERE client_id = $1 AND active AND $3 = ANY (events)
		 RETURNING id::text`,
		m.ClientID, eventID, eventType, payload, trace.String(), trace.State)
	if err != nil {
		return fmt.Errorf("store: gravar evento %s: %w", eventType, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("store: gravar evento %s: %w", eventType, err)
	}
	if len(ids) == 0 || s.deliveries == nil {
		return nil
	}
	return s.deliveries(ctx, tx, ids)
}

// eventTrace escolhe o rastreio do evento: o da mensagem, para o webhook de
// status ficar no mesmo rastreio do pedido que a criou. Se o trecho atual já é
// desse rastreio (o worker que enviou), ele vira o pai, que é mais preciso; se é
// de outro (o callback da Meta chega com rastreio próprio), vale o da mensagem.
// Mensagem antiga, sem traceparent gravado, fica com o trecho atual.
func eventTrace(ctx context.Context, m messages.Message) tracing.SpanContext {
	cur := tracing.From(ctx)
	msg := tracing.Restore(m.Traceparent, m.Tracestate)
	switch {
	case !msg.Valid():
		return cur
	case cur.Valid() && cur.TraceID == msg.TraceID:
		return cur
	}
	return msg
}

const webhookColumns = `id::text, client_id::text, url, events, created_at`

// CreateWebhook inscreve uma URL do cliente em eventos.
func (s *Store) CreateWebhook(ctx context.Context, clientID, url string, events []string, secret string) (webhooks.Webhook, error) {
	w := webhooks.Webhook{Secret: secret}
	err := s.Pool.QueryRow(ctx,
		`INSERT INTO webhooks (client_id, url, events, secret) VALUES ($1, $2, $3, $4) RETURNING `+webhookColumns,
		clientID, url, events, secret,
	).Scan(&w.ID, &w.ClientID, &w.URL, &w.Events, &w.CreatedAt)
	if err != nil {
		return webhooks.Webhook{}, fmt.Errorf("store: criar webhook: %w", err)
	}
	return w, nil
}

// CountWebhooks conta os webhooks ativos do cliente.
func (s *Store) CountWebhooks(ctx context.Context, clientID string) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM webhooks WHERE client_id = $1 AND active`, clientID).Scan(&n)
	return n, err
}

// Webhooks lista os webhooks ativos do cliente (sem o segredo).
func (s *Store) Webhooks(ctx context.Context, clientID string) ([]webhooks.Webhook, error) {
	rows, err := s.Pool.Query(ctx,
		`SELECT `+webhookColumns+` FROM webhooks WHERE client_id = $1 AND active ORDER BY created_at, id`, clientID)
	if err != nil {
		return nil, fmt.Errorf("store: listar webhooks: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (webhooks.Webhook, error) {
		var w webhooks.Webhook
		err := r.Scan(&w.ID, &w.ClientID, &w.URL, &w.Events, &w.CreatedAt)
		return w, err
	})
}

// DeactivateWebhook remove a inscrição (entregas pendentes viram failed no worker).
func (s *Store) DeactivateWebhook(ctx context.Context, clientID, id string) error {
	if !isUUID(id) {
		return webhooks.ErrNotFound
	}
	tag, err := s.Pool.Exec(ctx, `UPDATE webhooks SET active = false WHERE id = $1 AND client_id = $2 AND active`, id, clientID)
	if err != nil {
		return fmt.Errorf("store: remover webhook: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return webhooks.ErrNotFound
	}
	return nil
}

// Deliveries lista as entregas mais recentes de um webhook do cliente.
func (s *Store) Deliveries(ctx context.Context, clientID, webhookID string, limit int) ([]webhooks.Delivery, error) {
	if !isUUID(webhookID) {
		return nil, webhooks.ErrNotFound
	}
	var exists bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM webhooks WHERE id = $1 AND client_id = $2)`,
		webhookID, clientID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("store: listar entregas: %w", err)
	}
	if !exists {
		return nil, webhooks.ErrNotFound
	}
	rows, err := s.Pool.Query(ctx,
		`SELECT `+deliveryColumns+` FROM webhook_deliveries WHERE webhook_id = $1
		 ORDER BY created_at DESC, id LIMIT $2`, webhookID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: listar entregas: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (webhooks.Delivery, error) { return scanDelivery(r) })
}

const deliveryColumns = `id::text, webhook_id::text, event_id::text, event_type, payload::text, status, attempts,
	last_status_code, last_error, created_at, delivered_at`

func scanDelivery(r pgx.Row) (webhooks.Delivery, error) {
	var d webhooks.Delivery
	var payload string
	err := r.Scan(&d.ID, &d.WebhookID, &d.EventID, &d.EventType, &payload, &d.Status, &d.Attempts,
		&d.LastStatusCode, &d.LastError, &d.CreatedAt, &d.DeliveredAt)
	d.Payload = []byte(payload)
	return d, err
}

// PendingDelivery é o que o worker precisa para enviar uma entrega.
type PendingDelivery struct {
	webhooks.Delivery
	URL    string
	Secret string
	Active bool
	// Traceparent e Tracestate: rastreio do evento (o da mensagem); a entrega
	// abre um trecho filho a cada tentativa.
	Traceparent string
	Tracestate  string
}

// WebhookDelivery lê a entrega com a URL e o segredo do webhook (uso do worker).
func (s *Store) WebhookDelivery(ctx context.Context, id string) (PendingDelivery, error) {
	var p PendingDelivery
	var payload string
	err := s.Pool.QueryRow(ctx,
		`SELECT d.id::text, d.webhook_id::text, d.event_id::text, d.event_type, d.payload::text, d.status, d.attempts,
		        d.last_status_code, d.last_error, d.created_at, d.delivered_at, w.url, w.secret, w.active,
		        COALESCE(d.traceparent, ''), COALESCE(d.tracestate, '')
		 FROM webhook_deliveries d JOIN webhooks w ON w.id = d.webhook_id WHERE d.id = $1`, id,
	).Scan(&p.ID, &p.WebhookID, &p.EventID, &p.EventType, &payload, &p.Status, &p.Attempts,
		&p.LastStatusCode, &p.LastError, &p.CreatedAt, &p.DeliveredAt, &p.URL, &p.Secret, &p.Active,
		&p.Traceparent, &p.Tracestate)
	p.Payload = []byte(payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return PendingDelivery{}, webhooks.ErrNotFound
	}
	if err != nil {
		return PendingDelivery{}, fmt.Errorf("store: ler entrega de webhook: %w", err)
	}
	return p, nil
}

// RecordWebhookAttempt registra uma tentativa de entrega (pending = vai tentar de novo).
func (s *Store) RecordWebhookAttempt(ctx context.Context, id, status string, code int, errText string, attempt int) error {
	var codeArg *int
	if code > 0 {
		codeArg = &code
	}
	_, err := s.Pool.Exec(ctx,
		`UPDATE webhook_deliveries SET status = $2, last_status_code = $3, last_error = $4,
		        attempts = GREATEST(attempts, $5), updated_at = now(),
		        delivered_at = CASE WHEN $2 = 'delivered' THEN now() END
		 WHERE id = $1 AND status = 'pending'`,
		id, status, codeArg, cleanText(errText), attempt)
	if err != nil {
		return fmt.Errorf("store: registrar entrega de webhook: %w", err)
	}
	return nil
}

// ApplyProviderStatus aplica uma confirmação do provedor (WhatsApp) à mensagem
// com aquele wamid e gera o evento correspondente. Status repetido ou fora de
// ordem (lida antes de entregue, entregue depois de lida) não gera evento
// duplicado. found=false quando o wamid não é de nenhuma mensagem.
func (s *Store) ApplyProviderStatus(ctx context.Context, u whatsapp.StatusUpdate) (found bool, err error) {
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		m, err := scanMessage(tx.QueryRow(ctx,
			`SELECT `+messageColumns+` FROM messages WHERE provider_message_id = $1 ORDER BY created_at DESC LIMIT 1 FOR UPDATE`,
			u.MessageID))
		if errors.Is(err, messages.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		// A Meta pode avisar antes de o worker marcar sent (corrida curta): queued também vale.
		live := m.Status == messages.StatusQueued || m.Status == messages.StatusSent
		var sql, event string
		args := []any{m.ID, u.At}
		switch {
		case u.Status == whatsapp.StatusDelivered && live && m.DeliveredAt == nil:
			sql, event = `delivered_at = $2`, webhooks.EventDelivered
		case u.Status == whatsapp.StatusRead && live && m.ReadAt == nil:
			sql, event = `read_at = $2, delivered_at = coalesce(delivered_at, $2)`, webhooks.EventRead
		case u.Status == whatsapp.StatusFailed && live:
			errText := u.Error
			if errText == "" {
				errText = "meta: falha na entrega"
			}
			sql, event = `status = 'failed', error = $2`, webhooks.EventFailed
			args = []any{m.ID, errText}
		default:
			return nil
		}
		m, err = scanMessage(tx.QueryRow(ctx,
			`UPDATE messages SET `+sql+`, updated_at = now() WHERE id = $1 RETURNING `+messageColumns, args...))
		if err != nil {
			return err
		}
		return s.emit(ctx, tx, event, m)
	})
	if err != nil {
		return false, fmt.Errorf("store: aplicar status do provedor: %w", err)
	}
	return found, nil
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isUUID(s string) bool { return uuidRe.MatchString(s) }
