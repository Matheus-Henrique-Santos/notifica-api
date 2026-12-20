package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/apikey"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/optout"
)

const (
	chaveAdmin  = "nt_admin_chave_de_teste"
	chaveLeitor = "nt_leitor_chave_de_teste"
	chaveOutro  = "nt_outro_cliente_de_teste"
)

const segredoTeste = "segredo-de-teste-com-32-caracteres!"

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
		h: New(Deps{Store: st, Queue: st, DB: fakeDB{}, Now: func() time.Time { return agora },
			OptOut: optout.NewSigner(segredoTeste), BaseURL: "https://notifica.test/",
			Log: slog.New(slog.NewTextHandler(io.Discard, nil))}),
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

	// Mesma chave com outro conteúdo não é retentativa: 422, e nada é gravado.
	for _, outro := range []string{
		`{"channel":"email","to":"bia@exemplo.com","template":"lembrete","data":{"placa":"X","nome":"Ana"},"dedupe_key":"os-42-lembrete"}`,
		`{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"Y","nome":"Ana"},"dedupe_key":"os-42-lembrete"}`,
	} {
		rec := a.req("POST", "/v1/messages", chaveTorque, outro)
		if rec.Code != http.StatusUnprocessableEntity || decodeProblem(t, rec).Code != "idempotency_key_reused" {
			t.Fatalf("chave reaproveitada: %d %s", rec.Code, rec.Body)
		}
	}
	// Mesmos dados em outra ordem de chaves seguem sendo o mesmo pedido.
	reordenado := `{"dedupe_key":"os-42-lembrete","data":{"nome":"Ana","placa":"X"},"template":"lembrete","to":"ana@exemplo.com","channel":"email"}`
	if rec := a.req("POST", "/v1/messages", chaveTorque, reordenado); rec.Code != 200 {
		t.Fatalf("mesmo pedido reordenado: %d", rec.Code)
	}
	if n := len(a.st.messages); n != 3 {
		t.Fatalf("mensagens gravadas = %d, esperado 3", n)
	}
}

// Entre o pedido e a repetição o mundo muda; o pedido aceito continua aceito.
func TestRepeticaoDevolveOriginalMesmoQueAsValidacoesMudem(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	a.req("PUT", "/v1/recipients/cli-1", chaveTorque, `{"email":"ana@exemplo.com"}`)
	corpo := fmt.Sprintf(`{"channel":"email","recipient":"cli-1","template":"lembrete","data":{"placa":"X","nome":"Ana"},"dedupe_key":"k1","send_at":%q}`,
		agora.Add(5*time.Second).Format(time.RFC3339))
	primeiro := a.req("POST", "/v1/messages", chaveTorque, corpo)
	if primeiro.Code != 202 {
		t.Fatalf("pedido: %d %s", primeiro.Code, primeiro.Body)
	}
	antes := agora
	agora = agora.Add(10 * time.Second) // o send_at ficou no passado
	defer func() { agora = antes }()
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, `{"subject":"{{.novo}}","text":"{{.novo}}"}`)
	a.req("PUT", "/v1/recipients/cli-1", chaveTorque, `{"phone":"+5511987654321"}`)

	repetido := a.req("POST", "/v1/messages", chaveTorque, corpo)
	if repetido.Code != 200 || repetido.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("repetição: %d %s", repetido.Code, repetido.Body)
	}
	if n := len(a.st.messages); n != 1 {
		t.Fatalf("mensagens gravadas = %d", n)
	}
	outro := strings.Replace(corpo, `"placa":"X"`, `"placa":"Y"`, 1)
	if rec := a.req("POST", "/v1/messages", chaveTorque, outro); rec.Code != 422 || codigo(t, rec) != "idempotency_key_reused" {
		t.Fatalf("outro pedido com a chave: %d %s", rec.Code, rec.Body)
	}
}

