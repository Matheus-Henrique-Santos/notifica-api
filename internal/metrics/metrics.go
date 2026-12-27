// Package metrics expõe contadores do serviço no formato de texto do
// Prometheus (0.0.4), sem dependência externa. Rótulos só com valores de um
// conjunto fixo (canal, resultado, tipo e estado do job): nada de id de
// cliente, destinatário ou id de mensagem, que explodiriam a cardinalidade e
// vazariam dado pessoal para quem lê as métricas.
package metrics

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Resultados de uma tentativa de envio.
const (
	ResultSent       = "sent"       // o provedor aceitou
	ResultRetry      = "retry"      // falha temporária; vai tentar de novo
	ResultFailed     = "failed"     // falha definitiva
	ResultSuppressed = "suppressed" // destinatário desligou o canal antes do envio
	ResultUncertain  = "uncertain"  // tentativa anterior sem resultado; não reenviada
)

var (
	channels = []string{"email", "whatsapp"}
	// Séries expostas: os canais conhecidos e "other" (canal novo sem rótulo próprio).
	channelSeries = []string{"email", "whatsapp", "other"}
	results       = []string{ResultSent, ResultRetry, ResultFailed, ResultSuppressed, ResultUncertain}
	// Estados do River que ainda vão (ou podem) rodar (a consulta em
	// store.QueueJobs filtra os mesmos).
	jobStates = []string{"available", "scheduled", "running", "retryable"}
	jobKinds  = []string{"send_message", "deliver_webhook"}
	// Limites do histograma de duração do envio, em segundos.
	buckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
)

// QueueCounter conta os jobs pendentes por tipo e estado.
type QueueCounter interface {
	QueueJobs(ctx context.Context) (map[[2]string]int, error)
}

type histogram struct {
	counts []uint64 // por limite (não acumulado)
	sum    float64
	n      uint64
}

// Registry guarda os contadores do processo.
type Registry struct {
	mu    sync.Mutex
	sends map[[2]string]uint64 // canal, resultado
	dur   map[string]*histogram
	queue QueueCounter
	log   *slog.Logger
	// Rodadas de envelhecimento por caminho e o que a última encontrou.
	agingRounds map[string]uint64
	agingSeen   bool
	agingReady  bool
}

// Caminhos da rodada de envelhecimento de prioridade.
const (
	AgingPathIndex  = "index"  // índice parcial: ~1 ms com 1 milhão de jobs
	AgingPathWindow = "window" // consulta de janela, cresce com a fila
)

// New cria o registro; queue pode ser nil (sem a métrica de fila).
func New(queue QueueCounter, log *slog.Logger) *Registry {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Registry{sends: map[[2]string]uint64{}, dur: map[string]*histogram{}, agingRounds: map[string]uint64{},
		queue: queue, log: log}
}

func known(v string, set []string) string {
	if slices.Contains(set, v) {
		return v
	}
	return "other"
}

// Send conta uma tentativa de envio. Registro nil não faz nada.
func (r *Registry) Send(channel, result string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.sends[[2]string{known(channel, channels), known(result, results)}]++
	r.mu.Unlock()
}

// ObserveSend registra quanto o provedor levou para responder.
func (r *Registry) ObserveSend(channel string, d time.Duration) {
	if r == nil {
		return
	}
	ch := known(channel, channels)
	s := d.Seconds()
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.dur[ch]
	if h == nil {
		h = &histogram{counts: make([]uint64, len(buckets))}
		r.dur[ch] = h
	}
	for i, b := range buckets {
		if s <= b {
			h.counts[i]++
			break
		}
	}
	h.sum += s
	h.n++
}

// AgingRound conta uma rodada de envelhecimento e guarda se ela achou o índice
// válido. Registro nil não faz nada.
func (r *Registry) AgingRound(indexed bool) {
	if r == nil {
		return
	}
	path := AgingPathWindow
	if indexed {
		path = AgingPathIndex
	}
	r.mu.Lock()
	r.agingRounds[path]++
	r.agingSeen, r.agingReady = true, indexed
	r.mu.Unlock()
}

