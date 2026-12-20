// Package whatsapp envia mensagens de template aprovado pela WhatsApp Cloud API
// (Graph API da Meta) e guarda o token de acesso de cada cliente cifrado.
//
// Fora da janela de 24 h de conversa, a Meta só aceita templates aprovados
// (nome + idioma + parâmetros do corpo), então é só isso que o serviço envia.
package whatsapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// DefaultGraphVersion é a versão da Graph API usada quando WHATSAPP_GRAPH_VERSION não é informada.
const DefaultGraphVersion = "v23.0"

// MaxParams é o máximo de parâmetros de corpo aceitos num template.
const MaxParams = 20

var (
	templateNameRe = regexp.MustCompile(`^[a-z0-9_]{1,512}$`)
	languageRe     = regexp.MustCompile(`^[a-z]{2,3}(_[A-Z]{2})?$`)
	versionRe      = regexp.MustCompile(`^v\d{1,3}\.\d{1,2}$`)
)

// Credentials identificam o número remetente do cliente na Meta.
type Credentials struct {
	PhoneNumberID string
	AccessToken   string
}

// Message é um template aprovado para um telefone E.164.
type Message struct {
	To       string // E.164 normalizado, ex.: +5511987654321
	Template string
	Language string // ex.: pt_BR
	Params   []string
}

// Validate confere nome, idioma, telefone e parâmetros antes de chamar a Meta.
func (m Message) Validate() error {
	switch {
	case !templateNameRe.MatchString(m.Template):
		return errors.New("whatsapp: nome do template deve usar a-z, 0-9 e _ (como aprovado na Meta)")
	case !languageRe.MatchString(m.Language):
		return errors.New("whatsapp: idioma do template inválido (ex.: pt_BR)")
	case len(m.Params) > MaxParams:
		return fmt.Errorf("whatsapp: no máximo %d parâmetros", MaxParams)
	}
	for i, p := range m.Params {
		if strings.TrimSpace(p) == "" || strings.ContainsAny(p, "\n\t") || strings.Contains(p, "    ") {
			// Regra da Meta: parâmetro não pode ser vazio, ter quebra de linha, tab ou 4+ espaços seguidos.
			return fmt.Errorf("whatsapp: parâmetro %d vazio ou com quebra de linha/tab/espaços em excesso", i+1)
		}
	}
	if _, err := NormalizePhone(m.To); err != nil {
		return err
	}
	return nil
}

// Sender envia uma mensagem e devolve o id da Meta (wamid).
type Sender interface {
	Send(ctx context.Context, c Credentials, m Message) (string, error)
}

// Error é uma recusa da Graph API. Retryable diz se vale tentar de novo
// (429, 5xx e limites de taxa da Meta); o resto é definitivo (ex.: 131026
// número sem WhatsApp, template inexistente, token inválido).
type Error struct {
	Status    int
	Code      int
	Message   string
	Retryable bool
}

func (e *Error) Error() string {
	return fmt.Sprintf("whatsapp: Meta respondeu %d (código %d): %s", e.Status, e.Code, e.Message)
}

// IsPermanent informa se o erro não muda com novas tentativas.
func IsPermanent(err error) bool {
	var e *Error
	return errors.As(err, &e) && !e.Retryable
}

// Códigos da Meta que são limite de taxa ou falha temporária mesmo vindo com HTTP 400.
var retryableCodes = map[int]bool{
	1: true, 2: true, // erro desconhecido / serviço temporariamente indisponível
	4: true, 80007: true, 130429: true, 131056: true, // limites de taxa
	131000: true, // algo deu errado (genérico do lado da Meta)
}

// Cloud fala com a Graph API.
type Cloud struct {
	BaseURL string // padrão https://graph.facebook.com
	Version string // padrão DefaultGraphVersion
	HTTP    *http.Client
}

// NewCloud valida a versão e usa um cliente HTTP com timeout.
func NewCloud(baseURL, version string) (*Cloud, error) {
	if version == "" {
		version = DefaultGraphVersion
	}
	if !versionRe.MatchString(version) {
		return nil, fmt.Errorf("whatsapp: versão da Graph API inválida %q (ex.: %s)", version, DefaultGraphVersion)
	}
	if baseURL == "" {
		baseURL = "https://graph.facebook.com"
	}
	return &Cloud{BaseURL: strings.TrimRight(baseURL, "/"), Version: version, HTTP: &http.Client{Timeout: 15 * time.Second}}, nil
}

type graphRequest struct {
	MessagingProduct string        `json:"messaging_product"`
	RecipientType    string        `json:"recipient_type"`
	To               string        `json:"to"`
	Type             string        `json:"type"`
	Template         graphTemplate `json:"template"`
}

type graphTemplate struct {
	Name       string           `json:"name"`
	Language   graphLanguage    `json:"language"`
	Components []graphComponent `json:"components,omitempty"`
}

