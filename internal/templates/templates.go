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

// Template é uma versão imutável de um modelo de e-mail.
type Template struct {
	Name      string
	Version   int
	Subject   string
	Text      string
	HTML      string
	CreatedAt time.Time
}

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
	return t.Subject == o.Subject && t.Text == o.Text && t.HTML == o.HTML
}

// Validate confere nome, limites e se os três textos compilam.
func Validate(t Template) error {
	switch {
	case !ValidName(t.Name):
		return fmt.Errorf("%w: nome deve usar a-z, 0-9, _ e - (até 64)", ErrInvalid)
	case strings.TrimSpace(t.Subject) == "" || strings.TrimSpace(t.Text) == "":
		return fmt.Errorf("%w: subject e text são obrigatórios", ErrInvalid)
	case utf8.RuneCountInString(t.Subject) > MaxSubject:
		return fmt.Errorf("%w: subject passa de %d caracteres", ErrInvalid, MaxSubject)
	case len(t.Text) > MaxBody || len(t.HTML) > MaxBody:
		return fmt.Errorf("%w: text/html passam de %d bytes", ErrInvalid, MaxBody)
	}
	if _, err := parse(t); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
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
	if data == nil {
		data = map[string]any{}
	}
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
		return buf.String(), nil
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
	}
	return r, nil
}
