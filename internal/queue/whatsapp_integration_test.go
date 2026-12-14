package queue

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

// graphFake imita a Graph API: por telefone de destino, uma lista de respostas
// (status, corpo) usadas em ordem; a última se repete.
type graphFake struct {
	mu        sync.Mutex
	respostas map[string][][2]string
	chamadas  map[string]int
	tokens    []string
}

func (g *graphFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var corpo struct {
		To       string `json:"to"`
		Template struct {
			Components []struct {
				Parameters []struct {
					Text string `json:"text"`
				} `json:"parameters"`
			} `json:"components"`
		} `json:"template"`
	}
	_ = json.NewDecoder(r.Body).Decode(&corpo)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tokens = append(g.tokens, r.Header.Get("Authorization"))
	n := g.chamadas[corpo.To]
	g.chamadas[corpo.To]++
	lista := g.respostas[corpo.To]
	resp := lista[min(n, len(lista)-1)]
	status := map[string]int{"200": 200, "400": 400, "429": 429, "503": 503}[resp[0]]
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, resp[1])
}

func TestWhatsAppIntegracao(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	c, _, err := s.CreateClient(ctx, "controlador_agendas", []string{clients.ScopeAdmin})
	if err != nil {
		t.Fatal(err)
	}
	wa := &templates.WhatsApp{Name: "lembrete_sessao", Language: "pt_BR", Params: []string{"{{.nome}}", "{{.quando}}"}}
	if _, _, err := s.SaveTemplate(ctx, c.ID, templates.Template{Name: "sessao", WhatsApp: wa}); err != nil {
		t.Fatal(err)
	}
	salvo, err := s.LatestTemplate(ctx, c.ID, "sessao")
	if err != nil || salvo.WhatsApp == nil || salvo.WhatsApp.Name != "lembrete_sessao" || len(salvo.WhatsApp.Params) != 2 || salvo.HasEmail() {
		t.Fatalf("template lido do banco: %+v %v", salvo, err)
	}

	const ok = `{"messages":[{"id":"wamid.OK"}]}`
	graph := &graphFake{chamadas: map[string]int{}, respostas: map[string][][2]string{
		"5511987654321": {{"200", ok}},
		"5511900000001": {{"400", `{"error":{"message":"Message undeliverable","code":131026}}`}},
		"5511900000002": {{"429", `{"error":{"message":"Too many","code":130429}}`}, {"200", ok}},
	}}
	srv := httptest.NewServer(graph)
	t.Cleanup(srv.Close)
	cloud, err := whatsapp.NewCloud(srv.URL, "v23.0")
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := whatsapp.NewSealer("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	const token = "EAAG-token-secreto-do-cliente"
	selado, _ := sealer.Seal(token, c.ID)
	if err := s.SetWhatsAppAccount(ctx, c.ID, "106540352242922", selado); err != nil {
		t.Fatal(err)
	}

	logs := &strings.Builder{}
	var logMu sync.Mutex
	q, err := New(s, &fakeMail{falhas: map[string]int{}, tries: map[string]int{}}, "x <x@x.test>",
		slog.New(slog.NewTextHandler(lockedWriter{w: logs, mu: &logMu}, nil)),
		Options{MaxAttempts: 5, RetryBase: 20 * time.Millisecond, WhatsApp: CloudWhatsApp{Accounts: s, Sealer: sealer, Cloud: cloud}})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { parar(t, q) })

	pedido := func(to string) messages.Message {
		m, _, err := q.Enqueue(ctx, messages.Message{ClientID: c.ID, Channel: messages.ChannelWhatsApp, Recipient: to,
			Template: "sessao", TemplateVersion: 1, Data: map[string]any{"nome": "Ana", "quando": "amanhã às 09:00"}})
		if err != nil {
			t.Fatal(err)
		}
		return esperar(t, s, c.ID, m.ID)
	}

	if m := pedido("+5511987654321"); m.Status != messages.StatusSent || m.ProviderID != "wamid.OK" || m.Attempts != 1 {
		t.Fatalf("entrega: %+v", m)
	}
	// 131026 (número sem WhatsApp) é definitivo: failed na 1ª tentativa, sem retry.
	if m := pedido("+5511900000001"); m.Status != messages.StatusFailed || m.Attempts != 1 || !strings.Contains(m.Error, "131026") {
		t.Fatalf("definitivo: %+v", m)
	}
	// 429 tenta de novo e entrega.
	if m := pedido("+5511900000002"); m.Status != messages.StatusSent || m.Attempts != 2 {
		t.Fatalf("429: %+v", m)
	}
	graph.mu.Lock()
	if graph.chamadas["5511900000001"] != 1 || graph.tokens[0] != "Bearer "+token {
		t.Fatalf("chamadas: %v tokens: %v", graph.chamadas, graph.tokens[:1])
	}
	graph.mu.Unlock()
	logMu.Lock()
	if strings.Contains(logs.String(), token) {
		t.Fatal("token apareceu no log")
	}
	logMu.Unlock()

	// Cliente sem conta configurada: failed sem nova tentativa.
	outro, _, _ := s.CreateClient(ctx, "Sem conta", []string{clients.ScopeAdmin})
	if _, _, err := s.SaveTemplate(ctx, outro.ID, templates.Template{Name: "sessao", WhatsApp: wa}); err != nil {
		t.Fatal(err)
	}
	m, _, err := q.Enqueue(ctx, messages.Message{ClientID: outro.ID, Channel: messages.ChannelWhatsApp, Recipient: "+5511987654321",
		Template: "sessao", TemplateVersion: 1, Data: map[string]any{"nome": "Bia", "quando": "hoje"}})
	if err != nil {
		t.Fatal(err)
	}
	if m = esperar(t, s, outro.ID, m.ID); m.Status != messages.StatusFailed || m.Attempts != 1 {
		t.Fatalf("sem conta: %+v", m)
	}
}

