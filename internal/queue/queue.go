// Package queue envia as mensagens em segundo plano usando River (fila no próprio
// PostgreSQL): o job é gravado na mesma transação da mensagem, então não existe
// mensagem sem job nem job sem mensagem, e um envio que falha é tentado de novo
// com backoff até MaxAttempts.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/mailer"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/metrics"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/store"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/tracing"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

// DefaultMaxAttempts é o total de tentativas de envio antes de a mensagem virar failed.
const DefaultMaxAttempts = 5

// SendArgs é o job "enviar a mensagem X". Só o id vai para a fila: o conteúdo
// fica na mensagem (com a versão do template gravada no pedido).
type SendArgs struct {
	MessageID string `json:"message_id"`
	// ClientID limita os envios simultâneos por cliente (jobs antigos não têm: sem limite).
	ClientID string `json:"client_id,omitempty"`
}

// Kind identifica o tipo de job no River.
func (SendArgs) Kind() string { return "send_message" }

// Options configura a fila.
type Options struct {
	Workers     int // envios simultâneos (padrão 10)
	MaxAttempts int // padrão DefaultMaxAttempts
	// ClientMaxRunning é o teto de envios simultâneos de um mesmo cliente
	// (padrão metade de Workers; < 0 = sem teto). Quem passa do teto espera
	// ~1 s fora da fila, e os workers livres atendem os outros clientes.
	ClientMaxRunning int
	// BacklogStep: com mais que isso na fila, as mensagens novas do cliente
	// entram com prioridade menor (2; mais que 10× → 3). Padrão 100.
	BacklogStep int
	// Aging: mensagem de prioridade menor pronta há mais que isso passa a valer
	// como normal (1), até AgingPerClient por cliente a cada rodada (padrão
	// 5 min; < 0 desliga). AgingPerClient padrão: o teto do cliente, ou Workers
	// sem teto. A rodada roda a cada Aging/5, entre 1 s e 1 min.
	Aging          time.Duration
	AgingPerClient int
	// SweepInterval é o intervalo da varredura de mensagens presas (padrão 5 min;
	// < 0 desliga). SweepMinAge é quanto uma mensagem fica parada antes de ser
	// considerada (padrão 1 min; < 0 = qualquer idade).
	SweepInterval time.Duration
	SweepMinAge   time.Duration
	// RetryBase, se > 0, troca o backoff padrão do River (attempt^4 s) por
	// RetryBase × attempt² — usado nos testes para não esperar minutos.
	RetryBase time.Duration
	// WhatsApp envia o canal whatsapp; nil = mensagens desse canal falham sem nova tentativa.
	WhatsApp WhatsAppSender
	// WebhookHTTP entrega os webhooks; nil = cliente de produção (recusa IP privado).
	WebhookHTTP *http.Client
	// Metrics conta os envios por canal e resultado (nil = sem métricas).
	Metrics *metrics.Registry
}

// Queue grava e processa os envios.
type Queue struct {
	store  *store.Store
	client *river.Client[pgx.Tx]
	max    int
	step   int
	minAge time.Duration
	// aging (< 0 = desligado) e agingPerClient: ver Options.Aging.
	aging          time.Duration
	agingPerClient int
	log            *slog.Logger
	// Criação do índice do envelhecimento em segundo plano (uma por vez neste
	// processo), cancelada no Stop.
	bg        context.Context
	bgCancel  context.CancelFunc
	building  atomic.Bool
	buildMu   sync.Mutex // protege stopped, buildDone.Add e o espaçamento das tentativas
	stopped   bool
	buildDone sync.WaitGroup
	failures  int       // tentativas seguidas que falharam
	nextBuild time.Time // antes disso não tenta de novo (espera dobra a cada falha, até 1 h)
	// Desde quando as rodadas não acham o índice (zero = achando); vai no log
	// de cada nova tentativa de criá-lo.
	missingSince time.Time
	metrics      *metrics.Registry
}

// MaxRequeue é quantas vezes a varredura recoloca uma mensagem na fila antes de desistir.
const MaxRequeue = 3

// sweepBatch é o máximo de mensagens tratadas por varredura.
const sweepBatch = 500

