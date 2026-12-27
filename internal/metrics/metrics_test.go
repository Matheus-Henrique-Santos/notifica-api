package metrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeQueue struct {
	jobs map[[2]string]int
	err  error
}

func (f fakeQueue) QueueJobs(context.Context) (map[[2]string]int, error) { return f.jobs, f.err }

func scrape(t *testing.T, r *Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("GET /metrics = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	body, _ := io.ReadAll(rec.Body)
	return string(body)
}

func TestCountersHistogramAndQueue(t *testing.T) {
	r := New(fakeQueue{jobs: map[[2]string]int{{"send_message", "available"}: 7, {"deliver_webhook", "retryable"}: 2}}, nil)
	r.Send("email", ResultSent)
	r.Send("email", ResultSent)
	r.Send("whatsapp", ResultFailed)
	r.Send("sms", "algo-novo") // fora do conjunto → other, sem criar série nova
	r.ObserveSend("email", 30*time.Millisecond)
	r.ObserveSend("email", 3*time.Second)
	r.ObserveSend("email", 2*time.Minute)
	out := scrape(t, r)
	for _, want := range []string{
		`notifica_send_attempts_total{channel="email",result="sent"} 2`,
		`notifica_send_attempts_total{channel="whatsapp",result="failed"} 1`,
		`notifica_send_attempts_total{channel="whatsapp",result="sent"} 0`,
		`notifica_send_duration_seconds_count{channel="other"} 0`,
		`notifica_send_duration_seconds_bucket{channel="email",le="0.05"} 1`,
		`notifica_send_duration_seconds_bucket{channel="email",le="2.5"} 1`,
		`notifica_send_duration_seconds_bucket{channel="email",le="5"} 2`,
		`notifica_send_duration_seconds_bucket{channel="email",le="60"} 2`,
		`notifica_send_duration_seconds_bucket{channel="email",le="+Inf"} 3`,
		`notifica_send_duration_seconds_count{channel="email"} 3`,
		`notifica_queue_scrape_ok 1`,
		`notifica_queue_jobs{kind="send_message",state="available"} 7`,
		`notifica_queue_jobs{kind="deliver_webhook",state="retryable"} 2`,
		`notifica_queue_jobs{kind="send_message",state="running"} 0`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("faltou %q em:\n%s", want, out)
		}
	}
	if strings.Contains(out, "sms") || strings.Contains(out, "algo-novo") {
		t.Error("valor fora do conjunto virou rótulo")
	}
}

func TestQueueErrorDoesNotBreakScrape(t *testing.T) {
	out := scrape(t, New(fakeQueue{err: errors.New("banco fora")}, nil))
	if !strings.Contains(out, "notifica_queue_scrape_ok 0\n") || strings.Contains(out, "notifica_queue_jobs{") {
		t.Fatalf("saída com banco fora:\n%s", out)
	}
	if !strings.Contains(out, "notifica_send_attempts_total") {
		t.Fatal("contadores sumiram com o banco fora")
	}
}

func TestOnlyGet(t *testing.T) {
	rec := httptest.NewRecorder()
	New(nil, nil).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics = %d", rec.Code)
	}
}

func TestNilRegistryIsNoop(t *testing.T) {
	var r *Registry
	r.Send("email", ResultSent)
	r.ObserveSend("email", time.Second)
}

func TestAgingRounds(t *testing.T) {
	r := New(nil, nil)
	out := scrape(t, r)
	for _, want := range []string{
		`notifica_aging_rounds_total{path="index"} 0`,
		`notifica_aging_rounds_total{path="window"} 0`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("faltou %q em:\n%s", want, out)
		}
	}
	// Antes da 1ª rodada (ou com o envelhecimento desligado) não há o gauge.
	if strings.Contains(out, "notifica_aging_index_ready") {
		t.Errorf("gauge antes de qualquer rodada:\n%s", out)
	}
	r.AgingRound(false)
	r.AgingRound(false)
	out = scrape(t, r)
	for _, want := range []string{
		`notifica_aging_rounds_total{path="window"} 2`,
		`notifica_aging_index_ready 0`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("faltou %q em:\n%s", want, out)
		}
	}
	r.AgingRound(true)
	out = scrape(t, r)
	for _, want := range []string{
		`notifica_aging_rounds_total{path="index"} 1`,
		`notifica_aging_rounds_total{path="window"} 2`,
		`notifica_aging_index_ready 1`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("faltou %q em:\n%s", want, out)
		}
	}
	var nilRegistry *Registry
	nilRegistry.AgingRound(true) // não entra em pânico
}
