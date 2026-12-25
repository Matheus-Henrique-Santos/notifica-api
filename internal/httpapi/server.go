// Package httpapi expõe a API HTTP do notifica-api.
//
// Usa o roteador da biblioteca padrão (padrões "MÉTODO /caminho" do Go 1.22+),
// o que dispensa dependência de roteador externo.
package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/apikey"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/optout"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/tracing"
)

// ClientStore encontra o cliente ativo dono do hash de uma chave.
type ClientStore interface {
	ClientByKeyHash(ctx context.Context, hash []byte) (clients.Client, error)
}

// Store é a persistência usada pela API. Toda consulta é filtrada pelo cliente
// autenticado: recurso de outro cliente se comporta como inexistente (404).
type Store interface {
	ClientStore
	SaveTemplate(ctx context.Context, clientID string, t templates.Template) (saved templates.Template, created bool, err error)
	LatestTemplate(ctx context.Context, clientID, name string) (templates.Template, error)
	MessageByID(ctx context.Context, clientID, id string) (messages.Message, error)
	MessageByDedupeKey(ctx context.Context, clientID, key string) (messages.Message, error)
	UpsertRecipient(ctx context.Context, clientID string, r recipients.Recipient) (saved recipients.Recipient, created bool, err error)
	Recipient(ctx context.Context, clientID, externalID string) (recipients.Recipient, error)
	UpdatePreferences(ctx context.Context, clientID, externalID string, p recipients.PreferencesPatch) (recipients.Recipient, error)
	DisableChannel(ctx context.Context, clientID, externalID, channel string) (recipients.Recipient, error)
	ClientName(ctx context.Context, clientID string) (string, error)
}

// Enqueuer grava a mensagem e agenda o envio na mesma transação; com dedupe_key
// repetida devolve a mensagem original e created=false.
type Enqueuer interface {
	Enqueue(ctx context.Context, m messages.Message) (saved messages.Message, created bool, err error)
}

// Pinger confere se o banco responde (usado no /health).
type Pinger interface {
	Ping(ctx context.Context) error
}

// Deps são as dependências do handler.
type Deps struct {
	Store Store
	Queue Enqueuer
	DB    Pinger
	Log   *slog.Logger
	Now   func() time.Time // relógio (testes); padrão time.Now
	// OptOut assina os links de descadastro; BaseURL é a URL pública do serviço.
	OptOut  optout.Signer
	BaseURL string
	// WhatsApp liga a configuração do canal por cliente (Store nil = rotas fora).
	WhatsApp WhatsAppDeps
	// Webhooks liga as inscrições de status e o callback da Meta (Store nil = rotas fora).
	Webhooks WebhookDeps
	// BlockedKeys são chaves recusadas mesmo que existam no banco (em production:
	// a chave de desenvolvimento, que é pública e pode ter vindo num dump de dev).
	BlockedKeys []string
}

type server struct {
	clients  ClientStore
	store    Store
	queue    Enqueuer
	db       Pinger
	log      *slog.Logger
	now      func() time.Time
	optout   optout.Signer
	baseURL  string
	whatsapp WhatsAppDeps
	webhooks WebhookDeps
	blocked  map[string]bool
}

type ctxKey struct{}

// New monta o handler com as rotas públicas e as autenticadas em /v1/.
func New(d Deps) http.Handler {
	h, _ := newHandler(d)
	return h
}

// routeSet registra as rotas e guarda os padrões ("MÉTODO /caminho"), para o
// teste conferir que a especificação OpenAPI descreve exatamente o que existe.
type routeSet struct{ patterns []string }

func (rs *routeSet) handle(m *http.ServeMux, pattern string, h http.Handler) {
	m.Handle(pattern, h)
	rs.patterns = append(rs.patterns, pattern)
}

func (rs *routeSet) handleFunc(m *http.ServeMux, pattern string, h http.HandlerFunc) {
	rs.handle(m, pattern, h)
}

