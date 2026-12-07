package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/apikey"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
)

const (
	chaveAdmin  = "nt_admin_chave_de_teste"
	chaveLeitor = "nt_leitor_chave_de_teste"
	chaveOutro  = "nt_outro_cliente_de_teste"
)

// agora fixo para os testes de send_at.
var agora = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

type ambiente struct {
	h  http.Handler
	st *fakeStore
}

func novoAmbiente(t *testing.T) ambiente {
	t.Helper()
	st := lojaPadrao()
	st.byHash[string(apikey.Hash(chaveAdmin))] = clients.Client{ID: "c1", Name: "Torque", Scopes: []string{clients.ScopeAdmin}}
	st.byHash[string(apikey.Hash(chaveLeitor))] = clients.Client{ID: "c1", Name: "Torque", Scopes: []string{clients.ScopeMessagesRead}}
	st.byHash[string(apikey.Hash(chaveOutro))] = clients.Client{ID: "c2", Name: "Meus Gastos", Scopes: []string{clients.ScopeAdmin}}
	return ambiente{
		h:  New(Deps{Store: st, Queue: st, DB: fakeDB{}, Now: func() time.Time { return agora }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}),
		st: st,
	}
}

func (a ambiente) req(method, path, chave, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	req.Header.Set("Authorization", "Bearer "+chave)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return rec
}

const corpoTemplate = `{"subject":"Revisão do {{.placa}}","text":"Olá, {{.nome}}","html":"<p>Olá, {{.nome}}</p>"}`

func codigo(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var p problem
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	return p.Code
}

func TestTemplateVersionamento(t *testing.T) {
	a := novoAmbiente(t)
	rec := a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	if rec.Code != 201 {
		t.Fatalf("1º PUT: %d %s", rec.Code, rec.Body)
	}
	if rec := a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate); rec.Code != 200 {
		t.Fatalf("PUT igual deveria ser 200 idempotente: %d", rec.Code)
	}
	rec = a.req("PUT", "/v1/templates/lembrete", chaveTorque, `{"subject":"Novo","text":"t"}`)
	var tr templateResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &tr)
	if rec.Code != 201 || tr.Version != 2 {
		t.Fatalf("PUT diferente: %d versão %d", rec.Code, tr.Version)
	}
	rec = a.req("GET", "/v1/templates/lembrete", chaveLeitor, "")
	_ = json.Unmarshal(rec.Body.Bytes(), &tr)
	if rec.Code != 200 || tr.Version != 2 || tr.Subject != "Novo" {
		t.Fatalf("GET: %d %+v", rec.Code, tr)
	}
}

func TestTemplateIsoladoPorCliente(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	if rec := a.req("GET", "/v1/templates/lembrete", chaveOutro, ""); rec.Code != 404 {
		t.Fatalf("outro cliente viu o template: %d", rec.Code)
	}
}

func TestTemplateInvalidoEEscopo(t *testing.T) {
	a := novoAmbiente(t)
	casos := []struct{ path, body, code string }{
		{"/v1/templates/lembrete", `{"subject":"{{.x","text":"t"}`, "invalid_template"},
		{"/v1/templates/Com%20Espaco", `{"subject":"s","text":"t"}`, "invalid_template"},
		{"/v1/templates/lembrete", `{"subject":"s","text":"t","extra":1}`, "invalid_request"},
		{"/v1/templates/lembrete", `{"subject":`, "invalid_request"},
	}
	for _, c := range casos {
		if rec := a.req("PUT", c.path, chaveTorque, c.body); codigo(t, rec) != c.code {
			t.Errorf("%s %s: %d %s", c.path, c.body, rec.Code, rec.Body)
		}
	}
	if rec := a.req("PUT", "/v1/templates/lembrete", chaveLeitor, corpoTemplate); rec.Code != 403 {
		t.Fatalf("leitor criou template: %d", rec.Code)
	}
}

func TestEnviarMensagemVaiParaFila(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	rec := a.req("POST", "/v1/messages", chaveTorque,
		`{"channel":"email","to":"Ana <ana@exemplo.com>","template":"lembrete","data":{"placa":"ABC1D23","nome":"Ana"}}`)
	if rec.Code != 202 {
		t.Fatalf("POST: %d %s", rec.Code, rec.Body)
	}
	var mr messageResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &mr)
	if mr.Status != "queued" || mr.To != "ana@exemplo.com" || mr.TemplateVersion != 1 || mr.SentAt != nil {
		t.Fatalf("resposta: %+v", mr)
	}
	if loc := rec.Header().Get("Location"); loc != "/v1/messages/"+mr.ID {
		t.Fatalf("Location = %q", loc)
	}
	if rec := a.req("GET", "/v1/messages/"+mr.ID, chaveLeitor, ""); rec.Code != 200 {
		t.Fatalf("GET mensagem: %d", rec.Code)
	}
	if rec := a.req("GET", "/v1/messages/"+mr.ID, chaveOutro, ""); rec.Code != 404 {
		t.Fatalf("outro cliente viu a mensagem: %d", rec.Code)
	}
	if rec := a.req("GET", "/v1/messages/nao-e-uuid", chaveLeitor, ""); rec.Code != 404 {
		t.Fatalf("id inválido: %d", rec.Code)
	}
}

