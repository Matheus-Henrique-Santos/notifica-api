package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
	coalesce(provider_message_id, ''), created_at, sent_at, delivered_at, read_at,
	coalesce(traceparent, ''), coalesce(tracestate, '')`

func scanMessage(row pgx.Row) (messages.Message, error) {
	var m messages.Message
	err := row.Scan(&m.ID, &m.ClientID, &m.Channel, &m.Recipient, &m.Template, &m.TemplateVersion,
		&m.Data, &m.Status, &m.Error, &m.DedupeKey, &m.SendAt, &m.Attempts, &m.RecipientID, &m.ProviderID, &m.CreatedAt, &m.SentAt, &m.DeliveredAt, &m.ReadAt,
		&m.Traceparent, &m.Tracestate)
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
			                       dedupe_key, send_at, recipient_external_id, traceparent, tracestate)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, NULLIF($10, ''), NULLIF($11, ''), NULLIF($12, ''))
			 ON CONFLICT (client_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING
			 RETURNING `+messageColumns,
			m.ClientID, m.Channel, m.Recipient, m.Template, m.TemplateVersion, m.Data, m.Status,
			m.DedupeKey, m.SendAt, m.RecipientID, m.Traceparent, m.Tracestate,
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
		        COALESCE(m.traceparent, ''), COALESCE(m.tracestate, ''), t.name, t.version, t.subject, t.body_text, t.body_html, t.wa_name, t.wa_language, t.wa_params
		 FROM messages m JOIN templates t
		   ON t.client_id = m.client_id AND t.name = m.template_name AND t.version = m.template_version
		 WHERE m.id = $1`, id,
	).Scan(&m.ID, &m.ClientID, &m.Channel, &m.Recipient, &m.RecipientID, &m.Data, &m.Status,
		&m.Traceparent, &m.Tracestate, &t.Name, &t.Version, &t.Subject, &t.Text, &t.HTML, &row.name, &row.language, &row.params)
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
			        in_flight_since = NULL,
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

// Claim é o resultado de ClaimSend.
type Claim int

const (
	ClaimOK        Claim = iota // marcada: pode enviar
	ClaimFinished               // já saiu de queued (job repetido): não envia
	ClaimUncertain              // uma tentativa anterior começou e não gravou o resultado
)

// ClaimSend marca a mensagem como "em envio" logo antes de chamar o provedor.
// A marca só some quando o resultado é gravado (recordAttempt). Se ela já está
// lá, uma tentativa anterior parou no meio (processo morto, banco fora depois
// do aceite): o provedor pode ter entregue, e reenviar duplicaria — nem a nova
// tentativa do River nem a varredura reenviam essa mensagem.
func (s *Store) ClaimSend(ctx context.Context, id string) (Claim, error) {
	tag, err := s.Pool.Exec(ctx,
		`UPDATE messages SET in_flight_since = now() WHERE id = $1 AND status = 'queued' AND in_flight_since IS NULL`, id)
	if err != nil {
		return 0, fmt.Errorf("store: marcar envio: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return ClaimOK, nil
	}
	var status string
	err = s.Pool.QueryRow(ctx, `SELECT status FROM messages WHERE id = $1`, id).Scan(&status)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("store: marcar envio: %w", err)
	}
	if status == messages.StatusQueued {
		return ClaimUncertain, nil
	}
	return ClaimFinished, nil
}

// DueBacklog conta as mensagens queued do cliente já no horário de envio, até
// limit (contagem com teto: barata mesmo com milhares na fila).
func (s *Store) DueBacklog(ctx context.Context, tx pgx.Tx, clientID string, limit int) (int, error) {
	var n int
	err := tx.QueryRow(ctx,
		`SELECT count(*) FROM (SELECT 1 FROM messages
		  WHERE client_id = $1 AND status = 'queued' AND (send_at IS NULL OR send_at <= now())
		  LIMIT $2) t`, clientID, limit).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: contar fila do cliente: %w", err)
	}
	return n, nil
}

// PromoteAged sobe para a prioridade 1 os envios de prioridade menor que estão
// prontos há mais que age (desde o scheduled_at: a hora pedida, a nova tentativa
// ou a volta do snooze). Por rodada sobem no máximo perClient de cada cliente,
// os mais antigos dele: quem despejou milhares envelhece aos poucos e não passa
// na frente de todo mundo de uma vez. Devolve quantos subiram (0 se outra
// réplica está no meio de uma rodada). O snooze de quem passou do teto do
// cliente também reescreve scheduled_at: a espera dessa mensagem recomeça.
func (s *Store) PromoteAged(ctx context.Context, age time.Duration, perClient int) (int64, error) {
	var n int64
	// Uma rodada por vez entre as réplicas (troca de líder, fila de manutenção
	// atrasada): duas juntas subiriam o dobro por cliente.
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('notifica/age-priorities', 0))`).Scan(&ok); err != nil || !ok {
			return err
		}
		tag, err := tx.Exec(ctx,
			`UPDATE river_job j SET priority = 1
			   FROM (SELECT id FROM (
			           SELECT id, row_number() OVER (PARTITION BY args->>'client_id' ORDER BY scheduled_at, id) AS n
			             FROM river_job
			            WHERE state = 'available' AND queue = 'default' AND kind = 'send_message' AND priority > 1
			              AND scheduled_at <= now() - make_interval(secs => $1)) t
			          WHERE n <= $2) envelhecidos
			  WHERE j.id = envelhecidos.id AND j.state = 'available' AND j.priority > 1`, age.Seconds(), perClient)
		n = tag.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("store: envelhecer prioridades: %w", err)
	}
	return n, nil
}