func newHandler(d Deps) (http.Handler, []string) {
	rs := &routeSet{}
	s := &server{clients: d.Store, store: d.Store, queue: d.Queue, db: d.DB, log: d.Log, now: d.Now,
		optout: d.OptOut, baseURL: strings.TrimRight(d.BaseURL, "/"), whatsapp: d.WhatsApp, webhooks: d.Webhooks}
	if s.now == nil {
		s.now = time.Now
	}
	s.blocked = make(map[string]bool, len(d.BlockedKeys))
	for _, k := range d.BlockedKeys {
		s.blocked[k] = true
	}

	v1 := http.NewServeMux()
	rs.handleFunc(v1, "GET /v1/me", s.me)
	rs.handle(v1, "PUT /v1/templates/{name}", RequireScope(clients.ScopeMessagesWrite, http.HandlerFunc(s.putTemplate)))
	rs.handle(v1, "GET /v1/templates/{name}", RequireScope(clients.ScopeMessagesRead, http.HandlerFunc(s.getTemplate)))
	rs.handle(v1, "POST /v1/messages", RequireScope(clients.ScopeMessagesWrite, http.HandlerFunc(s.postMessage)))
	rs.handle(v1, "GET /v1/messages/{id}", RequireScope(clients.ScopeMessagesRead, http.HandlerFunc(s.getMessage)))
	rs.handle(v1, "PUT /v1/recipients/{external_id}", RequireScope(clients.ScopeMessagesWrite, http.HandlerFunc(s.putRecipient)))
	rs.handle(v1, "GET /v1/recipients/{external_id}", RequireScope(clients.ScopeMessagesRead, http.HandlerFunc(s.getRecipient)))
	rs.handle(v1, "POST /v1/recipients/{external_id}/preferences", RequireScope(clients.ScopeMessagesWrite, http.HandlerFunc(s.postPreferences)))
	if d.WhatsApp.Store != nil {
		// Credenciais do canal: só admin (o token dá acesso ao número na Meta).
		rs.handle(v1, "PUT /v1/channels/whatsapp", RequireScope(clients.ScopeAdmin, http.HandlerFunc(s.putWhatsAppAccount)))
		rs.handle(v1, "GET /v1/channels/whatsapp", RequireScope(clients.ScopeMessagesRead, http.HandlerFunc(s.getWhatsAppAccount)))
		if d.WhatsApp.DevOutbox {
			rs.handle(v1, "GET /v1/dev/outbox", RequireScope(clients.ScopeMessagesRead, http.HandlerFunc(s.devOutbox)))
		}
	}
	if d.Webhooks.Store != nil {
		rs.handle(v1, "POST /v1/webhooks", RequireScope(clients.ScopeMessagesWrite, http.HandlerFunc(s.postWebhook)))
		rs.handle(v1, "GET /v1/webhooks", RequireScope(clients.ScopeMessagesRead, http.HandlerFunc(s.listWebhooks)))
		rs.handle(v1, "DELETE /v1/webhooks/{id}", RequireScope(clients.ScopeMessagesWrite, http.HandlerFunc(s.deleteWebhook)))
		rs.handle(v1, "GET /v1/webhooks/{id}/deliveries", RequireScope(clients.ScopeMessagesRead, http.HandlerFunc(s.listDeliveries)))
	}

	mux := http.NewServeMux()
	rs.handleFunc(mux, "GET /health", s.health)
	// Documentação: especificação OpenAPI 3.1 e Swagger UI (públicas, sem dados).
	rs.handleFunc(mux, "GET /openapi.json", serveOpenAPI)
	rs.handleFunc(mux, "GET /docs", serveDocs)
	// Descadastro: público (o token assinado é a autorização).
	rs.handleFunc(mux, "GET /v1/unsubscribe/{token}", s.unsubscribe)
	rs.handleFunc(mux, "POST /v1/unsubscribe/{token}", s.unsubscribe)
	if d.Webhooks.Meta != nil && d.Webhooks.AppSecret != "" {
		// Callback da Meta: público, autenticado pela assinatura do App Secret.
		rs.handleFunc(mux, "GET /v1/whatsapp/webhook", s.metaVerify)
		rs.handleFunc(mux, "POST /v1/whatsapp/webhook", s.metaStatuses)
	}
	mux.Handle("/v1/", s.authenticate(v1))

	return traced(s.recoverer(s.accessLog(validPath(mux)))), rs.patterns
}

// ClientFrom devolve o cliente autenticado da requisição.
func ClientFrom(ctx context.Context) (clients.Client, bool) {
	c, ok := ctx.Value(ctxKey{}).(clients.Client)
	return c, ok
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		s.log.WarnContext(r.Context(), "health: banco indisponível", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "down", "database": "down"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "database": "up"})
}

type meResponse struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

func (s *server) me(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	writeJSON(w, http.StatusOK, meResponse{ID: c.ID, Name: c.Name, Scopes: c.Scopes})
}

func (s *server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, err := apikey.FromAuthorization(r.Header.Get("Authorization"))
		if err != nil {
			unauthorized(w, "envie Authorization: Bearer nt_...")
			return
		}
		if s.blocked[key] {
			unauthorized(w, "chave de API inválida ou revogada")
			return
		}
		c, err := s.clients.ClientByKeyHash(r.Context(), apikey.Hash(key))
		switch {
		case errors.Is(err, clients.ErrNotFound):
			unauthorized(w, "chave de API inválida ou revogada")
			return
		case err != nil:
			s.log.ErrorContext(r.Context(), "auth: falha ao consultar cliente", "err", err, "key", apikey.Display(key))
			writeProblem(w, http.StatusServiceUnavailable, "unavailable", "tente novamente em instantes")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, c)))
	})
}

// RequireScope recusa com 403 quem não tem o escopo (admin passa sempre).
func RequireScope(scope string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, ok := ClientFrom(r.Context())
		if !ok {
			unauthorized(w, "autenticação obrigatória")
			return
		}
		if !c.Has(scope) {
			writeProblem(w, http.StatusForbidden, "insufficient_scope", "a chave não tem o escopo "+scope)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func unauthorized(w http.ResponseWriter, detail string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="notifica-api"`)
	writeProblem(w, http.StatusUnauthorized, "unauthorized", detail)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inicio := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/health" {
			return
		}
		s.log.InfoContext(r.Context(), "http", "method", r.Method, "path", r.URL.Path, "status", rec.status, "ms", time.Since(inicio).Milliseconds())
	})
}

// validPath responde 404 a caminho com U+0000 ou bytes que não são UTF-8 (ex.:
// /v1/recipients/%FF): nada com esse nome existe, e o PostgreSQL recusaria a
// consulta, o que viraria um 500.
func validPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !validText(r.URL.Path) {
			writeProblem(w, http.StatusNotFound, "not_found", "caminho com caracteres inválidos")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// validText diz se o PostgreSQL consegue guardar o texto.
func validText(s string) bool {
	return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0
}

func (s *server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.ErrorContext(r.Context(), "panic", "value", v, "path", r.URL.Path)
				writeProblem(w, http.StatusInternalServerError, "internal_error", "")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// traced abre o trecho desta requisição: continua o rastreio do traceparent
// recebido (W3C, com o tracestate que vier junto) ou começa um novo, e guarda no contexto para os logs e para a
// mensagem criada levar o rastreio até o worker. Cabeçalho inválido é ignorado.
func traced(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parent, _ := tracing.FromHeaders(r.Header)
		next.ServeHTTP(w, r.WithContext(tracing.With(r.Context(), parent.Child())))
	})
}
