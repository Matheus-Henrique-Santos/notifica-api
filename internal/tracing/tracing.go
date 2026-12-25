// Package tracing propaga o contexto de rastreio W3C (cabeçalho traceparent)
// da requisição HTTP até o envio feito pelo worker, e põe trace_id e span_id
// nos logs. Não depende de SDK: o formato é pequeno e estável
// (https://www.w3.org/TR/trace-context/), e exportar spans é outra decisão.
package tracing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"
)

// Header é o nome do cabeçalho W3C de entrada.
const Header = "traceparent"

// StateHeader é o cabeçalho W3C com os dados de cada fornecedor de rastreio
// (tracestate). Não é interpretado aqui: só segue junto do traceparent.
const StateHeader = "tracestate"

// SpanContext identifica um trecho (span) dentro de um rastreio.
type SpanContext struct {
	TraceID string // 32 dígitos hexadecimais minúsculos
	SpanID  string // 16 dígitos hexadecimais minúsculos
	Flags   string // 2 dígitos (01 = amostrado)
	// State é o tracestate recebido junto (já conferido por ParseState), ou "".
	// Segue igual nos trechos filhos: quem não é fornecedor de rastreio não o altera.
	State string
}

// Valid diz se o contexto tem ids utilizáveis.
func (sc SpanContext) Valid() bool { return sc.TraceID != "" && sc.SpanID != "" }

// String devolve o valor do cabeçalho traceparent (versão 00), ou "" se inválido.
func (sc SpanContext) String() string {
	if !sc.Valid() {
		return ""
	}
	return "00-" + sc.TraceID + "-" + sc.SpanID + "-" + sc.Flags
}

// Child abre um trecho novo no mesmo rastreio. Sem contexto válido, começa um
// rastreio novo (amostrado).
func (sc SpanContext) Child() SpanContext {
	if !sc.Valid() {
		return New()
	}
	return SpanContext{TraceID: sc.TraceID, SpanID: randomHex(8), Flags: sc.Flags, State: sc.State}
}

// New começa um rastreio novo.
func New() SpanContext {
	return SpanContext{TraceID: randomHex(16), SpanID: randomHex(8), Flags: "01"}
}

// Parse lê um traceparent. Valor fora da especificação (ids com zeros, letras
// maiúsculas, versão ff, tamanho errado) volta com ok=false: quem chama começa
// um rastreio novo em vez de propagar lixo.
func Parse(v string) (sc SpanContext, ok bool) {
	v = strings.TrimSpace(v)
	if len(v) < 55 {
		return SpanContext{}, false
	}
	version := v[0:2]
	if !isHex(version) || version == "ff" {
		return SpanContext{}, false
	}
	// Versão 00 tem tamanho exato; versões futuras podem trazer campos depois de "-".
	if version == "00" && len(v) != 55 {
		return SpanContext{}, false
	}
	if len(v) > 55 && v[55] != '-' {
		return SpanContext{}, false
	}
	if v[2] != '-' || v[35] != '-' || v[52] != '-' {
		return SpanContext{}, false
	}
	trace, span, flags := v[3:35], v[36:52], v[53:55]
	if !isHex(trace) || !isHex(span) || !isHex(flags) || allZero(trace) || allZero(span) {
		return SpanContext{}, false
	}
	// Emitimos a versão 00: dos bits de flags só o "sampled" é definido nela.
	if b, _ := hex.DecodeString(flags); b[0]&1 == 1 {
		flags = "01"
	} else {
		flags = "00"
	}
	return SpanContext{TraceID: trace, SpanID: span, Flags: flags}, true
}

// Limites do tracestate (W3C Trace Context, seção 3.3).
const (
	maxStateLen     = 512
	maxStateMembers = 32
)

// ParseState confere um tracestate (vários cabeçalhos já juntos por vírgula) e
// devolve a lista normalizada, sem espaços em volta e sem itens vazios. Valor
// fora do formato, com chave repetida, com mais de 32 itens ou maior que 512
// caracteres volta com ok=false e deve ser descartado inteiro: a especificação
// permite descartar, e repassar parte dele mudaria o significado para o fornecedor.
func ParseState(v string) (string, bool) {
	var out []string
	seen := map[string]bool{}
	for member := range strings.SplitSeq(v, ",") {
		member = strings.Trim(member, " \t")
		if member == "" {
			continue
		}
		key, value, ok := strings.Cut(member, "=")
		if !ok || !validStateKey(key) || !validStateValue(value) || seen[key] {
			return "", false
		}
		seen[key] = true
		out = append(out, member)
	}
	s := strings.Join(out, ",")
	if len(out) > maxStateMembers || len(s) > maxStateLen {
		return "", false
	}
	return s, true
}

