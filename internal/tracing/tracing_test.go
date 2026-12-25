package tracing

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	const ok = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	sc, valid := Parse(ok)
	if !valid || sc.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || sc.SpanID != "00f067aa0ba902b7" || sc.Flags != "01" {
		t.Fatalf("Parse(%q) = %+v, %v", ok, sc, valid)
	}
	if sc.String() != ok {
		t.Fatalf("String() = %q", sc.String())
	}
	// Versão futura com campo a mais é aceita (a especificação manda ler os 4 primeiros).
	if sc, valid := Parse("01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-ff-extra"); !valid || sc.Flags != "01" {
		t.Fatalf("versão futura com campo extra: %+v %v (flags só com o bit sampled)", sc, valid)
	}
	if sc, _ := Parse("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-02"); sc.Flags != "00" {
		t.Fatalf("bit desconhecido sem sampled deveria virar 00, veio %q", sc.Flags)
	}
	invalidos := []string{
		"",
		"lixo",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra", // 00 com tamanho errado
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",       // versão proibida
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",       // trace zerado
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",       // span zerado
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",       // maiúsculas
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-0g",
		"00_4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01x",
	}
	for _, v := range invalidos {
		if sc, valid := Parse(v); valid {
			t.Errorf("Parse(%q) aceitou: %+v", v, sc)
		}
	}
}

func TestChildKeepsTraceAndNewStarts(t *testing.T) {
	parent, _ := Parse("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00")
	child := parent.Child()
	if child.TraceID != parent.TraceID || child.SpanID == parent.SpanID || child.Flags != "00" {
		t.Fatalf("Child() = %+v", child)
	}
	if _, valid := Parse(child.String()); !valid {
		t.Fatalf("filho gera traceparent inválido: %q", child.String())
	}
	n := SpanContext{}.Child()
	if _, valid := Parse(n.String()); !valid || n.Flags != "01" {
		t.Fatalf("rastreio novo inválido: %+v", n)
	}
	if New().TraceID == New().TraceID {
		t.Fatal("dois rastreios novos com o mesmo id")
	}
}

func TestLogHandlerAddsIDs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(NewLogHandler(slog.NewJSONHandler(&buf, nil))).With("svc", "x")
	sc := New()
	log.InfoContext(With(context.Background(), sc), "com rastreio")
	log.Info("sem rastreio")
	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("esperava 2 linhas, veio %q", buf.String())
	}
	var a, b map[string]any
	_ = json.Unmarshal(lines[0], &a)
	_ = json.Unmarshal(lines[1], &b)
	if a["trace_id"] != sc.TraceID || a["span_id"] != sc.SpanID || a["svc"] != "x" {
		t.Fatalf("linha com rastreio: %v", a)
	}
	if _, has := b["trace_id"]; has {
		t.Fatalf("linha sem contexto ganhou trace_id: %v", b)
	}
}

func TestParseState(t *testing.T) {
	validos := map[string]string{
		"congo=t61rcWkgMzE":                           "congo=t61rcWkgMzE",
		" rojo=00f067aa0ba902b7 ,, congo=t61rcWkg ":   "rojo=00f067aa0ba902b7,congo=t61rcWkg",
		"fornecedor@sys=valor com espaco,a/b*c_d-e=1": "fornecedor@sys=valor com espaco,a/b*c_d-e=1",
		"1abc@dt=x": "1abc@dt=x", // tenant pode começar com dígito
		"":          "",
	}
	for in, want := range validos {
		if got, ok := ParseState(in); !ok || got != want {
			t.Errorf("ParseState(%q) = %q, %v; queria %q", in, got, ok, want)
		}
	}
	invalidos := []string{
		"semigual",
		"Maiuscula=1",
		"1abc=x",            // simple-key começa com letra
		"a=1,a=2",           // chave repetida
		"a=",                // valor vazio
		"a=fim com espaço ", // espaço no fim do valor
		"a=b=c",
		"a=\x01",
		"a@=1",
		"=x", // chave vazia (não pode derrubar o pedido)
		"a=1,=x",
		"@sys=1",
		"a@" + strings.Repeat("b", 15) + "=1",
		strings.Repeat("a", 257) + "=1",
		"a=" + strings.Repeat("v", 257),
	}
	for _, in := range invalidos {
		if got, ok := ParseState(in); ok {
			t.Errorf("ParseState(%q) aceitou: %q", in, got)
		}
	}
	// 33 itens ou mais de 512 caracteres: descartado inteiro.
	var muitos []string
	for i := range 33 {
		muitos = append(muitos, "k"+strconv.Itoa(i)+"=v")
	}
	if _, ok := ParseState(strings.Join(muitos, ",")); ok {
		t.Error("33 itens aceitos")
	}
	if _, ok := ParseState("a=" + strings.Repeat("v", 256) + ",b=" + strings.Repeat("v", 256)); ok {
		t.Error("mais de 512 caracteres aceitos")
	}
}

func TestFromHeadersERestore(t *testing.T) {
	const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	h := http.Header{}
	h.Set(Header, tp)
	h.Add(StateHeader, "rojo=1")
	h.Add(StateHeader, "congo=2") // vários cabeçalhos tracestate valem como uma lista só
	sc, ok := FromHeaders(h)
	if !ok || sc.State != "rojo=1,congo=2" {
		t.Fatalf("FromHeaders: %+v %v", sc, ok)
	}
	if child := sc.Child(); child.State != sc.State || child.TraceID != sc.TraceID {
		t.Fatalf("filho perdeu o tracestate: %+v", child)
	}
	h.Set(StateHeader, "Inválido")
	if sc, _ := FromHeaders(h); sc.State != "" || !sc.Valid() {
		t.Fatalf("tracestate inválido deveria ser descartado sem perder o traceparent: %+v", sc)
	}
	h.Set(Header, "lixo")
	h.Set(StateHeader, "rojo=1")
	if sc, ok := FromHeaders(h); ok || sc.State != "" {
		t.Fatalf("tracestate sem traceparent válido não vale: %+v", sc)
	}
	if sc := Restore(tp, "rojo=1"); sc.String() != tp || sc.State != "rojo=1" {
		t.Fatalf("Restore: %+v", sc)
	}
	if sc := Restore("", "rojo=1"); sc.Valid() || sc.State != "" {
		t.Fatalf("Restore sem traceparent: %+v", sc)
	}
}