// New monta o cliente River com o worker de envio (ainda sem processar: ver Start).
func New(s *store.Store, mail mailer.Sender, from string, log *slog.Logger, o Options) (*Queue, error) {
	if o.Workers <= 0 {
		o.Workers = 10
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.ClientMaxRunning == 0 {
		o.ClientMaxRunning = max(1, o.Workers/2)
	}
	if o.BacklogStep <= 0 {
		o.BacklogStep = 100
	}
	if o.SweepInterval == 0 {
		o.SweepInterval = 5 * time.Minute
	}
	if o.SweepMinAge == 0 {
		o.SweepMinAge = time.Minute
	}
	o.SweepMinAge = max(0, o.SweepMinAge) // < 0 = qualquer idade (testes)
	if o.Aging == 0 {
		o.Aging = 5 * time.Minute
	}
	if o.AgingPerClient <= 0 {
		o.AgingPerClient = o.ClientMaxRunning
		if o.AgingPerClient <= 0 {
			o.AgingPerClient = o.Workers
		}
	}
	q := &Queue{store: s, max: o.MaxAttempts, step: o.BacklogStep, minAge: o.SweepMinAge,
		aging: o.Aging, agingPerClient: o.AgingPerClient, log: log, metrics: o.Metrics}
	q.bg, q.bgCancel = context.WithCancel(context.Background())
	workers := river.NewWorkers()
	if err := river.AddWorkerSafely(workers, &sendWorker{store: s, mail: mail, from: from, log: log, whatsapp: o.WhatsApp,
		clientMax: o.ClientMaxRunning, metrics: o.Metrics}); err != nil {
		return nil, err
	}
	if err := river.AddWorkerSafely(workers, &sweepWorker{q: q}); err != nil {
		return nil, err
	}
	if err := river.AddWorkerSafely(workers, &agingWorker{q: q}); err != nil {
		return nil, err
	}
	if o.WebhookHTTP == nil {
		o.WebhookHTTP = webhooks.NewHTTPClient(false, 10*time.Second)
	}
	if err := river.AddWorkerSafely(workers, &webhookWorker{store: s, http: o.WebhookHTTP, log: log}); err != nil {
		return nil, err
	}
	cfg := &river.Config{
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: o.Workers},
			queueMaintenance:   {MaxWorkers: 1},
		},
		Workers:     workers,
		MaxAttempts: o.MaxAttempts,
		Logger:      log,
	}
	if o.SweepInterval > 0 {
		// Periódico: só o líder (uma réplica) agenda; a trava no banco cobre o resto.
		cfg.PeriodicJobs = []*river.PeriodicJob{river.NewPeriodicJob(
			river.PeriodicInterval(o.SweepInterval),
			func() (river.JobArgs, *river.InsertOpts) {
				return SweepArgs{}, &river.InsertOpts{Queue: queueMaintenance, MaxAttempts: 1}
			},
			&river.PeriodicJobOpts{RunOnStart: true},
		)}
	}
	if o.Aging > 0 {
		cfg.PeriodicJobs = append(cfg.PeriodicJobs, river.NewPeriodicJob(
			river.PeriodicInterval(agingInterval(o.Aging)),
			func() (river.JobArgs, *river.InsertOpts) {
				return AgeArgs{}, &river.InsertOpts{Queue: queueMaintenance, MaxAttempts: 1}
			},
			&river.PeriodicJobOpts{},
		))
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
	q.client = c
	return q, nil
}

// Start começa a processar a fila (retorna logo; o trabalho segue em goroutines).
func (q *Queue) Start(ctx context.Context) error { return q.client.Start(ctx) }

// Stop espera os envios em andamento terminarem (ou o ctx vencer).
func (q *Queue) Stop(ctx context.Context) error {
	q.buildMu.Lock()
	q.stopped = true
	q.buildMu.Unlock()
	q.bgCancel()
	err := q.client.Stop(ctx)
	q.buildDone.Wait()
	return err
}

// Enqueue grava a mensagem e o job juntos. Com dedupe_key repetida devolve a
// mensagem original (created=false) sem criar job.
func (q *Queue) Enqueue(ctx context.Context, m messages.Message) (messages.Message, bool, error) {
	return q.store.InsertMessage(ctx, m, q.insertJob)
}

