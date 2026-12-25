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
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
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

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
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

// Os webhooks de status continuam o rastreio da mensagem: o do envio (worker),
// o da confirmação da Meta (que chega com outro rastreio) e o da varredura
// (unknown). Cada entrega leva traceparent filho e o tracestate do pedido.
func TestWebhookDeStatusContinuaORastreio(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	rec := &receptor{por: map[string][]recebido{}, falha: map[string]int{}}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	c := preparar(t, s, "Torque")
	if _, err := s.CreateWebhook(ctx, c.ID, srv.URL+"/torque", webhooks.Events, "whsec_torque"); err != nil {
		t.Fatal(err)
	}
	// Receptor fora do ar, com token na URL: a falha não pode levar a URL ao log
	// (nem na linha do serviço nem na que o River escreve ao reagendar o job).
	morto := httptest.NewServer(http.NotFoundHandler())
	urlMorta := morto.URL + "/hook?token=segredo-do-cliente"
	morto.Close()
	if _, err := s.CreateWebhook(ctx, c.ID, urlMorta, []string{webhooks.EventSent}, "whsec_morto"); err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	log := slog.New(tracing.NewLogHandler(slog.NewJSONHandler(&buf, nil)))
	q, err := New(s, &fakeMail{tries: map[string]int{}}, "Torque <nao-responda@torque.test>", log,
		Options{SweepInterval: -1, SweepMinAge: -1, RetryBase: 20 * time.Millisecond, WebhookHTTP: webhooks.NewHTTPClient(true, 5*time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)

	pedido := tracing.Restore("00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", "fornecedor=abc,outro@sys=1")
	msg := pedidoAviso(c, "ana@exemplo.com", "")
	msg.Traceparent, msg.Tracestate = pedido.String(), pedido.State
	m := enfileirar(t, q, msg)
	if got := esperar(t, s, c.ID, m.ID); got.Status != messages.StatusSent {
		t.Fatalf("envio: %+v", got)
	}
	confere := func(e recebido, oQue string) {
		t.Helper()
		sc, ok := tracing.Parse(e.traceparent)
		if !ok || sc.TraceID != pedido.TraceID || sc.SpanID == pedido.SpanID {
			t.Errorf("%s: traceparent %q fora do rastreio do pedido", oQue, e.traceparent)
		}
		if e.tracestate != pedido.State {
			t.Errorf("%s: tracestate %q, queria %q", oQue, e.tracestate, pedido.State)
		}
	}
	confere(rec.esperar(t, "/torque", webhooks.EventSent, m.ID), "message.sent")

	// O callback da Meta chega com rastreio próprio; o evento segue o da mensagem.
	if err := s.SetProviderID(ctx, m.ID, "wamid.RASTREIO"); err != nil {
		t.Fatal(err)
	}
	meta := tracing.With(ctx, tracing.New())
	if _, err := s.ApplyProviderStatus(meta, whatsapp.StatusUpdate{MessageID: "wamid.RASTREIO", Status: whatsapp.StatusRead, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	confere(rec.esperar(t, "/torque", webhooks.EventRead, m.ID), "message.read")

	// Mensagem "em envio" há mais de um dia vira unknown na varredura, com evento no mesmo rastreio.
	perdida := pedidoAviso(c, "perdida@exemplo.com", "")
	perdida.Traceparent, perdida.Tracestate = pedido.String(), pedido.State
	perdida.SendAt = ptr(time.Now().Add(time.Hour)) // não sai antes de a marcarmos
	p := enfileirar(t, q, perdida)
	if _, err := s.Pool.Exec(ctx, `DELETE FROM river_job WHERE args @> jsonb_build_object('message_id', $1::text)`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE messages SET send_at = NULL, in_flight_since = now() - interval '25 hours' WHERE id = $1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if res, err := q.Sweep(ctx); err != nil || len(res.Unknown) != 1 {
		t.Fatalf("varredura: %+v %v", res, err)
	}
	e := rec.esperar(t, "/torque", webhooks.EventUnknown, p.ID)
	confere(e, "message.unknown")
	if e.evento.Data.Status != messages.StatusUnknown {
		t.Errorf("evento unknown com status %q", e.evento.Data.Status)
	}

	// A entrega vai para o log com o mesmo trace_id e sem a URL do receptor.
	prazo := time.Now().Add(20 * time.Second)
	for {
		falhas := 0
		for _, l := range buf.lines() {
			if l["msg"] == "webhook falhou" {
				falhas++
			}
		}
		if falhas >= 2 || time.Now().After(prazo) {
			if falhas < 2 {
				t.Fatalf("o receptor fora do ar deveria falhar 2 vezes, falhou %d", falhas)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	entregues := 0
	for _, l := range buf.lines() {
		switch l["msg"] {
		case "webhook entregue", "webhook falhou":
			if l["msg"] == "webhook entregue" {
				entregues++
			}
			if l["trace_id"] != pedido.TraceID {
				t.Errorf("log da entrega com outro trace_id: %v", l)
			}
		}
	}
	if entregues < 3 {
		t.Errorf("esperava ao menos 3 entregas no log, vieram %d", entregues)
	}
	// O endereço de rede (host:porta) pode aparecer no erro de conexão; caminho e
	// query, onde o cliente põe token, não.
	for _, proibido := range []string{srv.URL + "/torque", "segredo-do-cliente", "/hook?token"} {
		if strings.Contains(buf.String(), proibido) {
			t.Errorf("o log expõe a URL do webhook (%q)", proibido)
		}
	}
}

func ptr[T any](v T) *T { return &v }