// validStateKey: simple-key ("a-z" no início, depois a-z 0-9 _ - * /, até 256)
// ou multi-tenant-key (tenant@system, com tenant até 241 e system até 14).
func validStateKey(k string) bool {
	if k == "" {
		return false
	}
	tenant, system, multi := strings.Cut(k, "@")
	if !multi {
		return len(k) <= 256 && k[0] >= 'a' && k[0] <= 'z' && keyChars(k[1:])
	}
	return len(tenant) >= 1 && len(tenant) <= 241 && isLowerDigit(tenant[0]) && keyChars(tenant[1:]) &&
		len(system) >= 1 && len(system) <= 14 && system[0] >= 'a' && system[0] <= 'z' && keyChars(system[1:])
}

func isLowerDigit(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') }

func keyChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; !isLowerDigit(c) && c != '_' && c != '-' && c != '*' && c != '/' {
			return false
		}
	}
	return true
}

// validStateValue: 1 a 256 caracteres ASCII visíveis ou espaço, sem "," nem "=",
// e sem espaço no fim.
func validStateValue(v string) bool {
	if len(v) == 0 || len(v) > 256 || v[len(v)-1] == ' ' {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < 0x20 || c > 0x7e || c == ',' || c == '=' {
			return false
		}
	}
	return true
}

// FromHeaders lê traceparent e tracestate de uma requisição ou resposta. O
// tracestate só vale junto de um traceparent válido; inválido é descartado.
func FromHeaders(h http.Header) (SpanContext, bool) {
	sc, ok := Parse(h.Get(Header))
	if !ok {
		return SpanContext{}, false
	}
	if st, ok := ParseState(strings.Join(h.Values(StateHeader), ",")); ok {
		sc.State = st
	}
	return sc, true
}

// Restore remonta o trecho gravado (traceparent e tracestate em colunas).
// Valores inválidos voltam vazios: o chamador começa um rastreio novo.
func Restore(traceparent, tracestate string) SpanContext {
	sc, ok := Parse(traceparent)
	if !ok {
		return SpanContext{}
	}
	if st, ok := ParseState(tracestate); ok {
		sc.State = st
	}
	return sc
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func allZero(s string) bool { return strings.Trim(s, "0") == "" }

func randomHex(n int) string {
	b := make([]byte, n)
	for {
		_, _ = rand.Read(b) // crypto/rand.Read não falha (Go 1.24+)
		s := hex.EncodeToString(b)
		if !allZero(s) {
			return s
		}
	}
}

type ctxKey struct{}

// With guarda o trecho no contexto.
func With(ctx context.Context, sc SpanContext) context.Context {
	return context.WithValue(ctx, ctxKey{}, sc)
}

// From devolve o trecho do contexto (zero se não houver).
func From(ctx context.Context) SpanContext {
	sc, _ := ctx.Value(ctxKey{}).(SpanContext)
	return sc
}

// LogHandler acrescenta trace_id e span_id às linhas de log escritas com um
// contexto que carrega um trecho (InfoContext, WarnContext…).
type LogHandler struct{ slog.Handler }

// NewLogHandler embrulha h.
func NewLogHandler(h slog.Handler) *LogHandler { return &LogHandler{Handler: h} }

// Handle implementa slog.Handler.
func (h *LogHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := From(ctx); sc.Valid() {
		r.AddAttrs(slog.String("trace_id", sc.TraceID), slog.String("span_id", sc.SpanID))
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs implementa slog.Handler.
func (h *LogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &LogHandler{Handler: h.Handler.WithAttrs(as)}
}

// WithGroup implementa slog.Handler.
func (h *LogHandler) WithGroup(name string) slog.Handler {
	return &LogHandler{Handler: h.Handler.WithGroup(name)}
}