// RunningAhead conta os envios do cliente que estão rodando e começaram antes
// deste job (ordem: início da tentativa, depois id). Jobs pegos juntos no mesmo
// lote empatam no início e desempatam pelo id: só os primeiros seguem, nunca
// mais que o teto, e nenhum fica esperando por outro que também esperaria.
func (s *Store) RunningAhead(ctx context.Context, clientID string, attemptedAt time.Time, jobID int64) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx,
		`SELECT count(*) FROM river_job
		  WHERE state = 'running' AND kind = 'send_message'
		    AND args @> jsonb_build_object('client_id', $1::text)
		    AND (attempted_at, id) < ($2, $3)
		    AND attempted_at > now() - make_interval(secs => $4)`, clientID, attemptedAt, jobID, staleRunning.Seconds()).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: contar envios do cliente: %w", err)
	}
	return n, nil
}

// staleRunning: job "running" há mais que isso é de uma réplica que morreu (o
// teto do job de envio é 2 min) e não ocupa o teto do cliente até o River resgatá-lo.
const staleRunning = 3 * time.Minute

// SweepResult resume uma varredura de mensagens presas.
type SweepResult struct {
	Requeued  int      // voltaram para a fila com job novo
	GaveUp    int      // passaram do teto de reenfileiramentos e viraram failed
	Uncertain []string // marcadas "em envio" sem job: podem ter saído, ficam para conciliação manual
	Unknown   []string // "em envio" havia mais que UnknownAfter: viraram unknown (final, sem reenvio)
}

// UnknownAfter é quanto uma mensagem fica "em envio" sem resultado antes de a
// varredura desistir de esperar e gravar o status final unknown.
const UnknownAfter = 24 * time.Hour

// SweepQueued procura mensagens queued, paradas há mais de minAge, sem nenhum
// job vivo no River (o job foi descartado, cancelado ou apagado sem o status
// final ter sido gravado) e chama enqueue para cada uma na mesma transação.
// Uma varredura por vez (trava consultiva) e FOR UPDATE SKIP LOCKED: duas
// réplicas nunca criam dois jobs para a mesma mensagem.
//
// Mensagem "em envio" sem job há mais de unknownAfter vira unknown: o resultado
// não vai mais aparecer sozinho, e deixá-la queued para sempre esconderia o
// problema do cliente. Não reenvia (pode ter saído) e gera message.unknown.
func (s *Store) SweepQueued(ctx context.Context, minAge, unknownAfter time.Duration, limit, maxRequeue int, enqueue EnqueueFunc) (SweepResult, error) {
	var res SweepResult
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('notifica/sweep-queued', 0))`).Scan(&ok); err != nil || !ok {
			return err
		}
		rows, err := tx.Query(ctx,
			`SELECT m.id::text, m.in_flight_since IS NOT NULL,
			        m.in_flight_since < now() - make_interval(secs => $3), m.requeued FROM messages m
			  WHERE m.status = 'queued' AND m.updated_at < now() - make_interval(secs => $1)
			    AND (m.send_at IS NULL OR m.send_at <= now())
			    AND NOT EXISTS (
			        SELECT 1 FROM river_job j
			         WHERE j.kind = 'send_message' AND j.args @> jsonb_build_object('message_id', m.id::text)
			           AND j.state IN ('available', 'pending', 'retryable', 'running', 'scheduled'))
			  ORDER BY m.in_flight_since IS NOT NULL,
			           m.in_flight_since < now() - make_interval(secs => $3) DESC NULLS LAST, m.updated_at
			  LIMIT $2
			  FOR UPDATE OF m SKIP LOCKED`, minAge.Seconds(), limit, unknownAfter.Seconds())
		if err != nil {
			return err
		}
		type cand struct {
			id       string
			inFlight bool
			stale    bool // em envio há mais que unknownAfter
			requeued int
		}
		var cands []cand
		for rows.Next() {
			var c cand
			var stale *bool
			if err := rows.Scan(&c.id, &c.inFlight, &stale, &c.requeued); err != nil {
				rows.Close()
				return err
			}
			c.stale = stale != nil && *stale
			cands = append(cands, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range cands {
			switch {
			case c.inFlight && c.stale:
				m, err := scanMessage(tx.QueryRow(ctx,
					`UPDATE messages SET status = 'unknown', updated_at = now(),
					        error = 'o envio começou em ' || to_char(in_flight_since AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
					                || ' e o resultado não foi gravado; pode ter saído: confira no provedor antes de reenviar'
					  WHERE id = $1 RETURNING `+messageColumns, c.id))
				if err != nil {
					return err
				}
				if err := s.emit(ctx, tx, webhooks.EventUnknown, m); err != nil {
					return err
				}
				res.Unknown = append(res.Unknown, c.id)
			case c.inFlight:
				res.Uncertain = append(res.Uncertain, c.id)
			case c.requeued >= maxRequeue:
				m, err := scanMessage(tx.QueryRow(ctx,
					`UPDATE messages SET status = 'failed', updated_at = now(),
					        error = 'o envio parou sem resultado ' || (requeued + 1) || ' vezes; desistimos'
					  WHERE id = $1 RETURNING `+messageColumns, c.id))
				if err != nil {
					return err
				}
				if err := s.emit(ctx, tx, webhooks.EventFailed, m); err != nil {
					return err
				}
				res.GaveUp++
			default:
				m, err := scanMessage(tx.QueryRow(ctx,
					`UPDATE messages SET requeued = requeued + 1, updated_at = now()
					  WHERE id = $1 RETURNING `+messageColumns, c.id))
				if err != nil {
					return err
				}
				if err := enqueue(ctx, tx, m); err != nil {
					return err
				}
				res.Requeued++
			}
		}
		return nil
	})
	if err != nil {
		return SweepResult{}, fmt.Errorf("store: varrer mensagens presas: %w", err)
	}
	return res, nil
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
