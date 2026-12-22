package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/metrics"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/tracing"
)

// syncBuffer: o worker escreve no log de outra goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) lines() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, l := range bytes.Split(bytes.TrimSpace(s.b.Bytes()), []byte("\n")) {
		var m map[string]any
		if json.Unmarshal(l, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// O envio feito pelo worker continua o rastreio gravado na mensagem e conta nas
// métricas, sem destinatário nem cliente nos rótulos.
func TestEnvioContinuaORastreioEConta(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	c, _, err := s.CreateClient(ctx, "Torque", []string{clients.ScopeAdmin})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SaveTemplate(ctx, c.ID, templates.Template{Name: "aviso", Subject: "Oi", Text: "Olá"}); err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	log := slog.New(tracing.NewLogHandler(slog.NewJSONHandler(&buf, nil)))
	reg := metrics.New(s, log)
	mail := &fakeMail{falhas: map[string]int{"instavel@exemplo.com": 1}, tries: map[string]int{}}
	q, err := New(s, mail, "Torque <nao-responda@torque.test>", log, Options{MaxAttempts: 3, RetryBase: 20 * time.Millisecond, Metrics: reg})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)

	pedido, _ := tracing.Parse("00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	com, _, err := q.Enqueue(ctx, messages.Message{ClientID: c.ID, Channel: "email", Recipient: "instavel@exemplo.com",
		Template: "aviso", TemplateVersion: 1, Traceparent: pedido.String()})
	if err != nil {
		t.Fatal(err)
	}
	// Mensagem sem traceparent (criada antes da migration) ganha um rastreio novo.
	sem, _, err := q.Enqueue(ctx, messages.Message{ClientID: c.ID, Channel: "email", Recipient: "ana@exemplo.com",
		Template: "aviso", TemplateVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	if m := esperar(t, s, c.ID, com.ID); m.Status != messages.StatusSent {
		t.Fatalf("mensagem com rastreio: %s %s", m.Status, m.Error)
	}
	if m := esperar(t, s, c.ID, sem.ID); m.Status != messages.StatusSent {
		t.Fatalf("mensagem sem rastreio: %s %s", m.Status, m.Error)
	}

	spans := map[string]bool{}
	var semTrace string
	for _, l := range buf.lines() {
		switch {
		case l["message"] == com.ID:
			if l["trace_id"] != pedido.TraceID {
				t.Errorf("linha do envio com outro trace_id: %v", l)
			}
			sp, _ := l["span_id"].(string)
			if sp == pedido.SpanID || len(sp) != 16 {
				t.Errorf("worker deveria abrir um trecho filho, veio span_id %q", sp)
			}
			spans[sp] = true
		case l["message"] == sem.ID && l["msg"] == "mensagem enviada":
			semTrace, _ = l["trace_id"].(string)
		}
	}
	if len(spans) != 2 { // 1ª tentativa (falhou) e 2ª (enviou): um trecho cada
		t.Errorf("esperava 2 trechos (falha e envio) do mesmo rastreio, vieram %v", spans)
	}
	if len(semTrace) != 32 || semTrace == pedido.TraceID {
		t.Errorf("mensagem sem traceparent: trace_id %q", semTrace)
	}

	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	out := rec.Body.String()
	for _, want := range []string{
		`notifica_send_attempts_total{channel="email",result="sent"} 2`,
		`notifica_send_attempts_total{channel="email",result="retry"} 1`,
		`notifica_send_duration_seconds_count{channel="email"} 3`,
		`notifica_queue_scrape_ok 1`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("faltou %q em:\n%s", want, out)
		}
	}
	for _, proibido := range []string{c.ID, "exemplo.com", com.ID, "Torque"} {
		if strings.Contains(out, proibido) {
			t.Errorf("/metrics expõe %q", proibido)
		}
	}
}
