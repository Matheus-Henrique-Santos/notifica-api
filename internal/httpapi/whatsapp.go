package httpapi

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

// WhatsAppStore guarda a conta do WhatsApp de cada cliente (token já cifrado)
// e lê a caixa de saída do driver fake.
type WhatsAppStore interface {
	SetWhatsAppAccount(ctx context.Context, clientID, phoneNumberID, sealedToken string) error
	WhatsAppAccount(ctx context.Context, clientID string) (phoneNumberID, sealedToken string, err error)
	DevOutbox(ctx context.Context, clientID string, limit int) ([]whatsapp.OutboxEntry, error)
}

// WhatsAppDeps liga o canal WhatsApp; Store nil = canal sem configuração por cliente.
type WhatsAppDeps struct {
	Store  WhatsAppStore
	Sealer *whatsapp.Sealer // nil = WHATSAPP_TOKEN_KEY ausente: não aceita credenciais
	// DevOutbox expõe GET /v1/dev/outbox (só fora de production, com o driver fake).
	DevOutbox bool
}

var phoneNumberIDRe = regexp.MustCompile(`^[0-9]{5,32}$`)

type whatsappAccountRequest struct {
	PhoneNumberID string `json:"phone_number_id"`
	AccessToken   string `json:"access_token"`
}

type whatsappAccountResponse struct {
	PhoneNumberID string `json:"phone_number_id"`
	Configured    bool   `json:"configured"`
}

// putWhatsAppAccount grava o número remetente e o token (cifrado com a chave
// do servidor). O token nunca volta em resposta nem em log.
func (s *server) putWhatsAppAccount(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	if s.whatsapp.Sealer == nil {
		writeProblem(w, http.StatusServiceUnavailable, "whatsapp_unavailable", "o servidor está sem WHATSAPP_TOKEN_KEY: credenciais do WhatsApp desligadas")
		return
	}
	var req whatsappAccountRequest
	if !decode(w, r, &req) {
		return
	}
	req.PhoneNumberID = strings.TrimSpace(req.PhoneNumberID)
	if !phoneNumberIDRe.MatchString(req.PhoneNumberID) {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_phone_number_id", "phone_number_id é o id numérico do número na Meta (não o telefone)")
		return
	}
	token := strings.TrimSpace(req.AccessToken)
	if len(token) < 20 || len(token) > 1024 || strings.ContainsAny(token, " \r\n\t") {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_access_token", "access_token inválido")
		return
	}
	sealed, err := s.whatsapp.Sealer.Seal(token, c.ID)
	if err != nil {
		s.internal(w, "cifrar token do WhatsApp", err)
		return
	}
	if err := s.whatsapp.Store.SetWhatsAppAccount(r.Context(), c.ID, req.PhoneNumberID, sealed); err != nil {
		s.internal(w, "salvar conta do WhatsApp", err)
		return
	}
	writeJSON(w, http.StatusOK, whatsappAccountResponse{PhoneNumberID: req.PhoneNumberID, Configured: true})
}

func (s *server) getWhatsAppAccount(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	id, _, err := s.whatsapp.Store.WhatsAppAccount(r.Context(), c.ID)
	if errors.Is(err, whatsapp.ErrNoAccount) {
		writeJSON(w, http.StatusOK, whatsappAccountResponse{Configured: false})
		return
	}
	if err != nil {
		s.internal(w, "ler conta do WhatsApp", err)
		return
	}
	writeJSON(w, http.StatusOK, whatsappAccountResponse{PhoneNumberID: id, Configured: true})
}

// devOutbox lista o que o driver fake "enviou" para o cliente (mais novas primeiro).
func (s *server) devOutbox(w http.ResponseWriter, r *http.Request) {
	c, _ := ClientFrom(r.Context())
	entries, err := s.whatsapp.Store.DevOutbox(r.Context(), c.ID, 50)
	if err != nil {
		s.internal(w, "ler caixa de saída", err)
		return
	}
	if entries == nil {
		entries = []whatsapp.OutboxEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": entries})
}
