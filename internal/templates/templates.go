// Package templates valida e renderiza os modelos de mensagem de cada cliente.
//
// Assunto e texto usam text/template; o HTML usa html/template, que escapa as
// variáveis conforme o contexto (um nome "<script>" vira texto, não código).
// Variável ausente nos dados é erro (missingkey=error), nunca "<no value>".
package templates

import (
	"bytes"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"regexp"
	"slices"
	"strings"
	texttemplate "text/template"
	"time"
	"unicode/utf8"
)

// Limites de tamanho do conteúdo de um template.
const (
	MaxSubject = 200
	MaxBody    = 64 << 10
)

var (
	// ErrNotFound indica template inexistente para o cliente.
	ErrNotFound = errors.New("templates: não encontrado")
	// ErrInvalid indica conteúdo que não compila ou fora dos limites.
	ErrInvalid = errors.New("templates: inválido")
	// ErrMissingVariable indica variável usada no template e ausente nos dados.
	ErrMissingVariable = errors.New("templates: variável ausente")

	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// Template é uma versão imutável de um modelo de mensagem: e-mail (Subject,
// Text, HTML) e/ou WhatsApp (template aprovado na Meta).
type Template struct {
	Name      string
	Version   int
	Subject   string
	Text      string
	HTML      string
	WhatsApp  *WhatsApp
	CreatedAt time.Time
}

// WhatsApp aponta para um template aprovado na Meta. Params são text/template
// renderizados com os dados da mensagem, na ordem dos {{1}}, {{2}}… do corpo.
type WhatsApp struct {
	Name     string   `json:"name"`
	Language string   `json:"language"`
	Params   []string `json:"params"`
}

// MaxWhatsAppParams é o máximo de parâmetros do corpo de um template do WhatsApp.
const MaxWhatsAppParams = 20

var (
	waNameRe = regexp.MustCompile(`^[a-z0-9_]{1,512}$`)
	waLangRe = regexp.MustCompile(`^[a-z]{2,3}(_[A-Z]{2})?$`)
)

// HasEmail informa se o template tem conteúdo de e-mail.
func (t Template) HasEmail() bool { return strings.TrimSpace(t.Subject) != "" }

// Rendered é o resultado pronto para envio.
type Rendered struct {
	Subject string
	Text    string
	HTML    string
}

// ValidName confere o identificador (minúsculas, dígitos, _ e -; até 64).
func ValidName(name string) bool { return nameRe.MatchString(name) }

// SameContent informa se duas versões têm o mesmo conteúdo.
func (t Template) SameContent(o Template) bool {
	if t.Subject != o.Subject || t.Text != o.Text || t.HTML != o.HTML || (t.WhatsApp == nil) != (o.WhatsApp == nil) {
		return false
	}
	if t.WhatsApp == nil {
		return true
	}
	a, b := t.WhatsApp, o.WhatsApp
	return a.Name == b.Name && a.Language == b.Language && slices.Equal(a.Params, b.Params)
}

// Validate confere nome, limites e se os três textos compilam.
func Validate(t Template) error {
	switch {
	case !ValidName(t.Name):
		return fmt.Errorf("%w: nome deve usar a-z, 0-9, _ e - (até 64)", ErrInvalid)
	case t.WhatsApp == nil && (strings.TrimSpace(t.Subject) == "" || strings.TrimSpace(t.Text) == ""):
		return fmt.Errorf("%w: subject e text são obrigatórios (ou informe whatsapp)", ErrInvalid)
	case (strings.TrimSpace(t.Subject) == "") != (strings.TrimSpace(t.Text) == ""):
		return fmt.Errorf("%w: e-mail precisa de subject e text juntos", ErrInvalid)
	case utf8.RuneCountInString(t.Subject) > MaxSubject:
		return fmt.Errorf("%w: subject passa de %d caracteres", ErrInvalid, MaxSubject)
	case len(t.Text) > MaxBody || len(t.HTML) > MaxBody:
		return fmt.Errorf("%w: text/html passam de %d bytes", ErrInvalid, MaxBody)
	}
	if _, err := parse(t); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if w := t.WhatsApp; w != nil {
		switch {
		case !waNameRe.MatchString(w.Name):
			return fmt.Errorf("%w: whatsapp.name deve ser o nome aprovado na Meta (a-z, 0-9 e _)", ErrInvalid)
		case !waLangRe.MatchString(w.Language):
			return fmt.Errorf("%w: whatsapp.language inválido (ex.: pt_BR)", ErrInvalid)
		case len(w.Params) > MaxWhatsAppParams:
			return fmt.Errorf("%w: whatsapp.params aceita até %d itens", ErrInvalid, MaxWhatsAppParams)
		}
		for i, p := range w.Params {
			if len(p) > 1024 {
				return fmt.Errorf("%w: whatsapp.params[%d] passa de 1024 bytes", ErrInvalid, i)
			}
			if _, err := texttemplate.New("param").Option("missingkey=error").Parse(p); err != nil {
				return fmt.Errorf("%w: whatsapp.params[%d]: %v", ErrInvalid, i, err)
			}
		}
	}
	return nil
}

// RenderWhatsApp aplica os dados aos parâmetros do template do WhatsApp. Cada
// parâmetro sai numa linha só e sem espaços repetidos (regra da Meta).
func RenderWhatsApp(t Template, data map[string]any) ([]string, error) {
	if t.WhatsApp == nil {
		return nil, fmt.Errorf("%w: o template não tem a parte whatsapp", ErrInvalid)
	}
	data, nulls := normalize(data)
	out := make([]string, len(t.WhatsApp.Params))
	var buf bytes.Buffer
	for i, p := range t.WhatsApp.Params {
		tp, err := texttemplate.New("param").Option("missingkey=error").Parse(p)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		buf.Reset()
		if err := tp.Execute(&buf, data); err != nil {
			if strings.Contains(err.Error(), "map has no entry for key") {
				return nil, fmt.Errorf("%w: %v", ErrMissingVariable, err)
			}
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if err := checkNulls(buf.String(), nulls); err != nil {
			return nil, err
		}
		out[i] = strings.Join(strings.Fields(buf.String()), " ")
		if out[i] == "" {
			return nil, fmt.Errorf("%w: whatsapp.params[%d] ficou vazio", ErrInvalid, i)
		}
	}
	return out, nil
}

type parsed struct {
	subject, text *texttemplate.Template
	html          *htmltemplate.Template
}

func parse(t Template) (parsed, error) {
	var p parsed
	var err error
	if p.subject, err = texttemplate.New("subject").Option("missingkey=error").Parse(t.Subject); err != nil {
		return p, err
	}
	if p.text, err = texttemplate.New("text").Option("missingkey=error").Parse(t.Text); err != nil {
		return p, err
	}
	if t.HTML != "" {
		if p.html, err = htmltemplate.New("html").Option("missingkey=error").Parse(t.HTML); err != nil {
			return p, err
		}
	}
	return p, nil
}

// Render aplica os dados. O assunto sai em uma linha só (sem CR/LF), o que
// impede injeção de cabeçalho no e-mail.
func Render(t Template, data map[string]any) (Rendered, error) {
	p, err := parse(t)
	if err != nil {
		return Rendered{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	data, nulls := normalize(data)
	var r Rendered
	var buf bytes.Buffer
	exec := func(run func() error) (string, error) {
		buf.Reset()
		if err := run(); err != nil {
			if strings.Contains(err.Error(), "map has no entry for key") {
				return "", fmt.Errorf("%w: %v", ErrMissingVariable, err)
			}
			return "", fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		return buf.String(), checkNulls(buf.String(), nulls)
	}
	if r.Subject, err = exec(func() error { return p.subject.Execute(&buf, data) }); err != nil {
		return Rendered{}, err
	}
	r.Subject = strings.Join(strings.Fields(r.Subject), " ")
	if r.Text, err = exec(func() error { return p.text.Execute(&buf, data) }); err != nil {
		return Rendered{}, err
	}
	if p.html != nil {
		if r.HTML, err = exec(func() error { return p.html.Execute(&buf, data) }); err != nil {
			return Rendered{}, err
		}
		if err := checkNullsHTML(t.HTML, data, nulls); err != nil {
			return Rendered{}, err
		}
	}
	return r, nil
}
