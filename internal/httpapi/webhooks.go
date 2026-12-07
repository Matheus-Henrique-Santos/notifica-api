package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/store"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

// WebhookStore guarda as inscrições de webhook e o log de entregas.
type WebhookStore interface {
	CreateWebhook(ctx context.Context, clientID, url string, events []string, secret string) (webhooks.Webhook, error)
	CountWebhooks(ctx context.Context, clientID string) (int, error)
	Webhooks(ctx context.Context, clientID string) ([]webhooks.Webhook, error)
	DeactivateWebhook(ctx context.Context, clientID, id string) error
	Deliveries(ctx context.Context, clientID, webhookID string, limit int) ([]webhooks.Delivery, error)
}

// ProviderStatusStore aplica as confirmações do WhatsApp às mensagens.
type ProviderStatusStore interface {
	ApplyProviderStatus(ctx context.Context, u whatsapp.StatusUpdate) (bool, error)
}

var _ WebhookStore = (*store.Store)(nil)
var _ ProviderStatusStore = (*store.Store)(nil)

// WebhookDeps liga os webhooks de status (Store nil = rotas fora).
type WebhookDeps struct {
	Store WebhookStore
	// AllowPrivate aceita http:// e destino local (só fora de production).
	AllowPrivate bool
	Resolve      webhooks.Resolver // padrão: DNS do sistema
	// Meta recebe as confirmações do WhatsApp (AppSecret vazio = rota fora).
	Meta        ProviderStatusStore
	AppSecret   string
	VerifyToken string
}

// MaxWebhooksPerClient limita as inscrições ativas de um cliente.
const MaxWebhooksPerClient = 10

type webhookRequest struct {
	URL    string   `json:"url"`
	Events []string `json:"events"`
}

