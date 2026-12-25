package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/optout"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/tracing"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

const maxBody = 256 << 10

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// decode lê JSON estrito (campo desconhecido é erro) com limite de tamanho.
func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, ok := readBody(w, r)
	return ok && decodeBytes(w, body, dst)
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeProblem(w, http.StatusRequestEntityTooLarge, "payload_too_large", "corpo acima de 256 KB")
			return nil, false
		}
		writeProblem(w, http.StatusBadRequest, "invalid_request", "falha ao ler o corpo")
		return nil, false
	}
	return body, true
}

func decodeBytes(w http.ResponseWriter, body []byte, dst any) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid_request", "JSON inválido: "+err.Error())
		return false
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		writeProblem(w, http.StatusBadRequest, "invalid_request", "o corpo deve ter um único objeto JSON")
		return false
	}
	if hasNUL(body) {
		writeProblem(w, http.StatusBadRequest, "invalid_request", `o corpo tem um texto com o caractere nulo (\u0000)`)
		return false
	}
	return true
}

// hasNUL procura U+0000 nos textos do JSON (chaves e valores), que o PostgreSQL
// não guarda. Confere o valor decodificado: "\\u0000" é um texto comum.
func hasNUL(body []byte) bool {
	if !bytes.Contains(body, []byte(`\u0000`)) {
		return false // atalho: em JSON válido o caractere só aparece escapado
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if s, ok := tok.(string); ok && strings.IndexByte(s, 0) >= 0 {
			return true
		}
	}
}

type templateRequest struct {
	Subject  string              `json:"subject"`
	Text     string              `json:"text"`
	HTML     string              `json:"html"`
	WhatsApp *templates.WhatsApp `json:"whatsapp"`
}

type templateResponse struct {
	Name      string              `json:"name"`
	Version   int                 `json:"version"`
	Subject   string              `json:"subject"`
	Text      string              `json:"text"`
	HTML      string              `json:"html,omitempty"`
	WhatsApp  *templates.WhatsApp `json:"whatsapp,omitempty"`
	CreatedAt time.Time           `json:"createdAt"`
}

func toTemplateResponse(t templates.Template) templateResponse {
	return templateResponse{Name: t.Name, Version: t.Version, Subject: t.Subject, Text: t.Text, HTML: t.HTML, WhatsApp: t.WhatsApp, CreatedAt: t.CreatedAt}
}

// putTemplate cria uma versão nova quando o conteúdo muda (201) e é idempotente
// quando o conteúdo é igual ao da última versão (200).
func (s *server) putTemplate(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	var req templateRequest
	if !decode(w, r, &req) {
		return
	}
	t := templates.Template{Name: r.PathValue("name"), Subject: req.Subject, Text: req.Text, HTML: req.HTML, WhatsApp: req.WhatsApp}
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
	Channel string `json:"channel"`
	To      string `json:"to"`
	// Recipient é o external_id de um destinatário cadastrado (no lugar de to):
	// respeita canais desligados, horário de silêncio e ganha {{.UnsubscribeURL}}.
	Recipient string         `json:"recipient"`
	Template  string         `json:"template"`
	Data      map[string]any `json:"data"`
	// Nomes em snake_case: contrato já usado pelos adaptadores dos sistemas clientes.
	DedupeKey string     `json:"dedupe_key"`
	SendAt    *time.Time `json:"send_at"`
}

type messageResponse struct {
	ID              string     `json:"id"`
	Channel         string     `json:"channel"`
	To              string     `json:"to"`
	Recipient       string     `json:"recipient,omitempty"`
	Template        string     `json:"template"`
	TemplateVersion int        `json:"templateVersion"`
	Status          string     `json:"status"`
	Error           string     `json:"error,omitempty"`
	DedupeKey       string     `json:"dedupeKey,omitempty"`
	SendAt          *time.Time `json:"sendAt,omitempty"`
	Attempts        int        `json:"attempts"`
	CreatedAt       time.Time  `json:"createdAt"`
	SentAt          *time.Time `json:"sentAt,omitempty"`
	DeliveredAt     *time.Time `json:"deliveredAt,omitempty"`
	ReadAt          *time.Time `json:"readAt,omitempty"`
	// ProviderMessageID é o id no provedor (wamid do WhatsApp), para conciliar com a Meta.
	ProviderMessageID string `json:"providerMessageId,omitempty"`
}