func TestWhatsAppFakeGravaCaixaDeSaida(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	c, _, _ := s.CreateClient(ctx, "Torque", []string{clients.ScopeAdmin})
	wa := &templates.WhatsApp{Name: "os_pronta", Language: "pt_BR", Params: []string{"{{.placa}}"}}
	if _, _, err := s.SaveTemplate(ctx, c.ID, templates.Template{Name: "pronta", Subject: "Pronto", Text: "OS {{.placa}}", WhatsApp: wa}); err != nil {
		t.Fatal(err)
	}
	q, err := New(s, &fakeMail{falhas: map[string]int{}, tries: map[string]int{}}, "x <x@x.test>", slog.New(slog.NewTextHandler(io.Discard, nil)),
		Options{MaxAttempts: 2, RetryBase: 20 * time.Millisecond, WhatsApp: FakeWhatsApp{Accounts: s}})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { parar(t, q) })
	m, _, err := q.Enqueue(ctx, messages.Message{ClientID: c.ID, Channel: messages.ChannelWhatsApp, Recipient: "+5511987654321",
		Template: "pronta", TemplateVersion: 1, Data: map[string]any{"placa": "ABC1D23"}})
	if err != nil {
		t.Fatal(err)
	}
	if m = esperar(t, s, c.ID, m.ID); m.Status != messages.StatusSent || !strings.HasPrefix(m.ProviderID, "wamid.fake.") {
		t.Fatalf("fake: %+v", m)
	}
	saida, err := s.DevOutbox(ctx, c.ID, 10)
	if err != nil || len(saida) != 1 || saida[0].MessageID != m.ID || saida[0].To != "+5511987654321" ||
		saida[0].Template != "os_pronta" || len(saida[0].Params) != 1 || saida[0].Params[0] != "ABC1D23" {
		t.Fatalf("caixa de saída: %+v %v", saida, err)
	}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Envio aceito pela Meta mas o banco recusa gravar: o job desiste sem reenviar