func TestTextoQueOBancoNaoGuarda(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	msg := `{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X","nome":"%s"}}`
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "/v1/messages", fmt.Sprintf(msg, `a\u0000b`), 400},
		{"POST", "/v1/messages", fmt.Sprintf(msg, `a\\u0000b`), 202}, // barra escapada: texto comum
		{"PUT", "/v1/templates/outro", `{"subject":"a\u0000","text":"b"}`, 400},
		{"GET", "/v1/recipients/%FF", "", 404},
		{"GET", "/v1/templates/a%00b", "", 404},
	} {
		if rec := a.req(tc.method, tc.path, chaveTorque, tc.body); rec.Code != tc.status {
			t.Errorf("%s %s %s: %d %s", tc.method, tc.path, tc.body, rec.Code, rec.Body)
		}
	}
	if rec := a.req("POST", "/v1/messages", chaveTorque, fmt.Sprintf(msg, "Ana"), "Idempotency-Key", "k\xff"); rec.Code != 422 || codigo(t, rec) != "invalid_dedupe_key" {
		t.Errorf("chave fora do UTF-8: %d %s", rec.Code, rec.Body)
	}
	if rec := a.req("POST", "/v1/messages", chaveTorque, `{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"X","nome":null}}`); rec.Code != 422 || codigo(t, rec) != "missing_variable" {
		t.Errorf("variável null: %d %s", rec.Code, rec.Body)
	}
}

func TestCorpoGrandeDemais(t *testing.T) {
	a := novoAmbiente(t)
	body := `{"subject":"s","text":"` + strings.Repeat("a", maxBody) + `"}`
	if rec := a.req("PUT", "/v1/templates/x", chaveTorque, body); rec.Code != 413 {
		t.Fatalf("status %d", rec.Code)
	}
}

func (a ambiente) postJSON(t *testing.T, path, chave, body string, out any) int {
	t.Helper()
	rec := a.req("POST", path, chave, body)
	if out != nil {
		_ = json.Unmarshal(rec.Body.Bytes(), out)
	}
	return rec.Code
}

func TestDestinatarioCadastroEPreferencias(t *testing.T) {
	a := novoAmbiente(t)
	rec := a.req("PUT", "/v1/recipients/cliente-42", chaveTorque, `{"email":"ana@exemplo.com","phone":"+5511987654321"}`)
	var r recipientResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &r)
	if rec.Code != 201 || r.Timezone != "America/Sao_Paulo" || !r.Channels.Email || r.QuietHours != nil {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	if rec := a.req("PUT", "/v1/recipients/cliente-42", chaveTorque, `{"email":"ana@exemplo.com","timezone":"America/Manaus"}`); rec.Code != 200 {
		t.Fatalf("2º PUT: %d", rec.Code)
	}
	for _, body := range []string{`{"phone":"11987654321"}`, `{"timezone":"Marte/Olympus"}`, `{"email":"x"}`} {
		if rec := a.req("PUT", "/v1/recipients/cliente-42", chaveTorque, body); rec.Code != 422 || codigo(t, rec) != "invalid_recipient" {
			t.Errorf("%s: %d", body, rec.Code)
		}
	}
	if code := a.postJSON(t, "/v1/recipients/cliente-42/preferences", chaveTorque,
		`{"channels":{"whatsapp":false},"quiet_hours":{"start":"22:00","end":"07:00"}}`, &r); code != 200 ||
		!r.Channels.Email || r.Channels.WhatsApp || r.QuietHours == nil || r.QuietHours.Start != "22:00" || r.Timezone != "America/Manaus" {
		t.Fatalf("preferências: %d %+v", code, r)
	}
	// Só canais: a janela continua; quiet_hours null desliga.
	a.postJSON(t, "/v1/recipients/cliente-42/preferences", chaveTorque, `{"channels":{"push":false}}`, &r)
	if r.QuietHours == nil || r.Channels.Push {
		t.Fatalf("parcial: %+v", r)
	}
	a.postJSON(t, "/v1/recipients/cliente-42/preferences", chaveTorque, `{"quiet_hours":null}`, &r)
	if r.QuietHours != nil {
		t.Fatalf("null não desligou: %+v", r)
	}
	if code := a.postJSON(t, "/v1/recipients/cliente-42/preferences", chaveTorque, `{"quiet_hours":{"start":"25:00","end":"07:00"}}`, nil); code != 422 {
		t.Fatalf("janela inválida: %d", code)
	}
	// Isolamento entre clientes.
	if rec := a.req("GET", "/v1/recipients/cliente-42", chaveOutro, ""); rec.Code != 404 {
		t.Fatalf("outro cliente viu o destinatário: %d", rec.Code)
	}
	if code := a.postJSON(t, "/v1/recipients/cliente-42/preferences", chaveOutro, `{"channels":{"email":false}}`, nil); code != 404 {
		t.Fatalf("outro cliente mudou preferências: %d", code)
	}
}

