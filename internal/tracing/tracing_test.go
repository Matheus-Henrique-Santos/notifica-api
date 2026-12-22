package tracing

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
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