type webhookResponse struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Events    []string  `json:"events"`
	Secret    string    `json:"secret,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

func toWebhookResponse(w webhooks.Webhook) webhookResponse {
	return webhookResponse{ID: w.ID, URL: w.URL, Events: w.Events, Secret: w.Secret, CreatedAt: w.CreatedAt}
}

// postWebhook inscreve uma URL; o segredo whsec_ só aparece nesta resposta.
func (s *server) postWebhook(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	var req webhookRequest
	if !decode(w, r, &req) {
		return
	}
	if len(req.Events) == 0 {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_events", "informe ao menos um evento: message.sent, message.failed, message.suppressed, message.delivered, message.read")
		return
	}
	var events []string
	for _, e := range req.Events {
		if !webhooks.ValidEvent(e) {
			writeProblem(w, http.StatusUnprocessableEntity, "invalid_events", "evento desconhecido: "+e)
			return
		}
		if !slices.Contains(events, e) {
			events = append(events, e)
		}
	}
	resolve := s.webhooks.Resolve
	if resolve == nil {
		resolve = webhooks.DefaultResolver
	}
	if err := webhooks.ValidateURL(r.Context(), req.URL, s.webhooks.AllowPrivate, resolve); err != nil {
		msg := err.Error()
		if errors.Is(err, webhooks.ErrPrivateAddress) {
			msg = "a url aponta para rede interna (IP privado, loopback ou reservado)"
		}
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_url", msg)
		return
	}
	n, err := s.webhooks.Store.CountWebhooks(r.Context(), c.ID)
	if err != nil {
		s.internalError(w, "contar webhooks", err)
		return
	}
	if n >= MaxWebhooksPerClient {
		writeProblem(w, http.StatusUnprocessableEntity, "too_many_webhooks", "limite de "+strconv.Itoa(MaxWebhooksPerClient)+" webhooks ativos por cliente")
		return
	}
	secret, err := webhooks.NewSecret()
	if err != nil {
		s.internalError(w, "gerar segredo", err)
		return
	}
	wh, err := s.webhooks.Store.CreateWebhook(r.Context(), c.ID, req.URL, events, secret)
	if err != nil {
		s.internalError(w, "criar webhook", err)
		return
	}
	w.Header().Set("Location", "/v1/webhooks/"+wh.ID)
	writeJSON(w, http.StatusCreated, toWebhookResponse(wh))
}

func (s *server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	list, err := s.webhooks.Store.Webhooks(r.Context(), c.ID)
	if err != nil {
		s.internalError(w, "listar webhooks", err)
		return
	}
	out := make([]webhookResponse, 0, len(list))
	for _, wh := range list {
		wh.Secret = ""
		out = append(out, toWebhookResponse(wh))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *server) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	err := s.webhooks.Store.DeactivateWebhook(r.Context(), c.ID, r.PathValue("id"))
	if errors.Is(err, webhooks.ErrNotFound) {
		writeProblem(w, http.StatusNotFound, "webhook_not_found", "webhook não encontrado")
		return
	}
	if err != nil {
		s.internalError(w, "remover webhook", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type deliveryResponse struct {
	ID             string     `json:"id"`
	EventID        string     `json:"eventId"`
	EventType      string     `json:"eventType"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	LastStatusCode *int       `json:"lastStatusCode,omitempty"`
	LastError      string     `json:"lastError,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	DeliveredAt    *time.Time `json:"deliveredAt,omitempty"`
}

// listDeliveries mostra as últimas entregas (padrão 50, máx. 200) para depurar o receptor.
func (s *server) listDeliveries(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeProblem(w, http.StatusUnprocessableEntity, "invalid_limit", "limit deve estar entre 1 e 200")
			return
		}
		limit = n
	}
	list, err := s.webhooks.Store.Deliveries(r.Context(), c.ID, r.PathValue("id"), limit)
	if errors.Is(err, webhooks.ErrNotFound) {
		writeProblem(w, http.StatusNotFound, "webhook_not_found", "webhook não encontrado")
		return
	}
	if err != nil {
		s.internalError(w, "listar entregas", err)
		return
	}
	out := make([]deliveryResponse, 0, len(list))
	for _, d := range list {
		out = append(out, deliveryResponse{ID: d.ID, EventID: d.EventID, EventType: d.EventType, Status: d.Status,
			Attempts: d.Attempts, LastStatusCode: d.LastStatusCode, LastError: d.LastError,
			CreatedAt: d.CreatedAt, DeliveredAt: d.DeliveredAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// metaVerify responde ao desafio que a Meta faz ao cadastrar a URL de callback.
func (s *server) metaVerify(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	token := q.Get("hub.verify_token")
	if q.Get("hub.mode") != "subscribe" || s.webhooks.VerifyToken == "" ||
		subtle.ConstantTimeCompare([]byte(token), []byte(s.webhooks.VerifyToken)) != 1 {
		writeProblem(w, http.StatusForbidden, "invalid_verify_token", "hub.verify_token não confere")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, q.Get("hub.challenge"))
}

// unknownStatusRetryWindow: um status de wamid ainda desconhecido com menos que
// isso de idade pode ter chegado antes do COMMIT que grava o wamid (o envio
// acabou de voltar da Meta); responde 503 para a Meta reenviar em seguida.
const unknownStatusRetryWindow = 10 * time.Minute

// metaStatuses recebe as confirmações (entregue, lida, falhou) da Meta. A
// assinatura X-Hub-Signature-256 é a autenticação; wamid desconhecido e antigo
// é ignorado com 200 (para a Meta não reenviar); desconhecido e recente, ou erro
// de banco, devolve 5xx (ela reenvia; reaplicar um status é inofensivo).
func (s *server) metaStatuses(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	if !whatsapp.VerifySignature(s.webhooks.AppSecret, r.Header.Get("X-Hub-Signature-256"), body) {
		writeProblem(w, http.StatusUnauthorized, "invalid_signature", "X-Hub-Signature-256 não confere")
		return
	}
	updates, err := whatsapp.ParseStatuses(body)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	applied, early := 0, 0
	for _, u := range updates {
		found, err := s.webhooks.Meta.ApplyProviderStatus(r.Context(), u)
		if err != nil {
			s.internalError(w, "aplicar status da Meta", err)
			return
		}
		switch {
		case found:
			applied++
		case s.now().Sub(u.At) < unknownStatusRetryWindow:
			early++
		}
	}
	if early > 0 {
		s.log.Warn("status da Meta para wamid ainda não gravado; pedindo reenvio", "unknown_recent", early)
		w.Header().Set("Retry-After", "5")
		writeProblem(w, http.StatusServiceUnavailable, "message_not_recorded_yet", "mensagem ainda não registrada; reenvie em instantes")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"received": len(updates), "matched": applied})
}

func (s *server) internalError(w http.ResponseWriter, what string, err error) {
	s.log.Error(what, "err", err)
	writeProblem(w, http.StatusInternalServerError, "internal_error", "")
}