func TestEnviarMensagemErros(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	ok := `"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X","nome":"Ana"}`
	casos := []struct{ body, code string }{
		{`{"channel":"sms","to":"ana@exemplo.com","template":"lembrete","data":{}}`, "unsupported_channel"},
		{`{"channel":"email","to":"não é e-mail","template":"lembrete","data":{}}`, "invalid_recipient"},
		{`{"channel":"email","to":"ana@exemplo.com","template":"nao-existe","data":{}}`, "unknown_template"},
		{`{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X"}}`, "missing_variable"},
		{`{` + ok + `,"send_at":"2026-12-07T09:59:00Z"}`, "invalid_send_at"},
		{`{` + ok + `,"send_at":"2027-01-07T10:00:01Z"}`, "invalid_send_at"},
		{`{` + ok + `,"dedupe_key":"` + strings.Repeat("k", 129) + `"}`, "invalid_dedupe_key"},
	}
	for _, c := range casos {
		rec := a.req("POST", "/v1/messages", chaveTorque, c.body)
		if rec.Code != 422 || codigo(t, rec) != c.code {
			t.Errorf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
	}
	if len(a.st.messages) != 0 {
		t.Fatal("enfileirou pedido inválido")
	}
	if rec := a.req("POST", "/v1/messages", chaveTorque, `{`+ok+`,"send_at":"amanhã"}`); rec.Code != 400 {
		t.Fatalf("send_at fora do RFC 3339: %d", rec.Code)
	}
	if rec := a.req("POST", "/v1/messages", chaveLeitor, `{}`); rec.Code != 403 {
		t.Fatalf("leitor enviou: %d", rec.Code)
	}
}

func TestAgendamentoValido(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	rec := a.req("POST", "/v1/messages", chaveTorque,
		`{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X","nome":"Ana"},"send_at":"2026-12-08T07:00:00-03:00"}`)
	var mr messageResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &mr)
	if rec.Code != 202 || mr.SendAt == nil || !mr.SendAt.Equal(time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("agendamento: %d %+v", rec.Code, mr)
	}
}

func TestDeduplicacao(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	a.req("PUT", "/v1/templates/lembrete", chaveOutro, corpoTemplate)
	corpo := `{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X","nome":"Ana"},"dedupe_key":"os-42-lembrete"}`
	primeiro := a.req("POST", "/v1/messages", chaveTorque, corpo)
	repetido := a.req("POST", "/v1/messages", chaveTorque, corpo)
	var m1, m2 messageResponse
	_ = json.Unmarshal(primeiro.Body.Bytes(), &m1)
	_ = json.Unmarshal(repetido.Body.Bytes(), &m2)
	if primeiro.Code != 202 || repetido.Code != 200 || m1.ID != m2.ID || m2.DedupeKey != "os-42-lembrete" {
		t.Fatalf("dedupe: %d/%d %s %s", primeiro.Code, repetido.Code, m1.ID, m2.ID)
	}
	if repetido.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal("sem Idempotent-Replayed")
	}
	// A mesma chave em outro cliente é outra mensagem.
	if rec := a.req("POST", "/v1/messages", chaveOutro, corpo); rec.Code != 202 {
		t.Fatalf("outro cliente com a mesma chave: %d", rec.Code)
	}

	// Idempotency-Key no header vale como dedupe_key quando o corpo não traz.
	semChave := `{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X","nome":"Ana"}}`
	h1 := a.req("POST", "/v1/messages", chaveTorque, semChave, "Idempotency-Key", "torque-7")
	h2 := a.req("POST", "/v1/messages", chaveTorque, semChave, "Idempotency-Key", "torque-7")
	_ = json.Unmarshal(h1.Body.Bytes(), &m1)
	_ = json.Unmarshal(h2.Body.Bytes(), &m2)
	if h1.Code != 202 || h2.Code != 200 || m1.ID != m2.ID || m2.DedupeKey != "torque-7" {
		t.Fatalf("Idempotency-Key: %d/%d %+v", h1.Code, h2.Code, m2)
	}
	if n := len(a.st.messages); n != 3 {
		t.Fatalf("mensagens gravadas = %d, esperado 3", n)
	}
}

func TestCorpoGrandeDemais(t *testing.T) {
	a := novoAmbiente(t)
	body := `{"subject":"s","text":"` + strings.Repeat("a", maxBody) + `"}`
	if rec := a.req("PUT", "/v1/templates/x", chaveTorque, body); rec.Code != 413 {
		t.Fatalf("status %d", rec.Code)
	}
}
