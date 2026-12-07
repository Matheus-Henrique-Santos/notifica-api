package httpapi

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/optout"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

type fakeWhatsAppStore struct {
	contas map[string][2]string // clientID → phone_number_id, token cifrado
	saida  []whatsapp.OutboxEntry
}

func (f *fakeWhatsAppStore) SetWhatsAppAccount(_ context.Context, clientID, id, sealed string) error {
	f.contas[clientID] = [2]string{id, sealed}
	return nil
}

func (f *fakeWhatsAppStore) WhatsAppAccount(_ context.Context, clientID string) (string, string, error) {
	c, ok := f.contas[clientID]
	if !ok {
		return "", "", whatsapp.ErrNoAccount
	}
	return c[0], c[1], nil
}

func (f *fakeWhatsAppStore) DevOutbox(context.Context, string, int) ([]whatsapp.OutboxEntry, error) {
	return f.saida, nil
}

const chaveServidor = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

func ambienteWhatsApp(t *testing.T, devOutbox bool) (ambiente, *fakeWhatsAppStore, *whatsapp.Sealer) {
	t.Helper()
	a := novoAmbiente(t)
	sealer, err := whatsapp.NewSealer(chaveServidor)
	if err != nil {
		t.Fatal(err)
	}
	ws := &fakeWhatsAppStore{contas: map[string][2]string{}}
	a.h = New(Deps{Store: a.st, Queue: a.st, DB: fakeDB{}, Now: func() time.Time { return agora },
		OptOut: optout.NewSigner(segredoTeste), BaseURL: "https://notifica.test/",
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		WhatsApp: WhatsAppDeps{Store: ws, Sealer: sealer, DevOutbox: devOutbox}})
	return a, ws, sealer
}

const templateWhatsApp = `{"whatsapp":{"name":"lembrete_revisao","language":"pt_BR","params":["{{.nome}}","{{.placa}}"]}}`

func TestMensagemWhatsApp(t *testing.T) {
	a, _, _ := ambienteWhatsApp(t, false)
	if rec := a.req("PUT", "/v1/templates/wa", chaveTorque, templateWhatsApp); rec.Code != 201 || !strings.Contains(rec.Body.String(), `"lembrete_revisao"`) {
		t.Fatalf("template só WhatsApp: %d %s", rec.Code, rec.Body)
	}
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	a.req("PUT", "/v1/recipients/com-fone", chaveTorque, `{"email":"ana@exemplo.com","phone":"+5511987654321"}`)
	a.req("PUT", "/v1/recipients/sem-fone", chaveTorque, `{"email":"bia@exemplo.com"}`)
	dados := `"data":{"nome":"Ana","placa":"ABC1D23"}`

	var mr messageResponse
	if code := a.postJSON(t, "/v1/messages", chaveTorque, `{"channel":"whatsapp","to":"+55 (11) 98765-4321","template":"wa",`+dados+`}`, &mr); code != 202 ||
		mr.To != "+5511987654321" || mr.Channel != "whatsapp" {
		t.Fatalf("to: %d %+v", code, mr)
	}
	if code := a.postJSON(t, "/v1/messages", chaveTorque, `{"channel":"whatsapp","recipient":"com-fone","template":"wa",`+dados+`}`, &mr); code != 202 || mr.To != "+5511987654321" {
		t.Fatalf("recipient: %d %+v", code, mr)
	}
	casos := []struct{ corpo, codigo string }{
		{`{"channel":"whatsapp","recipient":"sem-fone","template":"wa",` + dados + `}`, "recipient_without_phone"},
		{`{"channel":"whatsapp","to":"11987654321","template":"wa",` + dados + `}`, "invalid_recipient"},
		{`{"channel":"whatsapp","to":"+5511987654321","template":"lembrete",` + dados + `}`, "template_without_whatsapp"},
		{`{"channel":"email","to":"ana@exemplo.com","template":"wa",` + dados + `}`, "template_without_email"},
		{`{"channel":"whatsapp","to":"+5511987654321","template":"wa","data":{"nome":"Ana"}}`, "missing_variable"},
		{`{"channel":"sms","to":"+5511987654321","template":"wa",` + dados + `}`, "unsupported_channel"},
	}
	for _, c := range casos {
		rec := a.req("POST", "/v1/messages", chaveTorque, c.corpo)
		if rec.Code != 422 || codigo(t, rec) != c.codigo {
			t.Errorf("%s: %d %s (esperado 422 %s)", c.corpo, rec.Code, rec.Body, c.codigo)
		}
	}
	if rec := a.req("PUT", "/v1/templates/ruim", chaveTorque, `{"whatsapp":{"name":"Com Espaço","language":"pt_BR"}}`); rec.Code != 422 {
		t.Fatalf("nome de template da Meta inválido: %d", rec.Code)
	}
}

func TestContaWhatsAppTokenCifradoESoAdmin(t *testing.T) {
	a, ws, sealer := ambienteWhatsApp(t, false)
	const token = "EAAGsegredo-do-cliente-0123456789"
	corpo := `{"phone_number_id":"106540352242922","access_token":"` + token + `"}`
	if rec := a.req("PUT", "/v1/channels/whatsapp", chaveTorque, corpo); rec.Code != 403 {
		t.Fatalf("sem admin: %d", rec.Code)
	}
	rec := a.req("PUT", "/v1/channels/whatsapp", chaveAdmin, corpo)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), token) {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	salvo := ws.contas["c1"]
	if salvo[0] != "106540352242922" || strings.Contains(salvo[1], token) {
		t.Fatalf("token gravado em claro: %v", salvo)
	}
	if aberto, err := sealer.Open(salvo[1], "c1"); err != nil || aberto != token {
		t.Fatalf("token cifrado não abre para o dono: %q %v", aberto, err)
	}
	rec = a.req("GET", "/v1/channels/whatsapp", chaveLeitor, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"configured":true`) || strings.Contains(rec.Body.String(), "EAAG") {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	if rec := a.req("GET", "/v1/channels/whatsapp", chaveOutro, ""); !strings.Contains(rec.Body.String(), `"configured":false`) {
		t.Fatalf("outro cliente vê a conta: %s", rec.Body)
	}
	for _, ruim := range []string{`{"phone_number_id":"+5511987654321","access_token":"` + token + `"}`, `{"phone_number_id":"106540352242922","access_token":"curto"}`} {
		if rec := a.req("PUT", "/v1/channels/whatsapp", chaveAdmin, ruim); rec.Code != 422 {
			t.Errorf("%s: %d", ruim, rec.Code)
		}
	}
	// Caixa de saída fake só existe quando ligada.
	if rec := a.req("GET", "/v1/dev/outbox", chaveAdmin, ""); rec.Code != 404 {
		t.Fatalf("dev/outbox deveria estar fora: %d", rec.Code)
	}
	b, _, _ := ambienteWhatsApp(t, true)
	if rec := b.req("GET", "/v1/dev/outbox", chaveAdmin, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("dev/outbox: %d %s", rec.Code, rec.Body)
	}
}
