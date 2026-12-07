package whatsapp

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Status que a Meta devolve para uma mensagem enviada.
const (
	StatusSent      = "sent"
	StatusDelivered = "delivered"
	StatusRead      = "read"
	StatusFailed    = "failed"
)

// StatusUpdate é uma mudança de status de mensagem avisada pela Meta.
type StatusUpdate struct {
	MessageID string // wamid devolvido no envio
	Status    string
	At        time.Time
	Error     string // só em failed
}

// VerifySignature confere o cabeçalho X-Hub-Signature-256 ("sha256=<hex>") que a
// Meta calcula com o App Secret sobre o corpo cru.
func VerifySignature(appSecret, header string, body []byte) bool {
	got, ok := strings.CutPrefix(header, "sha256=")
	if !ok || appSecret == "" {
		return false
	}
	h := hmac.New(sha256.New, []byte(appSecret))
	h.Write(body)
	return hmac.Equal([]byte(strings.ToLower(got)), []byte(hex.EncodeToString(h.Sum(nil))))
}

type statusPayload struct {
	Object string `json:"object"`
	Entry  []struct {
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Statuses []struct {
					ID        string `json:"id"`
					Status    string `json:"status"`
					Timestamp string `json:"timestamp"`
					Errors    []struct {
						Code      int    `json:"code"`
						Title     string `json:"title"`
						Message   string `json:"message"`
						ErrorData struct {
							Details string `json:"details"`
						} `json:"error_data"`
					} `json:"errors"`
				} `json:"statuses"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

// ParseStatuses extrai os status de mensagem de uma notificação da Meta.
// Mensagens recebidas e outros campos são ignorados (o serviço só envia).
func ParseStatuses(body []byte) ([]StatusUpdate, error) {
	var p statusPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("whatsapp: notificação inválida: %w", err)
	}
	if p.Object != "whatsapp_business_account" {
		return nil, fmt.Errorf("whatsapp: object inesperado %q", p.Object)
	}
	var out []StatusUpdate
	for _, e := range p.Entry {
		for _, c := range e.Changes {
			if c.Field != "messages" {
				continue
			}
			for _, s := range c.Value.Statuses {
				if s.ID == "" {
					continue
				}
				u := StatusUpdate{MessageID: s.ID, Status: s.Status, At: time.Now().UTC()}
				if sec, err := strconv.ParseInt(s.Timestamp, 10, 64); err == nil && sec > 0 {
					u.At = time.Unix(sec, 0).UTC()
				}
				if len(s.Errors) > 0 {
					er := s.Errors[0]
					msg := er.Title
					if er.ErrorData.Details != "" {
						msg += ": " + er.ErrorData.Details
					} else if er.Message != "" && er.Message != er.Title {
						msg += ": " + er.Message
					}
					u.Error = fmt.Sprintf("meta %d: %s", er.Code, msg)
				}
				out = append(out, u)
			}
		}
	}
	return out, nil
}