// (o destinatário receberia o WhatsApp duas vezes).
func TestWhatsAppEnviadoSemGravarNaoReenvia(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	antes := persistBackoff
	persistBackoff = 10 * time.Millisecond
	t.Cleanup(func() { persistBackoff = antes })

	c, _, err := s.CreateClient(ctx, "Torque", []string{clients.ScopeAdmin})
	if err != nil {
		t.Fatal(err)
	}
	wa := &templates.WhatsApp{Name: "os_pronta", Language: "pt_BR", Params: []string{"{{.placa}}"}}
	if _, _, err := s.SaveTemplate(ctx, c.ID, templates.Template{Name: "pronta", WhatsApp: wa}); err != nil {
		t.Fatal(err)
	}
	graph := &graphFake{chamadas: map[string]int{}, respostas: map[string][][2]string{
		"5511900000003": {{"200", `{"messages":[{"id":"wamid.UNICO"}]}`}},
	}}
	srv := httptest.NewServer(graph)
	t.Cleanup(srv.Close)
	cloud, err := whatsapp.NewCloud(srv.URL, "v23.0")
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := whatsapp.NewSealer("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	selado, _ := sealer.Seal("EAAG-token", c.ID)
	if err := s.SetWhatsAppAccount(ctx, c.ID, "106540352242922", selado); err != nil {
		t.Fatal(err)
	}
	// Simula o banco caindo logo depois do envio: gravar "sent" sempre falha.
	if _, err := s.Pool.Exec(ctx, `
		CREATE FUNCTION recusa_sent() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'banco indisponível (simulado)'; END $$;
		CREATE TRIGGER recusa_sent BEFORE UPDATE ON messages FOR EACH ROW
		WHEN (NEW.status = 'sent') EXECUTE FUNCTION recusa_sent();`); err != nil {
		t.Fatal(err)
	}

	logs := &strings.Builder{}
	var logMu sync.Mutex
	q, err := New(s, &fakeMail{falhas: map[string]int{}, tries: map[string]int{}}, "x <x@x.test>",
		slog.New(slog.NewTextHandler(lockedWriter{w: logs, mu: &logMu}, nil)),
		Options{MaxAttempts: 5, RetryBase: 20 * time.Millisecond, WhatsApp: CloudWhatsApp{Accounts: s, Sealer: sealer, Cloud: cloud}})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { parar(t, q) })

	m, _, err := q.Enqueue(ctx, messages.Message{ClientID: c.ID, Channel: messages.ChannelWhatsApp, Recipient: "+5511900000003",
		Template: "pronta", TemplateVersion: 1, Data: map[string]any{"placa": "ABC1D23"}})
	if err != nil {
		t.Fatal(err)
	}
	prazo := time.Now().Add(30 * time.Second)
	var estado string
	for time.Now().Before(prazo) {
		if err := s.Pool.QueryRow(ctx, `SELECT state FROM river_job WHERE args->>'message_id' = $1`, m.ID).Scan(&estado); err != nil {
			t.Fatal(err)
		}
		if estado == "cancelled" || estado == "discarded" || estado == "completed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if estado != "cancelled" {
		t.Fatalf("job deveria ser cancelado sem nova tentativa, estado %q", estado)
	}
	time.Sleep(300 * time.Millisecond) // nenhuma tentativa atrasada chega
	graph.mu.Lock()
	chamadas := graph.chamadas["5511900000003"]
	graph.mu.Unlock()
	if chamadas != 1 {
		t.Fatalf("WhatsApp enviado %d vezes, esperava 1", chamadas)
	}
	logMu.Lock()
	registro := logs.String()
	logMu.Unlock()
	if !strings.Contains(registro, "enviada mas não registrada") || !strings.Contains(registro, "wamid.UNICO") {
		t.Fatalf("log sem o aviso de conciliação: %s", registro)
	}
}
