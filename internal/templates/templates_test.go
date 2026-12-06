package templates

import (
	"errors"
	"strings"
	"testing"
)

var lembrete = Template{
	Name:    "lembrete-revisao",
	Subject: "Revisão do {{.placa}} amanhã",
	Text:    "Olá, {{.nome}}! Sua revisão é às {{.hora}}.",
	HTML:    "<p>Olá, <b>{{.nome}}</b>! Sua revisão é às {{.hora}}.</p>",
}

func TestRender(t *testing.T) {
	r, err := Render(lembrete, map[string]any{"placa": "ABC1D23", "nome": "Ana", "hora": "09:00"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Subject != "Revisão do ABC1D23 amanhã" || r.Text != "Olá, Ana! Sua revisão é às 09:00." {
		t.Fatalf("render: %+v", r)
	}
	if !strings.Contains(r.HTML, "<b>Ana</b>") {
		t.Fatalf("html: %s", r.HTML)
	}
}

func TestHTMLEscapaVariaveis(t *testing.T) {
	r, err := Render(lembrete, map[string]any{"placa": "X", "nome": `<script>alert(1)</script>`, "hora": "9h"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.HTML, "<script>") || !strings.Contains(r.HTML, "&lt;script&gt;") {
		t.Fatalf("html sem escape: %s", r.HTML)
	}
}

func TestVariavelAusente(t *testing.T) {
	_, err := Render(lembrete, map[string]any{"placa": "X", "nome": "Ana"})
	if !errors.Is(err, ErrMissingVariable) {
		t.Fatalf("esperava ErrMissingVariable, veio %v", err)
	}
	_, err = Render(lembrete, nil)
	if !errors.Is(err, ErrMissingVariable) {
		t.Fatalf("dados nulos: %v", err)
	}
}

func TestAssuntoSemQuebraDeLinha(t *testing.T) {
	tpl := lembrete
	tpl.Subject = "Oi {{.nome}}"
	r, err := Render(tpl, map[string]any{"nome": "Ana\r\nBcc: alvo@exemplo.com", "placa": "X", "hora": "9h"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(r.Subject, "\r\n") {
		t.Fatalf("assunto com quebra: %q", r.Subject)
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(lembrete); err != nil {
		t.Fatal(err)
	}
	ruins := []Template{
		{Name: "Com Espaco", Subject: "a", Text: "b"},
		{Name: "", Subject: "a", Text: "b"},
		{Name: "ok", Subject: "", Text: "b"},
		{Name: "ok", Subject: "a", Text: "  "},
		{Name: "ok", Subject: "{{.x", Text: "b"},
		{Name: "ok", Subject: "a", Text: "{{if}}"},
		{Name: "ok", Subject: "a", Text: "b", HTML: "<p>{{.x</p>"},
		{Name: "ok", Subject: strings.Repeat("a", MaxSubject+1), Text: "b"},
		{Name: "ok", Subject: "a", Text: strings.Repeat("b", MaxBody+1)},
	}
	for _, tpl := range ruins {
		if err := Validate(tpl); !errors.Is(err, ErrInvalid) {
			t.Errorf("aceitou %q/%q: %v", tpl.Name, tpl.Subject, err)
		}
	}
}

func TestSameContent(t *testing.T) {
	outro := lembrete
	outro.Version = 7
	if !lembrete.SameContent(outro) {
		t.Fatal("mesmo conteúdo com versão diferente deveria ser igual")
	}
	outro.HTML = ""
	if lembrete.SameContent(outro) {
		t.Fatal("HTML diferente deveria contar")
	}
}