type graphLanguage struct {
	Code string `json:"code"`
}

type graphComponent struct {
	Type       string       `json:"type"`
	Parameters []graphParam `json:"parameters"`
}

type graphParam struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Payload monta o corpo do POST /{phone-number-id}/messages.
func Payload(m Message) ([]byte, error) {
	to, err := NormalizePhone(m.To)
	if err != nil {
		return nil, err
	}
	req := graphRequest{
		MessagingProduct: "whatsapp", RecipientType: "individual", To: strings.TrimPrefix(to, "+"), Type: "template",
		Template: graphTemplate{Name: m.Template, Language: graphLanguage{Code: m.Language}},
	}
	if len(m.Params) > 0 {
		params := make([]graphParam, len(m.Params))
		for i, p := range m.Params {
			params[i] = graphParam{Type: "text", Text: p}
		}
		req.Template.Components = []graphComponent{{Type: "body", Parameters: params}}
	}
	return json.Marshal(req)
}

// Send envia o template. Erro de rede é temporário; a resposta da Meta é
// classificada em *Error. O token nunca entra na mensagem de erro.
func (c *Cloud) Send(ctx context.Context, cred Credentials, m Message) (string, error) {
	if err := m.Validate(); err != nil {
		return "", &Error{Message: err.Error()}
	}
	if cred.PhoneNumberID == "" || cred.AccessToken == "" {
		return "", &Error{Message: "credenciais do WhatsApp não configuradas para o cliente"}
	}
	body, err := Payload(m)
	if err != nil {
		return "", &Error{Message: err.Error()}
	}
	url := fmt.Sprintf("%s/%s/%s/messages", c.BaseURL, c.Version, cred.PhoneNumberID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", &Error{Message: "phone_number_id inválido"}
	}
	req.Header.Set("Authorization", "Bearer "+cred.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// Não devolve err direto: a URL de erro não tem o token, mas o tipo pode carregar a requisição.
		return "", fmt.Errorf("whatsapp: falha de rede ao chamar a Graph API: %s", redact(err.Error(), cred.AccessToken))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var ok struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &ok); err != nil || len(ok.Messages) == 0 || ok.Messages[0].ID == "" {
			// 2xx quer dizer que a Meta aceitou: repetir mandaria a mensagem duas
			// vezes. Sem o id não há como confirmar, então a falha é definitiva.
			return "", &Error{Status: resp.StatusCode, Message: "a Graph API aceitou o pedido, mas respondeu sem o id da mensagem; não foi repetido para não duplicar"}
		}
		return ok.Messages[0].ID, nil
	}
	var fail struct {
		Error struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &fail)
	msg := fail.Error.Message
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return "", &Error{
		Status:    resp.StatusCode,
		Code:      fail.Error.Code,
		Message:   redact(truncate(msg, 300), cred.AccessToken),
		Retryable: resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || retryableCodes[fail.Error.Code],
	}
}

func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[token]")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n-- // não corta no meio de um caractere: o banco recusa UTF-8 inválido
	}
	return s[:n] + "…"
}

var phoneJunk = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")

// NormalizePhone devolve o telefone em E.164 (+5511987654321). Aceita espaços,
// hífens e parênteses. Números do Brasil (+55) precisam de DDD válido (11–99,
// sem zero) e 8 dígitos (fixo, começa com 2–5) ou 9 dígitos (celular, começa com 9).
func NormalizePhone(s string) (string, error) {
	p := phoneJunk.Replace(strings.TrimSpace(s))
	bad := fmt.Errorf("whatsapp: telefone inválido %q (use E.164, ex.: +5511987654321)", s)
	if len(p) < 9 || len(p) > 16 || p[0] != '+' || p[1] == '0' {
		return "", bad
	}
	if _, err := strconv.ParseUint(p[1:], 10, 64); err != nil {
		return "", bad
	}
	if strings.HasPrefix(p, "+55") {
		local := p[3:]
		if len(local) != 10 && len(local) != 11 {
			return "", bad
		}
		if local[0] == '0' || local[1] == '0' {
			return "", bad // DDD 11–99 sem zero
		}
		n := local[2:]
		switch {
		case len(n) == 9 && n[0] == '9':
		case len(n) == 8 && n[0] >= '2' && n[0] <= '5':
		default:
			return "", bad
		}
	}
	return p, nil
}

// ErrNoAccount indica cliente sem número do WhatsApp configurado.
var ErrNoAccount = errors.New("whatsapp: conta não configurada")

// OutboxEntry é uma mensagem "enviada" pelo driver fake (dev e CI).
type OutboxEntry struct {
	MessageID string    `json:"message_id"`
	To        string    `json:"to"`
	Template  string    `json:"template"`
	Language  string    `json:"language"`
	Params    []string  `json:"params"`
	CreatedAt time.Time `json:"created_at"`
}
