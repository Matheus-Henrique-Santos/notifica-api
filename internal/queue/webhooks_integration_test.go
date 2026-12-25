package queue

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

type recebido struct {
	sig, tipo, entrega string
	traceparent        string
	tracestate         string
	corpo              []byte
	evento             webhooks.Event
}

// receptor imita o sistema cliente; /instavel responde 500 na 1ª vez.
type receptor struct {
	mu    sync.Mutex
	por   map[string][]recebido
	falha map[string]int
}

func (r *receptor) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	corpo, _ := io.ReadAll(req.Body)
	var ev webhooks.Event
	_ = json.Unmarshal(corpo, &ev)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.falha[req.URL.Path] > 0 {
		r.falha[req.URL.Path]--
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	r.por[req.URL.Path] = append(r.por[req.URL.Path], recebido{
		sig: req.Header.Get(webhooks.SignatureHeader), tipo: req.Header.Get(webhooks.EventHeader),
		entrega: req.Header.Get(webhooks.DeliveryHeader), corpo: corpo, evento: ev,
		traceparent: req.Header.Get("traceparent"), tracestate: req.Header.Get("tracestate"),
	})
	w.WriteHeader(http.StatusNoContent)
}

// eventos devolve os eventos de um tipo para uma mensagem recebidos no caminho.
func (r *receptor) eventos(path, tipo, messageID string) []recebido {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []recebido
	for _, e := range r.por[path] {
		if e.evento.Type == tipo && e.evento.Data.ID == messageID {
			out = append(out, e)
		}
	}
	return out
}