func TestMensagemParaDestinatario(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	a.req("PUT", "/v1/templates/optout", chaveTorque, `{"subject":"Oi","text":"Sair: {{.UnsubscribeURL}}"}`)
	a.req("PUT", "/v1/recipients/cliente-42", chaveTorque, `{"email":"ana@exemplo.com"}`)
	a.req("PUT", "/v1/recipients/sem-email", chaveTorque, `{"phone":"+5511987654321"}`)
	dados := `"data":{"placa":"X","nome":"Ana"}`

	var mr messageResponse
	if code := a.postJSON(t, "/v1/messages", chaveTorque, `{"channel":"email","recipient":"cliente-42","template":"lembrete",`+dados+`}`, &mr); code != 202 ||
		mr.To != "ana@exemplo.com" || mr.Recipient != "cliente-42" || mr.SendAt != nil {
		t.Fatalf("recipient: %d %+v", code, mr)
	}
	// {{.UnsubscribeURL}} só existe com recipient, assinado para ele e o canal.
	if code := a.postJSON(t, "/v1/messages", chaveTorque, `{"channel":"email","recipient":"cliente-42","template":"optout","data":{}}`, &mr); code != 202 {
		t.Fatalf("optout: %d", code)
	}
	url, _ := a.st.messages[mr.ID].Data["UnsubscribeURL"].(string)
	token, ok := strings.CutPrefix(url, "https://notifica.test/v1/unsubscribe/")
	if alvo, err := optout.NewSigner(segredoTeste).Verify(token); !ok || err != nil || alvo != (optout.Target{ClientID: "c1", ExternalID: "cliente-42", Channel: "email"}) {
		t.Fatalf("UnsubscribeURL = %q (%v)", url, err)
	}
	if code := a.postJSON(t, "/v1/messages", chaveTorque, `{"channel":"email","to":"ana@exemplo.com","template":"optout","data":{}}`, nil); code != 422 {
		t.Fatalf("optout sem recipient: %d", code)
	}

	casos := []struct{ body, code string }{
		{`{"channel":"email","recipient":"nao-existe","template":"lembrete",` + dados + `}`, "unknown_recipient"},
		{`{"channel":"email","recipient":"sem-email","template":"lembrete",` + dados + `}`, "recipient_without_email"},
		{`{"channel":"email","to":"ana@exemplo.com","recipient":"cliente-42","template":"lembrete",` + dados + `}`, "invalid_recipient"},
		{`{"channel":"email","template":"lembrete",` + dados + `}`, "invalid_recipient"},
	}
	for _, c := range casos {
		if rec := a.req("POST", "/v1/messages", chaveTorque, c.body); rec.Code != 422 || codigo(t, rec) != c.code {
			t.Errorf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
	}
	// O destinatário de um cliente não existe para outro.
	a.req("PUT", "/v1/templates/lembrete", chaveOutro, corpoTemplate)
	if rec := a.req("POST", "/v1/messages", chaveOutro, `{"channel":"email","recipient":"cliente-42","template":"lembrete",`+dados+`}`); codigo(t, rec) != "unknown_recipient" {
		t.Fatalf("isolamento: %d %s", rec.Code, rec.Body)
	}
}

func TestCanalDesligadoSuprime(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	a.req("PUT", "/v1/recipients/cliente-42", chaveTorque, `{"email":"ana@exemplo.com"}`)
	a.postJSON(t, "/v1/recipients/cliente-42/preferences", chaveTorque, `{"channels":{"email":false}}`, nil)
	var mr messageResponse
	code := a.postJSON(t, "/v1/messages", chaveTorque, `{"channel":"email","recipient":"cliente-42","template":"lembrete","data":{"placa":"X","nome":"Ana"}}`, &mr)
	if code != 200 || mr.Status != "suppressed" {
		t.Fatalf("canal desligado: %d %+v", code, mr)
	}
}

func TestHorarioDeSilencioAdiaParaOFimDaJanela(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	a.req("PUT", "/v1/recipients/sp", chaveTorque, `{"email":"sp@exemplo.com"}`)
	a.req("PUT", "/v1/recipients/manaus", chaveTorque, `{"email":"am@exemplo.com","timezone":"America/Manaus"}`)
	for _, id := range []string{"sp", "manaus"} {
		a.postJSON(t, "/v1/recipients/"+id+"/preferences", chaveTorque, `{"quiet_hours":{"start":"22:00","end":"07:00"}}`, nil)
	}
	corpo := func(id, sendAt string) string {
		return `{"channel":"email","recipient":"` + id + `","template":"lembrete","data":{"placa":"X","nome":"Ana"},"send_at":"` + sendAt + `"}`
	}
	var mr messageResponse
	// 23:00 em SP → 07:00 do dia seguinte em SP (10:00Z).
	a.postJSON(t, "/v1/messages", chaveTorque, corpo("sp", "2026-12-07T23:00:00-03:00"), &mr)
	if mr.SendAt == nil || !mr.SendAt.Equal(time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("SP: %+v", mr.SendAt)
	}
	// O mesmo instante em Manaus é 22:00 → 07:00 de Manaus (11:00Z).
	a.postJSON(t, "/v1/messages", chaveTorque, corpo("manaus", "2026-12-07T23:00:00-03:00"), &mr)
	if mr.SendAt == nil || !mr.SendAt.Equal(time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("Manaus: %+v", mr.SendAt)
	}
	// Fora da janela o horário pedido é mantido.
	a.postJSON(t, "/v1/messages", chaveTorque, corpo("sp", "2026-12-07T15:00:00-03:00"), &mr)
	if mr.SendAt == nil || !mr.SendAt.Equal(time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)) {
		t.Fatalf("fora da janela: %+v", mr.SendAt)
	}
}

