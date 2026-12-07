package httpapi

import (
	"errors"
	"html/template"
	"net/http"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
)

type recipientRequest struct {
	Email    string `json:"email"`
	Phone    string `json:"phone"`
	Timezone string `json:"timezone"`
}

type quietHoursJSON struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type recipientResponse struct {
	ExternalID string              `json:"external_id"`
	Email      string              `json:"email,omitempty"`
	Phone      string              `json:"phone,omitempty"`
	Timezone   string              `json:"timezone"`
	Channels   recipients.Channels `json:"channels"`
	QuietHours *quietHoursJSON     `json:"quiet_hours"`
	CreatedAt  time.Time           `json:"createdAt"`
	UpdatedAt  time.Time           `json:"updatedAt"`
}

func toRecipientResponse(r recipients.Recipient) recipientResponse {
	out := recipientResponse{ExternalID: r.ExternalID, Email: r.Email, Phone: r.Phone, Timezone: r.Timezone,
		Channels: r.Channels, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
	if r.Quiet != nil {
		out.QuietHours = &quietHoursJSON{Start: r.Quiet.Start.String(), End: r.Quiet.End.String()}
	}
	return out
}

// putRecipient cria (201) ou atualiza (200) contatos e fuso do destinatário.
func (s *server) putRecipient(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	var req recipientRequest
	if !decode(w, r, &req) {
		return
	}
	rec, err := recipients.Normalize(recipients.Recipient{
		ExternalID: r.PathValue("external_id"), Email: req.Email, Phone: req.Phone, Timezone: req.Timezone,
	})
	if err != nil {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_recipient", err.Error())
		return
	}
	saved, created, err := s.store.UpsertRecipient(r.Context(), c.ID, rec)
	if err != nil {
		s.internal(w, "salvar destinatário", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, toRecipientResponse(saved))
}

func (s *server) getRecipient(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	rec, err := s.store.Recipient(r.Context(), c.ID, r.PathValue("external_id"))
	if errors.Is(err, recipients.ErrNotFound) {
		writeProblem(w, http.StatusNotFound, "not_found", "destinatário não encontrado")
		return
	}
	if err != nil {
		s.internal(w, "ler destinatário", err)
		return
	}
	writeJSON(w, http.StatusOK, toRecipientResponse(rec))
}

type preferencesRequest struct {
	Channels *struct {
		Email    *bool `json:"email"`
		WhatsApp *bool `json:"whatsapp"`
		Push     *bool `json:"push"`
	} `json:"channels"`
	// quiet_hours: objeto liga/troca a janela; null desliga; ausente mantém.
	QuietHours *quietHoursJSON `json:"quiet_hours"`
	quietSet   bool
}

// postPreferences altera só o que veio no corpo (canais um a um e a janela).
func (s *server) postPreferences(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	var raw map[string]any
	var req preferencesRequest
	body, ok := readBody(w, r)
	if !ok || !decodeBytes(w, body, &req) || !decodeBytes(w, body, &raw) {
		return
	}
	_, req.quietSet = raw["quiet_hours"]
	cur, err := s.store.Recipient(r.Context(), c.ID, r.PathValue("external_id"))
	if errors.Is(err, recipients.ErrNotFound) {
		writeProblem(w, http.StatusNotFound, "not_found", "destinatário não encontrado (crie com PUT /v1/recipients/{external_id})")
		return
	}
	if err != nil {
		s.internal(w, "ler destinatário", err)
		return
	}
	ch := cur.Channels
	if req.Channels != nil {
		for dst, src := range map[*bool]*bool{&ch.Email: req.Channels.Email, &ch.WhatsApp: req.Channels.WhatsApp, &ch.Push: req.Channels.Push} {
			if src != nil {
				*dst = *src
			}
		}
	}
	quiet := cur.Quiet
	if req.quietSet {
		quiet = nil
		if req.QuietHours != nil {
			start, err1 := recipients.ParseClock(req.QuietHours.Start)
			end, err2 := recipients.ParseClock(req.QuietHours.End)
			if err := errors.Join(err1, err2); err != nil {
				writeProblem(w, http.StatusUnprocessableEntity, "invalid_quiet_hours", "quiet_hours.start e .end em HH:MM, ex.: {\"start\":\"22:00\",\"end\":\"07:00\"}")
				return
			}
			quiet = &recipients.QuietHours{Start: start, End: end}
		}
	}
	saved, err := s.store.SetPreferences(r.Context(), c.ID, cur.ExternalID, ch, quiet)
	if err != nil {
		s.internal(w, "salvar preferências", err)
		return
	}
	writeJSON(w, http.StatusOK, toRecipientResponse(saved))
}

var unsubscribePage = template.Must(template.New("u").Parse(`<!doctype html>
<html lang="pt-BR"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Titulo}}</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#1f2937;line-height:1.5}h1{font-size:1.4rem}</style>
</head><body><main><h1>{{.Titulo}}</h1><p>{{.Texto}}</p>
{{if .Confirmar}}<form method="post"><button type="submit">Confirmar descadastro</button></form>{{end}}</main></body></html>`))

type unsubscribeView struct {
	Titulo, Texto string
	Confirmar     bool
}

func writeUnsubscribePage(w http.ResponseWriter, status int, v unsubscribeView) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_ = unsubscribePage.Execute(w, v)
}

var channelNames = map[string]string{
	recipients.ChannelEmail: "e-mails", recipients.ChannelWhatsApp: "mensagens de WhatsApp", recipients.ChannelPush: "notificações",
}

// unsubscribe: o GET (link do e-mail) só mostra a confirmação, porque
// antivírus e leitores de e-mail abrem links sozinhos; o POST (botão da página
// ou List-Unsubscribe-Post, RFC 8058) desliga o canal. Repetir é inofensivo.
func (s *server) unsubscribe(w http.ResponseWriter, r *http.Request) {
	alvo, err := s.optout.Verify(r.PathValue("token"))
	if err != nil || channelNames[alvo.Channel] == "" {
		writeUnsubscribePage(w, http.StatusBadRequest, unsubscribeView{Titulo: "Link inválido",
			Texto: "Este link de descadastro está incompleto ou foi alterado. Use o link do e-mail mais recente."})
		return
	}
	quem := "deste remetente"
	if nome, err := s.store.ClientName(r.Context(), alvo.ClientID); err == nil {
		quem = "de " + nome
	}
	if r.Method == http.MethodGet {
		writeUnsubscribePage(w, http.StatusOK, unsubscribeView{Titulo: "Cancelar o recebimento",
			Texto: "Você deixará de receber " + channelNames[alvo.Channel] + " " + quem + " por este serviço.", Confirmar: true})
		return
	}
	_, err = s.store.DisableChannel(r.Context(), alvo.ClientID, alvo.ExternalID, alvo.Channel)
	switch {
	case errors.Is(err, recipients.ErrNotFound):
		writeUnsubscribePage(w, http.StatusNotFound, unsubscribeView{Titulo: "Cadastro não encontrado",
			Texto: "Não encontramos este cadastro; talvez ele já tenha sido removido."})
	case err != nil:
		s.log.Error("descadastro", "err", err)
		writeUnsubscribePage(w, http.StatusInternalServerError, unsubscribeView{Titulo: "Não foi possível concluir",
			Texto: "Tente novamente em alguns minutos."})
	default:
		writeUnsubscribePage(w, http.StatusOK, unsubscribeView{Titulo: "Descadastro concluído",
			Texto: "Pronto: você não vai mais receber " + channelNames[alvo.Channel] + " " + quem + " por este serviço."})
	}
}