// insertJob agenda o envio da mensagem na transação dela. Cliente com muita
// coisa na fila recebe prioridade menor: as mensagens dos outros passam na frente.
func (q *Queue) insertJob(ctx context.Context, tx pgx.Tx, m messages.Message) error {
	n, now, err := q.store.DueBacklog(ctx, tx, m.ClientID, 10*q.step+1)
	if err != nil {
		return err
	}
	ready := now
	opts := &river.InsertOpts{MaxAttempts: q.max, Priority: priorityFor(n, q.step)}
	if m.SendAt != nil {
		opts.ScheduledAt = *m.SendAt
		if m.SendAt.After(now) {
			ready = *m.SendAt
		}
	}
	// "Pronta desde": a espera do envelhecimento conta daí (ver store.ReadyAtKey).
	if opts.Metadata, err = json.Marshal(map[string]int64{store.ReadyAtKey: ready.UnixMicro()}); err != nil {
		return err
	}
	_, err = q.client.InsertTx(ctx, tx, SendArgs{MessageID: m.ID, ClientID: m.ClientID}, opts)
	return err
}

// priorityFor: 1 (a mais alta do River) até step mensagens na fila do cliente,
// 2 até 10×step, 3 depois disso.
func priorityFor(backlog, step int) int {
	switch {
	case backlog <= step:
		return 1
	case backlog <= 10*step:
		return 2
	}
	return 3
}

// Sweep recoloca na fila as mensagens queued que perderam o job (descartado,
// cancelado ou apagado sem gravar o status final). Mensagem marcada "em envio"
// não volta: pode já ter saído, e reenviar duplicaria. Depois de MaxRequeue
// voltas a mensagem vira failed.
func (q *Queue) Sweep(ctx context.Context) (store.SweepResult, error) {
	res, err := q.store.SweepQueued(ctx, q.minAge, store.UnknownAfter, sweepBatch, MaxRequeue, q.insertJob)
	if err != nil {
		return res, err
	}
	if res.Requeued > 0 || res.GaveUp > 0 {
		q.log.Warn("varredura: mensagens sem job", "recolocadas", res.Requeued, "desistidas", res.GaveUp)
	}
	if len(res.Uncertain) > 0 {
		q.log.Error("varredura: mensagens que podem ter saído sem registro; confira no provedor antes de reenviar",
			"quantidade", len(res.Uncertain), "mensagens", res.Uncertain)
	}
	if len(res.Unknown) > 0 {
		q.log.Error("varredura: mensagens sem resultado há mais de um dia viraram unknown (sem reenvio); confira no provedor",
			"quantidade", len(res.Unknown), "mensagens", res.Unknown)
	}
	return res, nil
}

// agingInterval é de quanto em quanto tempo a rodada de envelhecimento roda:
// um quinto do prazo, para a mensagem subir pouco depois de vencer, entre 1 s e 1 min.
func agingInterval(aging time.Duration) time.Duration {
	return min(max(aging/5, time.Second), time.Minute)
}

// Age sobe para a prioridade normal as mensagens de prioridade menor que
// esperam há mais que o prazo de envelhecimento, sem que um cliente passe na
// frente dos outros de uma vez (ver store.PromoteAged). Desligado: não faz nada.
func (q *Queue) Age(ctx context.Context) (int64, error) {
	if q.aging <= 0 {
		return 0, nil
	}
	// Sem o índice (criação interrompida, réplica que perdeu a trava na subida,
	// AutoMigrate desligado) a rodada usa a consulta de janela, mais lenta, e
	// a criação é tentada de novo em segundo plano.
	ready, err := q.store.AgingIndexReady(ctx)
	if err != nil {
		return 0, err
	}
	q.metrics.AgingRound(ready)
	if ready {
		q.buildMu.Lock()
		q.missingSince = time.Time{}
		q.buildMu.Unlock()
	} else {
		q.buildAgingIndex()
	}
	n, err := q.store.PromoteAged(ctx, q.aging, q.agingPerClient)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		q.log.Info("fila: mensagens que esperavam demais passaram à prioridade normal", "quantidade", n)
	}
	return n, nil
}

