package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/apikey"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

type fakeWebhooks struct {
	list    []webhooks.Webhook
	applied []whatsapp.StatusUpdate
}

func (f *fakeWebhooks) CreateWebhook(_ context.Context, clientID, url string, events []string, secret string) (webhooks.Webhook, error) {
	w := webhooks.Webhook{ID: "11111111-1111-1111-1111-11111111111" + string(rune('0'+len(f.list))), ClientID: clientID,
		URL: url, Events: events, Secret: secret, CreatedAt: time.Now()}
	f.list = append(f.list, w)
	return w, nil
}

func (f *fakeWebhooks) CountWebhooks(_ context.Context, clientID string) (int, error) {
	n := 0
	for _, w := range f.list {
		if w.ClientID == clientID {
			n++
		}
	}
	return n, nil
}

func (f *fakeWebhooks) Webhooks(_ context.Context, clientID string) ([]webhooks.Webhook, error) {
	var out []webhooks.Webhook
	for _, w := range f.list {
		if w.ClientID == clientID {
			out = append(out, w)
		}
	}
	return out, nil
}

func (f *fakeWebhooks) DeactivateWebhook(_ context.Context, clientID, id string) error {
	for i, w := range f.list {
		if w.ID == id && w.ClientID == clientID {
			f.list = append(f.list[:i], f.list[i+1:]...)
			return nil
		}
	}
	return webhooks.ErrNotFound
}

func (f *fakeWebhooks) Deliveries(_ context.Context, clientID, id string, _ int) ([]webhooks.Delivery, error) {
	for _, w := range f.list {
		if w.ID == id && w.ClientID == clientID {
			return []webhooks.Delivery{{ID: "d1", EventType: webhooks.EventSent, Status: webhooks.DeliveryPending}}, nil
		}
	}
	return nil, webhooks.ErrNotFound
}

func (f *fakeWebhooks) ApplyProviderStatus(_ context.Context, u whatsapp.StatusUpdate) (bool, error) {
	f.applied = append(f.applied, u)
	return u.MessageID == "wamid.CONHECIDO", nil
}