func TestDescadastroPorLink(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/recipients/cliente-42", chaveTorque, `{"email":"ana@exemplo.com"}`)
	token := optout.NewSigner(segredoTeste).Token(optout.Target{ClientID: "c1", ExternalID: "cliente-42", Channel: "email"})

	// GET só confirma (scanners de link não descadastram ninguém).
	rec := do(a.h, "GET", "/v1/unsubscribe/"+token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<form method=\"post\">") || !strings.Contains(rec.Body.String(), "de Torque") {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	if !a.st.dest["c1/cliente-42"].Channels.Email {
		t.Fatal("GET desligou o canal")
	}
	for range 2 { // repetir é inofensivo
		if rec := do(a.h, "POST", "/v1/unsubscribe/"+token, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Descadastro concluído") {
			t.Fatalf("POST: %d %s", rec.Code, rec.Body)
		}
	}
	if a.st.dest["c1/cliente-42"].Channels.Email {
		t.Fatal("canal continua ligado")
	}
	adulterado := token[:len(token)-3] + "AAA"
	if rec := do(a.h, "POST", "/v1/unsubscribe/"+adulterado, ""); rec.Code != 400 {
		t.Fatalf("token adulterado: %d", rec.Code)
	}
	outroSegredo := optout.NewSigner("outro-segredo-qualquer-com-32-chars").Token(optout.Target{ClientID: "c1", ExternalID: "cliente-42", Channel: "email"})
	if rec := do(a.h, "GET", "/v1/unsubscribe/"+outroSegredo, ""); rec.Code != 400 {
		t.Fatalf("outro segredo: %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Security-Policy"); !strings.Contains(ct, "default-src 'none'") {
		t.Fatalf("CSP: %q", ct)
	}
}