// buildAgingIndex cria o índice do envelhecimento em segundo plano, se ainda
// não há uma criação em andamento neste processo (entre réplicas, a trava do
// store deixa só uma). Fora do job: o CONCURRENTLY pode passar do prazo dele.
// Falhou: a próxima tentativa espera 1 min, dobrando até 1 h (cada criação
// varre a tabela inteira).
func (q *Queue) buildAgingIndex() {
	q.buildMu.Lock()
	defer q.buildMu.Unlock()
	if q.missingSince.IsZero() {
		q.missingSince = time.Now()
	}
	if q.stopped || time.Now().Before(q.nextBuild) || !q.building.CompareAndSwap(false, true) {
		return
	}
	q.log.Warn("fila: rodada do envelhecimento sem índice (consulta lenta); recriando o índice",
		"sem_indice_ha", q.missingFor(), "falhas_seguidas", q.failures)
	q.buildDone.Add(1)
	go func() {
		defer q.buildDone.Done()
		defer q.building.Store(false)
		criou, err := q.store.EnsureAgingIndex(q.bg)
		if q.bg.Err() != nil {
			return
		}
		q.buildMu.Lock()
		defer q.buildMu.Unlock()
		if err != nil {
			q.failures++
			q.nextBuild = time.Now().Add(min(time.Minute<<min(q.failures-1, 6), time.Hour))
			level := slog.LevelWarn
			if q.failures >= 3 {
				level = slog.LevelError
			}
			q.log.Log(q.bg, level, "fila: índice do envelhecimento não criado; a rodada segue pela consulta lenta",
				"erro", err, "falhas_seguidas", q.failures, "proxima_tentativa", q.nextBuild,
				"sem_indice_ha", q.missingFor())
			return
		}
		q.failures, q.nextBuild = 0, time.Time{}
		if criou {
			q.log.Info("fila: índice do envelhecimento criado")
		}
	}()
}

// missingFor diz há quanto tempo as rodadas não acham o índice (chamar com
// buildMu travado).
func (q *Queue) missingFor() string {
	if q.missingSince.IsZero() {
		return "0s"
	}
	return time.Since(q.missingSince).Round(time.Second).String()
}

// AgeArgs é o job periódico do envelhecimento de prioridade.
type AgeArgs struct{}

// Kind identifica o job do envelhecimento.
func (AgeArgs) Kind() string { return "age_priorities" }

type agingWorker struct {
	river.WorkerDefaults[AgeArgs]
	q *Queue
}

func (w *agingWorker) Work(ctx context.Context, _ *river.Job[AgeArgs]) error {
	_, err := w.q.Age(ctx)
	return err
}

const queueMaintenance = "maintenance"

// SweepArgs é o job periódico da varredura.
type SweepArgs struct{}

// Kind identifica o job da varredura.
func (SweepArgs) Kind() string { return "sweep_queued" }

type sweepWorker struct {
	river.WorkerDefaults[SweepArgs]
	q *Queue
}

func (w *sweepWorker) Work(ctx context.Context, _ *river.Job[SweepArgs]) error {
	_, err := w.q.Sweep(ctx)
	return err
}

type sendWorker struct {
	river.WorkerDefaults[SendArgs]
	store    *store.Store
	mail     mailer.Sender
	from     string
	log      *slog.Logger
	whatsapp WhatsAppSender
	// clientMax é o teto de envios simultâneos por cliente (< 0 = sem teto).
	clientMax int
	metrics   *metrics.Registry
}

