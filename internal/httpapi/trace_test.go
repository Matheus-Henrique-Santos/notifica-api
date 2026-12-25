package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/optout"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/tracing"
)

// O pedido grava na mensagem um trecho filho do traceparent recebido, e o log
// de acesso sai com o mesmo trace_id; cabeçalho inválido começa rastreio novo.
func TestTraceparentDoPedidoVaiParaAMensagemEOLog(t *testing.T) {
	a := novoAmbiente(t)
	var buf bytes.Buffer
	a.h = New(Deps{Store: a.st, Queue: a.st, DB: fakeDB{}, Now: func() time.Time { return agora },
		OptOut: optout.NewSigner(segredoTeste), BaseURL: "https://notifica.test/",
		Log: slog.New(tracing.NewLogHandler(slog.NewJSONHandler(&buf, nil)))})
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	const pai = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	corpo := `{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"ABC1D23","nome":"Ana"}}`

	cases := []struct {
		header   string
		mesmoPai bool
	}{
		{pai, true},
		{"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01", false}, // maiúsculas: inválido
		{"", false},
	}
	for _, c := range cases {
		buf.Reset()
		rec := a.req("POST", "/v1/messages", chaveTorque, corpo, "traceparent", c.header)
		if rec.Code != 202 {
			t.Fatalf("POST: %d %s", rec.Code, rec.Body)
		}
		var mr messageResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &mr)
		if bytes.Contains(rec.Body.Bytes(), []byte("traceparent")) {
			t.Error("traceparent não deveria aparecer na resposta")
		}
		got, ok := tracing.Parse(a.st.messages[mr.ID].Traceparent)
		if !ok {
			t.Fatalf("header %q: mensagem sem traceparent válido: %q", c.header, a.st.messages[mr.ID].Traceparent)
		}
		if c.mesmoPai != (got.TraceID == "4bf92f3577b34da6a3ce929d0e0e4736") {
			t.Fatalf("header %q: trace_id gravado %s", c.header, got.TraceID)
		}
		if got.SpanID == "00f067aa0ba902b7" {
			t.Fatal("o serviço deveria abrir o próprio trecho, não repetir o do chamador")
		}
		var linha map[string]any
		for _, l := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			var m map[string]any
			if json.Unmarshal(l, &m) == nil && m["msg"] == "http" && m["path"] == "/v1/messages" {
				linha = m
			}
		}
		if linha["trace_id"] != got.TraceID || linha["span_id"] != got.SpanID {
			t.Fatalf("header %q: log de acesso %v, mensagem %+v", c.header, linha, got)
		}
	}
}

// O tracestate válido segue com a mensagem sem alteração; inválido (inclusive
// com chave vazia) é descartado sem derrubar o pedido, e sem traceparent válido não vale.
func TestTracestateDoPedido(t *testing.T) {
	a := novoAmbiente(t)
	a.req("PUT", "/v1/templates/lembrete", chaveTorque, corpoTemplate)
	const pai = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	corpo := `{"channel":"email","to":"ana@exemplo.com","template":"lembrete","data":{"placa":"ABC1D23","nome":"Ana"}}`
	for _, c := range []struct{ traceparent, tracestate, gravado string }{
		{pai, "rojo=00f067aa0ba902b7, congo=t61rcWkgMzE", "rojo=00f067aa0ba902b7,congo=t61rcWkgMzE"},
		{pai, "=x", ""},
		{pai, "a=1,=x", ""},
		{pai, "Maiuscula=1", ""},
		{"", "rojo=1", ""},
	} {
		rec := a.req("POST", "/v1/messages", chaveTorque, corpo, "traceparent", c.traceparent, "tracestate", c.tracestate)
		if rec.Code != 202 {
			t.Fatalf("tracestate %q: %d %s", c.tracestate, rec.Code, rec.Body)
		}
		var mr messageResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &mr)
		if got := a.st.messages[mr.ID].Tracestate; got != c.gravado {
			t.Errorf("tracestate %q (traceparent %q): gravado %q, queria %q", c.tracestate, c.traceparent, got, c.gravado)
		}
	}
}
