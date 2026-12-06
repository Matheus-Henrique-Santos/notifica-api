package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/apikey"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
)

const (
	chaveAdmin  = "nt_admin_chave_de_teste"
	chaveLeitor = "nt_leitor_chave_de_teste"
	chaveOutro  = "nt_outro_cliente_de_teste"
)

type ambiente struct {
	h    http.Handler
	mail *fakeMail
}

func novoAmbiente(t *testing.T) ambiente {
	t.Helper()
	st := lojaPadrao()
	st.byHash[string(apikey.Hash(chaveAdmin))] = clients.Client{ID: "c1", Name: "Torque", Scopes: []string{clients.ScopeAdmin}}
	st.byHash[string(apikey.Hash(chaveLeitor))] = clients.Client{ID: "c1", Name: "Torque", Scopes: []string{clients.ScopeMessagesRead}}
	st.byHash[string(apikey.Hash(chaveOutro))] = clients.Client{ID: "c2", Name: "Meus Gastos", Scopes: []string{clients.ScopeAdmin}}
	m := &fakeMail{}
	return ambiente{
		h:    New(Deps{Store: st, DB: fakeDB{}, Mail: m, From: "Torque <nao-responda@torque.test>", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}),
		mail: m,
	}
}

func (a ambiente) req(method, path, chave, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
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

func TestEnviarMensagem(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	rec := a.req("POST", "/v1/messages", chaveTorque,
		`{"channel":"email","to":"Ana <ana@exemplo.com>","template":"lembrete","data":{"placa":"ABC1D23","nome":"Ana"}}`)
	if rec.Code != 201 {
		t.Fatalf("POST: %d %s", rec.Code, rec.Body)
	}
	var mr messageResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &mr)
	if mr.Status != "sent" || mr.To != "ana@exemplo.com" || mr.TemplateVersion != 1 {
		t.Fatalf("resposta: %+v", mr)
	}
	if len(a.mail.sent) != 1 || a.mail.sent[0].Subject != "Revisão do ABC1D23" || a.mail.sent[0].HTML != "<p>Olá, Ana</p>" {
		t.Fatalf("e-mail: %+v", a.mail.sent)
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
	casos := []struct{ body, code string }{
		{`{"channel":"sms","to":"ana@exemplo.com","template":"lembrete","data":{}}`, "unsupported_channel"},
		{`{"channel":"email","to":"não é e-mail","template":"lembrete","data":{}}`, "invalid_recipient"},
		{`{"channel":"email","to":"ana@exemplo.com","template":"nao-existe","data":{}}`, "unknown_template"},
		{`{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X"}}`, "missing_variable"},
	}
	for _, c := range casos {
		rec := a.req("POST", "/v1/messages", chaveTorque, c.body)
		if rec.Code != 422 || codigo(t, rec) != c.code {
			t.Errorf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
	}
	if len(a.mail.sent) != 0 {
		t.Fatal("enviou e-mail em pedido inválido")
	}
	if rec := a.req("POST", "/v1/messages", chaveLeitor, `{}`); rec.Code != 403 {
		t.Fatalf("leitor enviou: %d", rec.Code)
	}
}

func TestFalhaNoSMTPGravaFailed(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	a.mail.err = errors.New("dial tcp: conexão recusada")
	rec := a.req("POST", "/v1/messages", chaveTorque,
		`{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X","nome":"Ana"}}`)
	var p problem
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if rec.Code != 502 || p.Code != "delivery_failed" || p.MessageID == "" {
		t.Fatalf("falha SMTP: %d %+v", rec.Code, p)
	}
	rec = a.req("GET", "/v1/messages/"+p.MessageID, chaveLeitor, "")
	var mr messageResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &mr)
	if mr.Status != "failed" || !strings.Contains(mr.Error, "recusada") {
		t.Fatalf("mensagem: %+v", mr)
	}
}

func TestCorpoGrandeDemais(t *testing.T) {
	a := novoAmbiente(t)
	body := `{"subject":"s","text":"` + strings.Repeat("a", maxBody) + `"}`
	if rec := a.req("PUT", "/v1/templates/x", chaveTorque, body); rec.Code != 413 {
		t.Fatalf("status %d", rec.Code)
	}
}
