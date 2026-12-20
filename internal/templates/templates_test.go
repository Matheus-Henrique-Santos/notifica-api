package templates

import (
	"encoding/json"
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

// dados decodifica como a API faz: números viram float64 e null vira nil.
func dados(t *testing.T, raw string) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestNumerosSemNotacaoCientifica(t *testing.T) {
	tpl := Template{
		Name: "p", Subject: "Pedido {{.pedido}}",
		Text:     `{{.valor}} {{.preco}} {{.item.qtd}} {{index .ids 0}} {{printf "%.2f" .preco}} {{if gt .preco 5.0}}caro{{end}}`,
		HTML:     `<a href="https://x.test/p/{{.pedido}}">{{.tel}}</a>`,
		WhatsApp: &WhatsApp{Name: "p", Language: "pt_BR", Params: []string{"{{.pedido}}"}},
	}
	d := dados(t, `{"pedido":1234567,"valor":1000000,"preco":19.9,"item":{"qtd":12345678},"ids":[7654321],"tel":5511987654321}`)
	r, err := Render(tpl, d)
	if err != nil {
		t.Fatal(err)
	}
	if r.Subject != "Pedido 1234567" || r.Text != "1000000 19.9 12345678 7654321 19.90 caro" ||
		r.HTML != `<a href="https://x.test/p/1234567">5511987654321</a>` {
		t.Fatalf("%+v", r)
	}
	if p, err := RenderWhatsApp(tpl, d); err != nil || p[0] != "1234567" {
		t.Fatalf("whatsapp: %v %v", p, err)
	}
	if _, ok := d["pedido"].(float64); !ok {
		t.Fatal("Render alterou os dados do pedido")
	}
}

func TestValorNullNaoChegaAoDestinatario(t *testing.T) {
	d := dados(t, `{"nome":null,"cliente":{"cpf":null},"ok":"sim"}`)
	for campo, tpl := range map[string]Template{
		"assunto":        {Subject: "Oi {{.nome}}", Text: "x"},
		"texto":          {Subject: "x", Text: "Oi {{.nome}}"},
		"html":           {Subject: "x", Text: "x", HTML: "<b>{{.nome}}</b>"},
		"aninhado":       {Subject: "x", Text: "{{.cliente.cpf}}"},
		"printf":         {Subject: "x", Text: `R$ {{printf "%.2f" .nome}}`},
		"printf no html": {Subject: "x", Text: "x", HTML: `<a href="/{{.ok}}">R$ {{printf "%.2f" .nome}}</a>`},
	} {
		if _, err := Render(tpl, d); !errors.Is(err, ErrMissingVariable) || !strings.Contains(err.Error(), "cliente.cpf, nome") {
			t.Errorf("%s: %v", campo, err)
		}
	}
	w := Template{WhatsApp: &WhatsApp{Name: "p", Language: "pt_BR", Params: []string{"{{.nome}}"}}}
	if _, err := RenderWhatsApp(w, d); !errors.Is(err, ErrMissingVariable) {
		t.Errorf("whatsapp: %v", err)
	}
	// Campo opcional: o template decide o que mostrar no lugar do null.
	for fonte, esperado := range map[string]string{
		`{{if .nome}}Olá, {{.nome}}{{else}}Olá{{end}}`: "Olá",
		`{{or .nome "cliente"}}`:                       "cliente",
		`{{with .nome}}{{.}}{{else}}-{{end}}`:          "-",
		`{{if eq .nome "Ana"}}a{{else}}b{{end}}`:       "b",
		`{{if ne .nome "Ana"}}a{{end}}`:                "a",
		`{{range .nome}}x{{end}}{{.ok}}`:               "sim",
	} {
		r, err := Render(Template{Subject: "x", Text: fonte, HTML: fonte}, d)
		if err != nil || r.Text != esperado || r.HTML != esperado {
			t.Errorf("%s: %q %q %v", fonte, r.Text, r.HTML, err)
		}
	}
}