// Handler serve GET /metrics.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "método não permitido", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if req.Method == http.MethodHead {
			return // sem consultar o banco
		}
		var b strings.Builder
		r.write(req.Context(), &b)
		_, _ = io.WriteString(w, b.String())
	})
}

func (r *Registry) write(ctx context.Context, b *strings.Builder) {
	r.mu.Lock()
	b.WriteString("# HELP notifica_send_attempts_total Tentativas de envio por canal e resultado.\n")
	b.WriteString("# TYPE notifica_send_attempts_total counter\n")
	for _, ch := range channelSeries {
		for _, res := range results {
			fmt.Fprintf(b, "notifica_send_attempts_total{channel=%q,result=%q} %d\n", ch, res, r.sends[[2]string{ch, res}])
		}
	}
	b.WriteString("# HELP notifica_send_duration_seconds Tempo de resposta do provedor (SMTP ou WhatsApp) por envio.\n")
	b.WriteString("# TYPE notifica_send_duration_seconds histogram\n")
	for _, ch := range channelSeries {
		h := r.dur[ch]
		if h == nil {
			h = &histogram{counts: make([]uint64, len(buckets))}
		}
		var acc uint64
		for i, le := range buckets {
			acc += h.counts[i]
			fmt.Fprintf(b, "notifica_send_duration_seconds_bucket{channel=%q,le=%q} %d\n", ch, formatFloat(le), acc)
		}
		fmt.Fprintf(b, "notifica_send_duration_seconds_bucket{channel=%q,le=\"+Inf\"} %d\n", ch, h.n)
		fmt.Fprintf(b, "notifica_send_duration_seconds_sum{channel=%q} %s\n", ch, formatFloat(h.sum))
		fmt.Fprintf(b, "notifica_send_duration_seconds_count{channel=%q} %d\n", ch, h.n)
	}
	b.WriteString("# HELP notifica_aging_rounds_total Rodadas do envelhecimento de prioridade por caminho: index (índice parcial) ou window (consulta de janela, lenta com fila grande).\n")
	b.WriteString("# TYPE notifica_aging_rounds_total counter\n")
	for _, path := range []string{AgingPathIndex, AgingPathWindow} {
		fmt.Fprintf(b, "notifica_aging_rounds_total{path=%q} %d\n", path, r.agingRounds[path])
	}
	// Só depois da 1ª rodada (envelhecimento desligado: a série não existe).
	if r.agingSeen {
		ready := 0
		if r.agingReady {
			ready = 1
		}
		b.WriteString("# HELP notifica_aging_index_ready 1 se a última rodada do envelhecimento achou o índice válido; 0 = rodando pela consulta lenta.\n")
		b.WriteString("# TYPE notifica_aging_index_ready gauge\n")
		fmt.Fprintf(b, "notifica_aging_index_ready %d\n", ready)
	}
	r.mu.Unlock()

	if r.queue == nil {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	jobs, err := r.queue.QueueJobs(qctx)
	b.WriteString("# HELP notifica_queue_scrape_ok 1 se a contagem da fila foi lida do banco nesta coleta.\n")
	b.WriteString("# TYPE notifica_queue_scrape_ok gauge\n")
	if err != nil {
		r.log.WarnContext(ctx, "métricas: não consegui contar a fila", "err", err)
		b.WriteString("notifica_queue_scrape_ok 0\n")
		return
	}
	b.WriteString("notifica_queue_scrape_ok 1\n")
	b.WriteString("# HELP notifica_queue_jobs Jobs pendentes na fila por tipo e estado.\n")
	b.WriteString("# TYPE notifica_queue_jobs gauge\n")
	for _, kind := range jobKinds {
		for _, st := range jobStates {
			fmt.Fprintf(b, "notifica_queue_jobs{kind=%q,state=%q} %d\n", kind, st, jobs[[2]string{kind, st}])
		}
	}
}

func formatFloat(f float64) string { return fmt.Sprintf("%g", f) }
