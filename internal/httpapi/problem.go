package httpapi

import (
	"encoding/json"
	"net/http"
)

// problem segue a RFC 9457 (application/problem+json) com um campo "code" estável
// para o cliente tratar o erro sem depender do texto.
type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
	// MessageID acompanha delivery_failed: a mensagem foi gravada e pode ser consultada.
	MessageID string `json:"messageId,omitempty"`
}

func writeProblem(w http.ResponseWriter, status int, code, detail string) {
	writeProblemWith(w, problem{Status: status, Code: code, Detail: detail})
}

func writeProblemWith(w http.ResponseWriter, p problem) {
	p.Type = "about:blank"
	p.Title = http.StatusText(p.Status)
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
