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
	"strings"
)

// Header é o nome do cabeçalho W3C de entrada.
const Header = "traceparent"

// SpanContext identifica um trecho (span) dentro de um rastreio.
type SpanContext struct {
	TraceID string // 32 dígitos hexadecimais minúsculos
	SpanID  string // 16 dígitos hexadecimais minúsculos
	Flags   string // 2 dígitos (01 = amostrado)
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
	return SpanContext{TraceID: sc.TraceID, SpanID: randomHex(8), Flags: sc.Flags}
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