func (r *receptor) esperar(t *testing.T, path, tipo, messageID string) recebido {
	t.Helper()
	prazo := time.Now().Add(30 * time.Second)
	for time.Now().Before(prazo) {
		if e := r.eventos(path, tipo, messageID); len(e) > 0 {
			return e[0]
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s de %s não chegou em %s", tipo, messageID, path)
	return recebido{}
}

func TestWebhooksIntegracao(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	rec := &receptor{por: map[string][]recebido{}, falha: map[string]int{"/instavel": 1}}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	torque, _, err := s.CreateClient(ctx, "Torque", []string{clients.ScopeAdmin})
	if err != nil {
		t.Fatal(err)
	}
	outro, _, err := s.CreateClient(ctx, "controlador_agendas", []string{clients.ScopeAdmin})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{torque.ID, outro.ID} {
		if _, _, err := s.SaveTemplate(ctx, c, templates.Template{Name: "aviso", Subject: "Aviso", Text: "Olá {{.nome}}"}); err != nil {
			t.Fatal(err)
		}
	}
	whTorque, err := s.CreateWebhook(ctx, torque.ID, srv.URL+"/torque", webhooks.Events, "whsec_torque")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateWebhook(ctx, outro.ID, srv.URL+"/outro", webhooks.Events, "whsec_outro"); err != nil {
		t.Fatal(err)
	}

	q, err := New(s, &fakeMail{falhas: map[string]int{"fora@exemplo.com": -1}, tries: map[string]int{}},
		"Torque <nao-responda@torque.test>", slog.New(slog.NewTextHandler(io.Discard, nil)),
		Options{MaxAttempts: 2, RetryBase: 20 * time.Millisecond, WebhookHTTP: webhooks.NewHTTPClient(true, 5*time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)

	pedido := func(clientID, to string) messages.Message {
		return messages.Message{ClientID: clientID, Channel: "email", Recipient: to, Template: "aviso", TemplateVersion: 1,
			Data: map[string]any{"nome": "Ana"}}
	}

	var enviada messages.Message
	t.Run("sent → evento assinado só para o dono da mensagem", func(t *testing.T) {
		m, _, err := q.Enqueue(ctx, pedido(torque.ID, "ana@exemplo.com"))
		if err != nil {
			t.Fatal(err)
		}
		enviada = esperar(t, s, torque.ID, m.ID)
		e := rec.esperar(t, "/torque", webhooks.EventSent, m.ID)
		if err := webhooks.Verify("whsec_torque", e.sig, e.corpo, time.Now(), webhooks.Tolerance); err != nil {
			t.Fatalf("assinatura: %v (%s)", err, e.sig)
		}
		if err := webhooks.Verify("whsec_outro", e.sig, e.corpo, time.Now(), webhooks.Tolerance); err == nil {
			t.Fatal("assinatura vale com o segredo de outro cliente")
		}
		if e.tipo != webhooks.EventSent || e.entrega == "" || e.evento.Data.Status != messages.StatusSent ||
			e.evento.Data.To != "ana@exemplo.com" || e.evento.Data.SentAt == nil {
			t.Fatalf("evento: %+v", e)
		}
		time.Sleep(300 * time.Millisecond)
		if n := len(rec.eventos("/outro", webhooks.EventSent, m.ID)); n != 0 {
			t.Fatalf("outro cliente recebeu %d eventos da mensagem do Torque", n)
		}
		ds, err := s.Deliveries(ctx, torque.ID, whTorque.ID, 50)
		if err != nil || len(ds) == 0 || ds[0].Status != webhooks.DeliveryDelivered || ds[0].Attempts != 1 ||
			ds[0].LastStatusCode == nil || *ds[0].LastStatusCode != 204 {
			t.Fatalf("entregas: %+v %v", ds, err)
		}
		if _, err := s.Deliveries(ctx, outro.ID, whTorque.ID, 50); !errors.Is(err, webhooks.ErrNotFound) {
			t.Fatalf("outro cliente leu as entregas do Torque: %v", err)
		}
		if err := s.DeactivateWebhook(ctx, outro.ID, whTorque.ID); !errors.Is(err, webhooks.ErrNotFound) {
			t.Fatalf("outro cliente removeu o webhook do Torque: %v", err)
		}
	})

	t.Run("envio esgotado → message.failed", func(t *testing.T) {
		m, _, err := q.Enqueue(ctx, pedido(torque.ID, "fora@exemplo.com"))
		if err != nil {
			t.Fatal(err)
		}
		e := rec.esperar(t, "/torque", webhooks.EventFailed, m.ID)
		if e.evento.Data.Status != messages.StatusFailed || e.evento.Data.Attempts != 2 || e.evento.Data.Error == "" {
			t.Fatalf("evento: %+v", e.evento)
		}
	})

	t.Run("canal desligado → message.suppressed", func(t *testing.T) {
		p := pedido(torque.ID, "optout@exemplo.com")
		p.Status = messages.StatusSuppressed
		m, _, err := q.Enqueue(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		rec.esperar(t, "/torque", webhooks.EventSuppressed, m.ID)
	})

	t.Run("confirmações da Meta atualizam a mensagem sem evento duplicado", func(t *testing.T) {
		if err := s.SetProviderID(ctx, enviada.ID, "wamid.TESTE1"); err != nil {
			t.Fatal(err)
		}
		lida := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		aplicar := func(status string, at time.Time, erro string) bool {
			found, err := s.ApplyProviderStatus(ctx, whatsapp.StatusUpdate{MessageID: "wamid.TESTE1", Status: status, At: at, Error: erro})
			if err != nil {
				t.Fatal(err)
			}
			return found
		}
		// Fora de ordem: lida chega antes de entregue.
		aplicar(whatsapp.StatusRead, lida, "")
		aplicar(whatsapp.StatusDelivered, lida.Add(-time.Minute), "")
		aplicar(whatsapp.StatusRead, lida.Add(time.Minute), "")
		m, err := s.MessageByID(ctx, torque.ID, enviada.ID)
		if err != nil || m.ReadAt == nil || !m.ReadAt.Equal(lida) || m.DeliveredAt == nil || m.Status != messages.StatusSent {
			t.Fatalf("mensagem: %+v %v", m, err)
		}
		e := rec.esperar(t, "/torque", webhooks.EventRead, enviada.ID)
		if e.evento.Data.ProviderMessageID != "wamid.TESTE1" || e.evento.Data.ReadAt == nil {
			t.Fatalf("evento read: %+v", e.evento.Data)
		}
		if !aplicar(whatsapp.StatusDelivered, lida, "") {
			t.Fatal("wamid conhecido não encontrado")
		}
		// Falha tardia (depois de sent): vira failed com o erro padrão.
		aplicar(whatsapp.StatusFailed, lida, "")
		m, _ = s.MessageByID(ctx, torque.ID, enviada.ID)
		if m.Status != messages.StatusFailed || m.Error == "" || m.SentAt == nil {
			t.Fatalf("falha tardia da Meta: %+v", m)
		}
		rec.esperar(t, "/torque", webhooks.EventFailed, enviada.ID)
		time.Sleep(300 * time.Millisecond)
		if n := len(rec.eventos("/torque", webhooks.EventRead, enviada.ID)); n != 1 {
			t.Fatalf("message.read entregue %d vezes", n)
		}
		if n := len(rec.eventos("/torque", webhooks.EventDelivered, enviada.ID)); n != 0 {
			t.Fatalf("message.delivered depois de lida gerou %d eventos", n)
		}
		if found, err := s.ApplyProviderStatus(ctx, whatsapp.StatusUpdate{MessageID: "wamid.DESCONHECIDO", Status: "read", At: lida}); err != nil || found {
			t.Fatalf("wamid desconhecido: %v %v", found, err)
		}
	})

	t.Run("receptor responde 500 e depois aceita → delivered na 2ª tentativa", func(t *testing.T) {
		wh, err := s.CreateWebhook(ctx, outro.ID, srv.URL+"/instavel", []string{webhooks.EventSent}, "whsec_instavel")
		if err != nil {
			t.Fatal(err)
		}
		m, _, err := q.Enqueue(ctx, pedido(outro.ID, "bia@exemplo.com"))
		if err != nil {
			t.Fatal(err)
		}
		rec.esperar(t, "/instavel", webhooks.EventSent, m.ID)
		var ds []webhooks.Delivery
		for range 50 {
			ds, err = s.Deliveries(ctx, outro.ID, wh.ID, 10)
			if err == nil && len(ds) == 1 && ds[0].Status == webhooks.DeliveryDelivered {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if len(ds) != 1 || ds[0].Status != webhooks.DeliveryDelivered || ds[0].Attempts != 2 {
			t.Fatalf("entregas: %+v %v", ds, err)
		}
	})

	t.Run("webhook removido não recebe novos eventos", func(t *testing.T) {
		if err := s.DeactivateWebhook(ctx, torque.ID, whTorque.ID); err != nil {
			t.Fatal(err)
		}
		antes, _ := s.Deliveries(ctx, torque.ID, whTorque.ID, 200)
		m, _, err := q.Enqueue(ctx, pedido(torque.ID, "depois@exemplo.com"))
		if err != nil {
			t.Fatal(err)
		}
		if esperar(t, s, torque.ID, m.ID).Status != messages.StatusSent {
			t.Fatal("mensagem não foi enviada")
		}
		depois, _ := s.Deliveries(ctx, torque.ID, whTorque.ID, 200)
		if len(depois) != len(antes) {
			t.Fatalf("webhook removido ganhou %d entregas", len(depois)-len(antes))
		}
		ativos, _ := s.Webhooks(ctx, torque.ID)
		if len(ativos) != 0 {
			t.Fatalf("lista ainda mostra %d webhooks", len(ativos))
		}
	})
}
