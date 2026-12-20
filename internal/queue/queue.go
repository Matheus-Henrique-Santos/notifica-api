// Package queue envia as mensagens em segundo plano usando River (fila no próprio
// PostgreSQL): o job é gravado na mesma transação da mensagem, então não existe
// mensagem sem job nem job sem mensagem, e um envio que falha é tentado de novo
// com backoff até MaxAttempts.
package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/mailer"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/store"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

// DefaultMaxAttempts é o total de tentativas de envio antes de a mensagem virar failed.
const DefaultMaxAttempts = 5

// SendArgs é o job "enviar a mensagem X". Só o id vai para a fila: o conteúdo
// fica na mensagem (com a versão do template gravada no pedido).
type SendArgs struct {
	MessageID string `json:"message_id"`
}

// Kind identifica o tipo de job no River.
func (SendArgs) Kind() string { return "send_message" }

// Options configura a fila.
type Options struct {
	Workers     int // envios simultâneos (padrão 10)
	MaxAttempts int // padrão DefaultMaxAttempts
	// RetryBase, se > 0, troca o backoff padrão do River (attempt^4 s) por
	// RetryBase × attempt² — usado nos testes para não esperar minutos.
	RetryBase time.Duration
	// WhatsApp envia o canal whatsapp; nil = mensagens desse canal falham sem nova tentativa.
	WhatsApp WhatsAppSender
	// WebhookHTTP entrega os webhooks; nil = cliente de produção (recusa IP privado).
	WebhookHTTP *http.Client
}

// Queue grava e processa os envios.
type Queue struct {
	store  *store.Store
	client *river.Client[pgx.Tx]
	max    int
}

// New monta o cliente River com o worker de envio (ainda sem processar: ver Start).
func New(s *store.Store, mail mailer.Sender, from string, log *slog.Logger, o Options) (*Queue, error) {
	if o.Workers <= 0 {
		o.Workers = 10
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	workers := river.NewWorkers()
	if err := river.AddWorkerSafely(workers, &sendWorker{store: s, mail: mail, from: from, log: log, whatsapp: o.WhatsApp}); err != nil {
		return nil, err
	}
	if o.WebhookHTTP == nil {
		o.WebhookHTTP = webhooks.NewHTTPClient(false, 10*time.Second)
	}
	if err := river.AddWorkerSafely(workers, &webhookWorker{store: s, http: o.WebhookHTTP, log: log}); err != nil {
		return nil, err
	}
	cfg := &river.Config{
		Queues:      map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: o.Workers}},
		Workers:     workers,
		MaxAttempts: o.MaxAttempts,
		Logger:      log,
	}
	if o.RetryBase > 0 {
		cfg.RetryPolicy = quadraticRetry{base: o.RetryBase}
	}
	c, err := river.NewClient(riverpgxv5.New(s.Pool), cfg)
	if err != nil {
		return nil, fmt.Errorf("queue: criar cliente River: %w", err)
	}
	// Eventos de status geram entregas de webhook na mesma transação; o job sai junto.
	s.SetDeliveryScheduler(scheduleWebhooks(c))
	return &Queue{store: s, client: c, max: o.MaxAttempts}, nil
}

// Start começa a processar a fila (retorna logo; o trabalho segue em goroutines).
func (q *Queue) Start(ctx context.Context) error { return q.client.Start(ctx) }

// Stop espera os envios em andamento terminarem (ou o ctx vencer).
func (q *Queue) Stop(ctx context.Context) error { return q.client.Stop(ctx) }

// Enqueue grava a mensagem e o job juntos. Com dedupe_key repetida devolve a
// mensagem original (created=false) sem criar job.
func (q *Queue) Enqueue(ctx context.Context, m messages.Message) (messages.Message, bool, error) {
	return q.store.InsertMessage(ctx, m, func(ctx context.Context, tx pgx.Tx, saved messages.Message) error {
		opts := &river.InsertOpts{MaxAttempts: q.max}
		if saved.SendAt != nil {
			opts.ScheduledAt = *saved.SendAt
		}
		_, err := q.client.InsertTx(ctx, tx, SendArgs{MessageID: saved.ID}, opts)
		return err
	})
}

type sendWorker struct {
	river.WorkerDefaults[SendArgs]
	store    *store.Store
	mail     mailer.Sender
	from     string
	log      *slog.Logger
	whatsapp WhatsAppSender
}

// prepare renderiza a mensagem do canal e devolve o envio pronto para disparar;
// o envio devolve o id da mensagem no provedor (wamid), quando houver.
func (w *sendWorker) prepare(m messages.Message, t templates.Template) (func(context.Context) (string, error), error) {
	switch m.Channel {
	case messages.ChannelWhatsApp:
		if w.whatsapp == nil {
			return nil, errors.New("canal whatsapp desligado neste servidor")
		}
		params, err := templates.RenderWhatsApp(t, m.Data)
		if err != nil {
			return nil, err
		}
		msg := whatsapp.Message{To: m.Recipient, Template: t.WhatsApp.Name, Language: t.WhatsApp.Language, Params: params}
		return func(ctx context.Context) (string, error) {
			return w.whatsapp.Send(ctx, m.ClientID, m.ID, msg)
		}, nil
	default:
		r, err := templates.Render(t, m.Data)
		if err != nil {
			return nil, err
		}
		e := mailer.Email{From: w.from, To: m.Recipient, Subject: r.Subject, Text: r.Text, HTML: r.HTML}
		if m.RecipientID != "" {
			// Só destinatário cadastrado tem link assinado pelo servidor; com
			// `to` direto o UnsubscribeURL viria do cliente e não vira cabeçalho.
			e.Unsubscribe, _ = m.Data["UnsubscribeURL"].(string)
		}
		return func(ctx context.Context) (string, error) {
			return "", w.mail.Send(ctx, e)
		}, nil
	}
}