func novoComWebhooks(t *testing.T, allowPrivate bool) (http.Handler, *fakeWebhooks) {
	t.Helper()
	fw := &fakeWebhooks{}
	loja := lojaPadrao()
	loja.byHash[string(apikey.Hash(chaveTorque))] = clients.Client{ID: "c1", Name: "Torque",
		Scopes: []string{clients.ScopeMessagesWrite, clients.ScopeMessagesRead}}
	dns := func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "interno.exemplo.com" {
			return []netip.Addr{netip.MustParseAddr("10.0.0.7")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	h := New(Deps{Store: loja, Queue: loja, DB: fakeDB{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Webhooks: WebhookDeps{Store: fw, AllowPrivate: allowPrivate, Resolve: dns,
			Meta: fw, AppSecret: "segredo-do-app", VerifyToken: "token-de-verificacao"}})
	return h, fw
}

func send(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+chaveTorque)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCriarWebhook(t *testing.T) {
	h, fw := novoComWebhooks(t, false)

	rec := send(h, "POST", "/v1/webhooks", `{"url":"https://torque.exemplo.com/hooks","events":["message.sent","message.sent","message.failed"]}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("criar = %d %s", rec.Code, rec.Body)
	}
	var got webhookResponse
	_ = json.NewDecoder(rec.Body).Decode(&got)
	if !strings.HasPrefix(got.Secret, "whsec_") || len(got.Events) != 2 || rec.Header().Get("Location") != "/v1/webhooks/"+got.ID {
		t.Fatalf("resposta: %+v", got)
	}

	// A lista nunca devolve o segredo.
	rec = send(h, "GET", "/v1/webhooks", "", nil)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "whsec_") {
		t.Fatalf("lista = %d %s", rec.Code, rec.Body)
	}

	casos := map[string]string{
		`{"url":"https://torque.exemplo.com/h","events":[]}`:                     "invalid_events",
		`{"url":"https://torque.exemplo.com/h","events":["message.lido"]}`:       "invalid_events",
		`{"url":"http://torque.exemplo.com/h","events":["message.sent"]}`:        "invalid_url",
		`{"url":"https://interno.exemplo.com/h","events":["message.sent"]}`:      "invalid_url",
		`{"url":"https://169.254.169.254/x","events":["message.sent"]}`:          "invalid_url",
		`{"url":"https://torque.exemplo.com/h","events":["message.sent"],"x":1}`: "invalid_request",
	}
	for body, code := range casos {
		rec := send(h, "POST", "/v1/webhooks", body, nil)
		if rec.Code/100 != 4 || decodeProblem(t, rec).Code != code {
			t.Errorf("%s → %d (quer %s)", body, rec.Code, code)
		}
	}
	if len(fw.list) != 1 {
		t.Fatalf("inscrições = %d", len(fw.list))
	}

	// Limite por cliente.
	for len(fw.list) < MaxWebhooksPerClient {
		fw.list = append(fw.list, webhooks.Webhook{ID: "x", ClientID: "c1"})
	}
	rec = send(h, "POST", "/v1/webhooks", `{"url":"https://torque.exemplo.com/h","events":["message.sent"]}`, nil)
	if rec.Code != 422 || decodeProblem(t, rec).Code != "too_many_webhooks" {
		t.Fatalf("limite = %d", rec.Code)
	}
}

func TestWebhookLocalSoEmDesenvolvimento(t *testing.T) {
	h, _ := novoComWebhooks(t, true)
	rec := send(h, "POST", "/v1/webhooks", `{"url":"http://localhost:9000/hook","events":["message.read"]}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("dev = %d %s", rec.Code, rec.Body)
	}
}

func TestRemoverEEntregasDeWebhookAlheio(t *testing.T) {
	h, fw := novoComWebhooks(t, false)
	fw.list = append(fw.list, webhooks.Webhook{ID: "22222222-2222-2222-2222-222222222222", ClientID: "outro"})
	for _, r := range []struct{ method, path string }{
		{"DELETE", "/v1/webhooks/22222222-2222-2222-2222-222222222222"},
		{"GET", "/v1/webhooks/22222222-2222-2222-2222-222222222222/deliveries"},
	} {
		rec := send(h, r.method, r.path, "", nil)
		if rec.Code != 404 || decodeProblem(t, rec).Code != "webhook_not_found" {
			t.Fatalf("%s %s = %d", r.method, r.path, rec.Code)
		}
	}
	if rec := send(h, "GET", "/v1/webhooks/x/deliveries?limit=0", "", nil); rec.Code != 422 {
		t.Fatalf("limit=0 = %d", rec.Code)
	}
}

func assinarMeta(body string) string {
	m := hmac.New(sha256.New, []byte("segredo-do-app"))
	m.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func TestCallbackDaMeta(t *testing.T) {
	h, fw := novoComWebhooks(t, false)

	rec := send(h, "GET", "/v1/whatsapp/webhook?hub.mode=subscribe&hub.verify_token=token-de-verificacao&hub.challenge=987", "", nil)
	if rec.Code != 200 || rec.Body.String() != "987" {
		t.Fatalf("desafio = %d %q", rec.Code, rec.Body)
	}
	if rec := send(h, "GET", "/v1/whatsapp/webhook?hub.mode=subscribe&hub.verify_token=errado&hub.challenge=1", "", nil); rec.Code != 403 {
		t.Fatalf("token errado = %d", rec.Code)
	}

	body := `{"object":"whatsapp_business_account","entry":[{"changes":[{"field":"messages","value":{"statuses":[` +
		`{"id":"wamid.CONHECIDO","status":"delivered","timestamp":"1765000000"},{"id":"wamid.OUTRO","status":"read","timestamp":"1765000001"}]}}]}]}`
	if rec := send(h, "POST", "/v1/whatsapp/webhook", body, map[string]string{"X-Hub-Signature-256": "sha256=00"}); rec.Code != 401 {
		t.Fatalf("assinatura errada = %d", rec.Code)
	}
	if len(fw.applied) != 0 {
		t.Fatal("aplicou status sem assinatura válida")
	}
	rec = send(h, "POST", "/v1/whatsapp/webhook", body, map[string]string{"X-Hub-Signature-256": assinarMeta(body)})
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"matched":1,"received":2}` {
		t.Fatalf("callback = %d %s", rec.Code, rec.Body)
	}
	if len(fw.applied) != 2 || fw.applied[0].Status != "delivered" {
		t.Fatalf("aplicados: %+v", fw.applied)
	}

	// wamid desconhecido e recente: o envio pode ainda não ter gravado o wamid → 503 para a Meta reenviar.
	recente := fmt.Sprintf(`{"object":"whatsapp_business_account","entry":[{"changes":[{"field":"messages","value":{"statuses":[`+
		`{"id":"wamid.CONHECIDO","status":"read","timestamp":"%d"},{"id":"wamid.AINDA_NAO","status":"delivered","timestamp":"%d"}]}}]}]}`,
		time.Now().Unix(), time.Now().Unix())
	rec = send(h, "POST", "/v1/whatsapp/webhook", recente, map[string]string{"X-Hub-Signature-256": assinarMeta(recente)})
	if rec.Code != 503 || rec.Header().Get("Retry-After") == "" || decodeProblem(t, rec).Code != "message_not_recorded_yet" {
		t.Fatalf("wamid recente desconhecido = %d %s", rec.Code, rec.Body)
	}
}