func toMessageResponse(m messages.Message) messageResponse {
	return messageResponse{
		ID: m.ID, Channel: m.Channel, To: m.Recipient, Recipient: m.RecipientID, Template: m.Template, TemplateVersion: m.TemplateVersion,
		Status: m.Status, Error: m.Error, DedupeKey: m.DedupeKey, SendAt: m.SendAt, Attempts: m.Attempts,
		CreatedAt: m.CreatedAt, SentAt: m.SentAt, DeliveredAt: m.DeliveredAt, ReadAt: m.ReadAt,
		ProviderMessageID: m.ProviderID,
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
	if len(req.DedupeKey) > messages.MaxDedupeKey || !validText(req.DedupeKey) || strings.ContainsAny(req.DedupeKey, "\r\n") {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_dedupe_key", "dedupe_key (ou Idempotency-Key) deve ter até 128 caracteres")
		return
	}
	if req.Channel != messages.ChannelEmail && req.Channel != messages.ChannelWhatsApp {
		writeProblem(w, http.StatusUnprocessableEntity, "unsupported_channel", `canais aceitos: "email", "whatsapp"`)
		return
	}
	if (req.To == "") == (req.Recipient == "") {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_recipient", "informe to (e-mail ou telefone E.164) ou recipient (external_id cadastrado), um dos dois")
		return
	}
	if req.DedupeKey != "" {
		// Antes das validações que mudam com o tempo: a repetição de um pedido já
		// aceito devolve o original mesmo que o send_at tenha passado, o template
		// tenha ganhado uma variável ou o destinatário tenha ficado sem e-mail.
		original, err := s.store.MessageByDedupeKey(r.Context(), c.ID, req.DedupeKey)
		if err == nil {
			replay(w, original, req)
			return
		}
		if !errors.Is(err, messages.ErrNotFound) {
			s.internal(w, "ler mensagem pela dedupe_key", err)
			return
		}
	}
	whats := req.Channel == messages.ChannelWhatsApp
	var dest *recipients.Recipient
	address := ""
	switch {
	case req.Recipient != "":
		rec, err := s.store.Recipient(r.Context(), c.ID, req.Recipient)
		if errors.Is(err, recipients.ErrNotFound) {
			writeProblem(w, http.StatusUnprocessableEntity, "unknown_recipient", "destinatário não cadastrado: "+req.Recipient)
			return
		}
		if err != nil {
			s.internal(w, "ler destinatário", err)
			return
		}
		switch {
		case whats && rec.Phone == "":
			writeProblem(w, http.StatusUnprocessableEntity, "recipient_without_phone", "o destinatário não tem telefone cadastrado")
			return
		case !whats && rec.Email == "":
			writeProblem(w, http.StatusUnprocessableEntity, "recipient_without_email", "o destinatário não tem e-mail cadastrado")
			return
		}
		dest, address = &rec, rec.Email
		if whats {
			address = rec.Phone
		}
	case whats:
		phone, err := directAddress(req)
		if err != nil {
			writeProblem(w, http.StatusUnprocessableEntity, "invalid_recipient", "telefone do destinatário inválido (E.164, ex.: +5511987654321)")
			return
		}
		address = phone
	default:
		to, err := directAddress(req)
		if err != nil {
			writeProblem(w, http.StatusUnprocessableEntity, "invalid_recipient", "e-mail do destinatário inválido")
			return
		}
		address = to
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
	if dest != nil {
		// Cópia: o link de descadastro vale só para este destinatário e canal.
		data := make(map[string]any, len(req.Data)+1)
		for k, v := range req.Data {
			data[k] = v
		}
		data["UnsubscribeURL"] = s.baseURL + "/v1/unsubscribe/" +
			s.optout.Token(optout.Target{ClientID: c.ID, ExternalID: dest.ExternalID, Channel: req.Channel})
		req.Data = data
	}
	if whats && t.WhatsApp == nil {
		writeProblem(w, http.StatusUnprocessableEntity, "template_without_whatsapp", "o template "+t.Name+" não tem a parte whatsapp")
		return
	}
	if !whats && !t.HasEmail() {
		writeProblem(w, http.StatusUnprocessableEntity, "template_without_email", "o template "+t.Name+" não tem conteúdo de e-mail")
		return
	}
	var renderErr error
	if whats {
		_, renderErr = templates.RenderWhatsApp(t, req.Data)
	} else {
		_, renderErr = templates.Render(t, req.Data)
	}
	if err := renderErr; err != nil {
		code := "render_error"
		if errors.Is(err, templates.ErrMissingVariable) {
			code = "missing_variable"
		}
		writeProblem(w, http.StatusUnprocessableEntity, code, err.Error())
		return
	}

	msg := messages.Message{
		ClientID: c.ID, Channel: req.Channel, Recipient: address,
		Template: t.Name, TemplateVersion: t.Version, Data: req.Data,
		DedupeKey: req.DedupeKey, SendAt: req.SendAt, Status: messages.StatusQueued,
	}
	if dest != nil {
		msg.RecipientID = dest.ExternalID
		if !dest.Channels.Enabled(req.Channel) {
			msg.Status, msg.SendAt = messages.StatusSuppressed, nil
		} else if dest.Quiet != nil {
			// Horário de silêncio no fuso do destinatário: adia para o fim da janela.
			base := s.now()
			if msg.SendAt != nil {
				base = *msg.SendAt
			}
			if next := recipients.NextAllowed(base, dest.Location(), dest.Quiet); !next.Equal(base) {
				utc := next.UTC()
				msg.SendAt = &utc
			}
		}
	}
	sc := tracing.From(r.Context())
	msg.Traceparent, msg.Tracestate = sc.String(), sc.State
	m, created, err := s.queue.Enqueue(r.Context(), msg)
	if err != nil {
		s.internal(w, "enfileirar mensagem", err)
		return
	}
	if !created { // outro pedido com a mesma chave ganhou a corrida
		replay(w, m, req)
		return
	}
	w.Header().Set("Location", "/v1/messages/"+m.ID)
	if m.Status == messages.StatusSuppressed {
		writeJSON(w, http.StatusOK, toMessageResponse(m)) // nada a enviar: canal desligado
		return
	}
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

// directAddress normaliza o `to`: telefone E.164 no WhatsApp, só o endereço no e-mail.
func directAddress(req messageRequest) (string, error) {
	if req.Channel == messages.ChannelWhatsApp {
		return whatsapp.NormalizePhone(req.To)
	}
	to, err := mail.ParseAddress(strings.TrimSpace(req.To))
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(to.Address, "\r\n") {
		return "", errors.New("e-mail com quebra de linha")
	}
	return to.Address, nil
}

// replay responde a um pedido cuja dedupe_key já foi usada: 200 com a mensagem
// original se for o mesmo pedido, 422 se for outro.
func replay(w http.ResponseWriter, original messages.Message, req messageRequest) {
	if !samePedido(original, req) {
		writeProblem(w, http.StatusUnprocessableEntity, "idempotency_key_reused",
			"esta dedupe_key (ou Idempotency-Key) já foi usada num pedido com outro canal, destinatário, template ou dados")
		return
	}
	w.Header().Set("Idempotent-Replayed", "true")
	writeJSON(w, http.StatusOK, toMessageResponse(original))
}

// samePedido diz se a repetição de uma dedupe_key é o MESMO pedido (retentativa
// do cliente) e não um pedido novo reaproveitando a chave por engano — nesse caso
// devolver a mensagem antiga esconderia que a nova nunca foi enviada. Não entram
// a versão do template, que pode ter mudado entre as tentativas, nem o send_at:
// quem repete calculando "daqui a 5 minutos" manda outro horário a cada vez.
func samePedido(original messages.Message, req messageRequest) bool {
	if original.Channel != req.Channel || original.Template != req.Template || original.RecipientID != req.Recipient {
		return false
	}
	if req.Recipient == "" {
		if to, err := directAddress(req); err != nil || to != original.Recipient {
			return false
		}
	}
	a, errA := json.Marshal(clientData(original.Data, req.Recipient != ""))
	b, errB := json.Marshal(clientData(req.Data, req.Recipient != ""))
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

// clientData devolve os dados como o cliente mandou. Com destinatário
// cadastrado, o UnsubscribeURL é posto pelo serviço e não faz parte do pedido.
func clientData(data map[string]any, registered bool) map[string]any {
	out := make(map[string]any, len(data))
	for k, v := range data {
		if registered && k == "UnsubscribeURL" {
			continue
		}
		out[k] = v
	}
	return out
}