// persistAttempts e persistBackoff controlam quantas vezes o worker tenta gravar
// um envio que JÁ saiu antes de desistir (variáveis para os testes).
var (
	persistAttempts = 4
	persistBackoff  = 250 * time.Millisecond
)

// recordSent grava o envio que já aconteceu. Daqui em diante o job NUNCA pode
// voltar para a fila: repetir reenviaria o e-mail/WhatsApp ao destinatário.
// Por isso a gravação é tentada algumas vezes com um contexto próprio (o do job
// pode ter vencido) e, se o banco continuar fora, o job é cancelado em vez de
// falhar — a mensagem fica "queued" sem reenvio e o erro vai para o log com o
// wamid, para conciliação manual.
func (w *sendWorker) recordSent(ctx context.Context, m messages.Message, providerID string, attempt int) error {
	var err error
	for i := 0; i < persistAttempts; i++ {
		if i > 0 {
			time.Sleep(persistBackoff * time.Duration(i))
		}
		recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = w.store.RecordSent(recCtx, m.ID, providerID, attempt)
		cancel()
		if err == nil {
			return nil
		}
	}
	w.log.Error("mensagem enviada mas não registrada; sem nova tentativa para não duplicar",
		"message", m.ID, "channel", m.Channel, "provider_id", providerID, "err", err)
	return river.JobCancel(fmt.Errorf("envio %s feito mas não registrado: %w", m.ID, err))
}

// sendTimeout é o teto do job: a conversa SMTP, a espera pelo aceite
// (mailer.DefaultAcceptTimeout) e a gravação do resultado.
const sendTimeout = 2 * time.Minute

// StopTimeout é quanto o encerramento espera pelos envios em andamento. Cobre a
// espera pelo aceite do SMTP: matar o processo ali reenviaria o e-mail depois.
const StopTimeout = 80 * time.Second

// Timeout de um envio (o SMTP já tem os seus; este é o teto do job).
func (w *sendWorker) Timeout(*river.Job[SendArgs]) time.Duration { return sendTimeout }

func (w *sendWorker) Work(ctx context.Context, job *river.Job[SendArgs]) error {
	m, t, err := w.store.Delivery(ctx, job.Args.MessageID)
	if errors.Is(err, messages.ErrNotFound) {
		return river.JobCancel(fmt.Errorf("mensagem %s não existe", job.Args.MessageID))
	}
	if err != nil {
		return err
	}
	if m.Status != messages.StatusQueued {
		return nil // já finalizada (entrega repetida do job): não envia de novo
	}
	if m.RecipientID != "" {
		// Descadastro depois do pedido vale para o que ainda está na fila (opt-out/LGPD).
		desligado, err := w.store.ChannelOptedOut(ctx, m.ClientID, m.RecipientID, m.Channel)
		if err != nil {
			return err
		}
		if desligado {
			return w.store.RecordAttempt(ctx, m.ID, messages.StatusSuppressed, "o destinatário desligou o canal antes do envio", job.Attempt)
		}
	}
	// Renderiza a versão gravada no pedido, não a mais nova do template.
	send, err := w.prepare(m, t)
	if err != nil {
		if rerr := w.store.RecordAttempt(ctx, m.ID, messages.StatusFailed, err.Error(), job.Attempt); rerr != nil {
			return rerr
		}
		return river.JobCancel(err)
	}
	providerID, sendErr := send(ctx)
	if sendErr == nil {
		return w.recordSent(ctx, m, providerID, job.Attempt)
	}
	if whatsapp.IsPermanent(sendErr) {
		// Recusa definitiva da Meta (número sem WhatsApp, template inexistente…): não adianta repetir.
		w.log.Warn("envio recusado", "message", m.ID, "err", sendErr)
		if err := w.store.RecordAttempt(context.WithoutCancel(ctx), m.ID, messages.StatusFailed, sendErr.Error(), job.Attempt); err != nil {
			return errors.Join(sendErr, err)
		}
		return river.JobCancel(sendErr)
	}
	status := messages.StatusQueued
	if job.Attempt >= job.MaxAttempts {
		status = messages.StatusFailed
	}
	w.log.Warn("envio falhou", "message", m.ID, "attempt", job.Attempt, "max", job.MaxAttempts, "err", sendErr)
	// Grava o erro mesmo se o ctx do job venceu.
	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := w.store.RecordAttempt(recCtx, m.ID, status, sendErr.Error(), job.Attempt); err != nil {
		return errors.Join(sendErr, err)
	}
	return sendErr
}