// clientSnooze é a espera de quem passou do teto do cliente (com um pouco de sorteio).
func clientSnooze() time.Duration {
	return time.Second + time.Duration(rand.Int64N(int64(500*time.Millisecond)))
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
	w.log.ErrorContext(ctx, "mensagem enviada mas não registrada; sem nova tentativa para não duplicar",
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
	if job.Args.ClientID != "" && w.clientMax > 0 && job.AttemptedAt != nil {
		ahead, err := w.store.RunningAhead(ctx, job.Args.ClientID, *job.AttemptedAt, job.ID)
		if err != nil {
			return err
		}
		if ahead >= w.clientMax {
			return river.JobSnooze(clientSnooze()) // não conta como tentativa
		}
	}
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
	// Continua o rastreio do pedido que criou a mensagem (mensagem antiga, sem
	// traceparent gravado, ganha um rastreio novo): os logs abaixo levam o trace_id.
	ctx = tracing.With(ctx, tracing.Restore(m.Traceparent, m.Tracestate).Child())
	if m.RecipientID != "" {
		dest, err := w.store.Recipient(ctx, m.ClientID, m.RecipientID)
		switch {
		case errors.Is(err, recipients.ErrNotFound):
		case err != nil:
			return err
		case !dest.Channels.Enabled(m.Channel):
			// Descadastro depois do pedido vale para o que ainda está na fila (opt-out/LGPD).
			if err := w.store.RecordAttempt(ctx, m.ID, messages.StatusSuppressed, "o destinatário desligou o canal antes do envio", job.Attempt); err != nil {
				return err
			}
			w.metrics.Send(m.Channel, metrics.ResultSuppressed)
			w.log.InfoContext(ctx, "envio suprimido: canal desligado pelo destinatário", "message", m.ID, "channel", m.Channel)
			return nil
		default:
			// Horário de silêncio conferido de novo no envio e em cada nova tentativa:
			// a janela pode ter mudado, e o backoff pode cair dentro dela.
			now := time.Now()
			if next := recipients.NextAllowed(now, dest.Location(), dest.Quiet); next.After(now) {
				// Fora do horário a mensagem não está pronta: a espera do
				// envelhecimento recomeça no fim da janela, como num agendamento.
				// (O snooze do teto do cliente, acima, mantém a marca.)
				if err := river.MetadataSet(ctx, store.ReadyAtKey, next.UnixMicro()); err != nil {
					return err
				}
				return river.JobSnooze(next.Sub(now))
			}
		}
	}
	// Renderiza a versão gravada no pedido, não a mais nova do template.
	send, err := w.prepare(m, t)
	if err != nil {
		if rerr := w.store.RecordAttempt(ctx, m.ID, messages.StatusFailed, err.Error(), job.Attempt); rerr != nil {
			return rerr
		}
		w.metrics.Send(m.Channel, metrics.ResultFailed)
		w.log.WarnContext(ctx, "mensagem não montada", "message", m.ID, "channel", m.Channel, "err", err)
		return river.JobCancel(err)
	}
	switch claim, err := w.store.ClaimSend(ctx, m.ID); {
	case err != nil:
		return err
	case claim == store.ClaimFinished:
		return nil // outra execução finalizou a mensagem
	case claim == store.ClaimUncertain:
		// Uma tentativa anterior parou entre o envio e o registro: o provedor pode
		// ter entregue. Não reenviamos; fica queued para conferência manual.
		w.metrics.Send(m.Channel, metrics.ResultUncertain)
		w.log.ErrorContext(ctx, "tentativa anterior sem resultado; sem reenvio para não duplicar", "message", m.ID, "attempt", job.Attempt)
		return river.JobCancel(fmt.Errorf("mensagem %s com envio anterior sem resultado", m.ID))
	}
	inicio := time.Now()
	providerID, sendErr := send(ctx)
	w.metrics.ObserveSend(m.Channel, time.Since(inicio))
	if sendErr == nil {
		w.metrics.Send(m.Channel, metrics.ResultSent)
		w.log.InfoContext(ctx, "mensagem enviada", "message", m.ID, "channel", m.Channel, "attempt", job.Attempt,
			"ms", time.Since(inicio).Milliseconds())
		return w.recordSent(ctx, m, providerID, job.Attempt)
	}
	if whatsapp.IsPermanent(sendErr) {
		// Recusa definitiva da Meta (número sem WhatsApp, template inexistente…): não adianta repetir.
		w.metrics.Send(m.Channel, metrics.ResultFailed)
		w.log.WarnContext(ctx, "envio recusado", "message", m.ID, "err", sendErr)
		if err := w.recordFailure(ctx, m.ID, messages.StatusFailed, sendErr.Error(), job.Attempt); err != nil {
			return errors.Join(sendErr, err)
		}
		return river.JobCancel(sendErr)
	}
	status, result := messages.StatusQueued, metrics.ResultRetry
	if job.Attempt >= job.MaxAttempts {
		status, result = messages.StatusFailed, metrics.ResultFailed
	}
	w.metrics.Send(m.Channel, result)
	w.log.WarnContext(ctx, "envio falhou", "message", m.ID, "attempt", job.Attempt, "max", job.MaxAttempts, "err", sendErr)
	if err := w.recordFailure(ctx, m.ID, status, sendErr.Error(), job.Attempt); err != nil {
		return errors.Join(sendErr, err)
	}
	return sendErr
}

// recordFailure grava a falha do envio (e limpa a marca "em envio"), com
// algumas tentativas e um contexto próprio, como recordSent: se a marca ficasse
// por uma queda curta do banco, a nova tentativa acharia que o envio pode ter
// saído e não reenviaria uma mensagem que com certeza não saiu.
func (w *sendWorker) recordFailure(ctx context.Context, id, status, errText string, attempt int) error {
	var err error
	for i := 0; i < persistAttempts; i++ {
		if i > 0 {
			time.Sleep(persistBackoff * time.Duration(i))
		}
		recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = w.store.RecordAttempt(recCtx, id, status, errText, attempt)
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}
