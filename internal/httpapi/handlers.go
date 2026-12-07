package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
)

const maxBody = 256 << 10

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// decode lê JSON estrito (campo desconhecido é erro) com limite de tamanho.
func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeProblem(w, http.StatusRequestEntityTooLarge, "payload_too_large", "corpo acima de 256 KB")
			return false
		}
		writeProblem(w, http.StatusBadRequest, "invalid_request", "JSON inválido: "+err.Error())
		return false
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		writeProblem(w, http.StatusBadRequest, "invalid_request", "o corpo deve ter um único objeto JSON")
		return false
	}
	return true
}

type templateRequest struct {
	Subject string `json:"subject"`
	Text    string `json:"text"`
	HTML    string `json:"html"`
}

type templateResponse struct {
	Name      string    `json:"name"`
	Version   int       `json:"version"`
	Subject   string    `json:"subject"`
	Text      string    `json:"text"`
	HTML      string    `json:"html,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

func toTemplateResponse(t templates.Template) templateResponse {
	return templateResponse{Name: t.Name, Version: t.Version, Subject: t.Subject, Text: t.Text, HTML: t.HTML, CreatedAt: t.CreatedAt}
}

// putTemplate cria uma versão nova quando o conteúdo muda (201) e é idempotente
// quando o conteúdo é igual ao da última versão (200).
func (s *server) putTemplate(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	var req templateRequest
	if !decode(w, r, &req) {
		return
	}
	t := templates.Template{Name: r.PathValue("name"), Subject: req.Subject, Text: req.Text, HTML: req.HTML}
	if err := templates.Validate(t); err != nil {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_template", err.Error())
		return
	}
	saved, created, err := s.store.SaveTemplate(r.Context(), c.ID, t)
	if err != nil {
		s.internal(w, "salvar template", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, toTemplateResponse(saved))
}

func (s *server) getTemplate(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	t, err := s.store.LatestTemplate(r.Context(), c.ID, r.PathValue("name"))
	if errors.Is(err, templates.ErrNotFound) {
		writeProblem(w, http.StatusNotFound, "not_found", "template não encontrado")
		return
	}
	if err != nil {
		s.internal(w, "ler template", err)
		return
	}
	writeJSON(w, http.StatusOK, toTemplateResponse(t))
}

type messageRequest struct {
	Channel  string         `json:"channel"`
	To       string         `json:"to"`
	Template string         `json:"template"`
	Data     map[string]any `json:"data"`
	// Nomes em snake_case: contrato já usado pelos adaptadores dos sistemas clientes.
	DedupeKey string     `json:"dedupe_key"`
	SendAt    *time.Time `json:"send_at"`
}

type messageResponse struct {
	ID              string     `json:"id"`
	Channel         string     `json:"channel"`
	To              string     `json:"to"`
	Template        string     `json:"template"`
	TemplateVersion int        `json:"templateVersion"`
	Status          string     `json:"status"`
	Error           string     `json:"error,omitempty"`
	DedupeKey       string     `json:"dedupeKey,omitempty"`
	SendAt          *time.Time `json:"sendAt,omitempty"`
	Attempts        int        `json:"attempts"`
	CreatedAt       time.Time  `json:"createdAt"`
	SentAt          *time.Time `json:"sentAt,omitempty"`
}

func toMessageResponse(m messages.Message) messageResponse {
	return messageResponse{
		ID: m.ID, Channel: m.Channel, To: m.Recipient, Template: m.Template, TemplateVersion: m.TemplateVersion,
		Status: m.Status, Error: m.Error, DedupeKey: m.DedupeKey, SendAt: m.SendAt, Attempts: m.Attempts,
		CreatedAt: m.CreatedAt, SentAt: m.SentAt,
	}
}

// postMessage valida e renderiza na hora (erros de template voltam 422 já) e
// entrega à fila: 202 queued. Pedido repetido com a mesma dedupe_key (ou
// Idempotency-Key) devolve 200 com a mensagem original, sem novo envio.
func (s *server) postMessage(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	var req messageRequest
	if !decode(w, r, &req) {
		return
	}
	if req.DedupeKey == "" {
		req.DedupeKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	if len(req.DedupeKey) > messages.MaxDedupeKey || strings.ContainsAny(req.DedupeKey, "\x00\r\n") {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_dedupe_key", "dedupe_key (ou Idempotency-Key) deve ter até 128 caracteres")
		return
	}
	if req.Channel != messages.ChannelEmail {
		writeProblem(w, http.StatusUnprocessableEntity, "unsupported_channel", `canais aceitos: "email"`)
		return
	}
	to, err := mail.ParseAddress(strings.TrimSpace(req.To))
	if err != nil || strings.ContainsAny(to.Address, "\r\n") {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_recipient", "e-mail do destinatário inválido")
		return
	}
	if req.SendAt != nil {
		now := s.now()
		if !req.SendAt.After(now) || req.SendAt.After(now.Add(messages.MaxSchedule)) {
			writeProblem(w, http.StatusUnprocessableEntity, "invalid_send_at", "send_at deve estar no futuro e em até 30 dias (RFC 3339, ex.: 2026-12-24T09:00:00-03:00)")
			return
		}
		utc := req.SendAt.UTC()
		req.SendAt = &utc
	}
	t, err := s.store.LatestTemplate(r.Context(), c.ID, req.Template)
	if errors.Is(err, templates.ErrNotFound) {
		writeProblem(w, http.StatusUnprocessableEntity, "unknown_template", "template não encontrado: "+req.Template)
		return
	}
	if err != nil {
		s.internal(w, "ler template", err)
		return
	}
	if _, err := templates.Render(t, req.Data); err != nil {
		code := "render_error"
		if errors.Is(err, templates.ErrMissingVariable) {
			code = "missing_variable"
		}
		writeProblem(w, http.StatusUnprocessableEntity, code, err.Error())
		return
	}

	m, created, err := s.queue.Enqueue(r.Context(), messages.Message{
		ClientID: c.ID, Channel: messages.ChannelEmail, Recipient: to.Address,
		Template: t.Name, TemplateVersion: t.Version, Data: req.Data,
		DedupeKey: req.DedupeKey, SendAt: req.SendAt,
	})
	if err != nil {
		s.internal(w, "enfileirar mensagem", err)
		return
	}
	if !created {
		w.Header().Set("Idempotent-Replayed", "true")
		writeJSON(w, http.StatusOK, toMessageResponse(m))
		return
	}
	w.Header().Set("Location", "/v1/messages/"+m.ID)
	writeJSON(w, http.StatusAccepted, toMessageResponse(m))
}

func (s *server) getMessage(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		writeProblem(w, http.StatusNotFound, "not_found", "mensagem não encontrada")
		return
	}
	m, err := s.store.MessageByID(r.Context(), c.ID, id)
	if errors.Is(err, messages.ErrNotFound) {
		writeProblem(w, http.StatusNotFound, "not_found", "mensagem não encontrada")
		return
	}
	if err != nil {
		s.internal(w, "ler mensagem", err)
		return
	}
	writeJSON(w, http.StatusOK, toMessageResponse(m))
}

func (s *server) internal(w http.ResponseWriter, what string, err error) {
	s.log.Error(what, "err", err)
	writeProblem(w, http.StatusInternalServerError, "internal_error", "")
}
