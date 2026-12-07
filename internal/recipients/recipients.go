// Package recipients guarda os destinatários de cada cliente (contatos, fuso) e
// as preferências deles: canais ligados/desligados e horário de silêncio.
package recipients

import (
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // fusos IANA embutidos: não depende do sistema da imagem
)

// DefaultTimezone é o fuso de quem não informou outro.
const DefaultTimezone = "America/Sao_Paulo"

// Canais com preferência.
const (
	ChannelEmail    = "email"
	ChannelWhatsApp = "whatsapp"
	ChannelPush     = "push"
)

// ErrNotFound indica destinatário inexistente (ou de outro cliente).
var ErrNotFound = errors.New("recipients: não encontrado")

var (
	externalIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)
	phoneRe      = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
)

// Recipient é um destinatário identificado pelo id que o sistema cliente já usa.
type Recipient struct {
	ExternalID string
	Email      string
	Phone      string // E.164, ex.: +5511987654321
	Timezone   string
	Channels   Channels
	Quiet      *QuietHours
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Channels diz quais canais o destinatário aceita.
// PreferencesPatch é uma alteração parcial de preferências: campo nil fica como está no banco.
// SetQuiet com Quiet nil desliga a janela de silêncio.
type PreferencesPatch struct {
	Email, WhatsApp, Push *bool
	SetQuiet              bool
	Quiet                 *QuietHours
}

type Channels struct {
	Email    bool `json:"email"`
	WhatsApp bool `json:"whatsapp"`
	Push     bool `json:"push"`
}

// AllOn é o padrão de um destinatário novo.
var AllOn = Channels{Email: true, WhatsApp: true, Push: true}

// Enabled diz se o canal está ligado.
func (c Channels) Enabled(channel string) bool {
	switch channel {
	case ChannelEmail:
		return c.Email
	case ChannelWhatsApp:
		return c.WhatsApp
	case ChannelPush:
		return c.Push
	}
	return false
}

// Location devolve o fuso do destinatário (o padrão se vazio).
func (r Recipient) Location() *time.Location {
	loc, err := time.LoadLocation(r.Timezone)
	if err != nil || r.Timezone == "" {
		loc, _ = time.LoadLocation(DefaultTimezone)
	}
	return loc
}

// ValidExternalID confere o id usado na URL.
func ValidExternalID(id string) bool { return externalIDRe.MatchString(id) }

// Normalize valida e normaliza contatos e fuso.
func Normalize(r Recipient) (Recipient, error) {
	if !ValidExternalID(r.ExternalID) {
		return r, errors.New("external_id: de 1 a 128 caracteres (letras, números e . _ : @ -)")
	}
	r.Email = strings.TrimSpace(r.Email)
	if r.Email != "" {
		a, err := mail.ParseAddress(r.Email)
		if err != nil || strings.ContainsAny(a.Address, "\r\n") || a.Address != r.Email {
			return r, errors.New("email inválido (informe só o endereço, ex.: ana@exemplo.com)")
		}
	}
	r.Phone = strings.TrimSpace(r.Phone)
	if r.Phone != "" && !phoneRe.MatchString(r.Phone) {
		return r, errors.New("phone deve estar no formato E.164, ex.: +5511987654321")
	}
	if r.Timezone == "" {
		r.Timezone = DefaultTimezone
	}
	if _, err := time.LoadLocation(r.Timezone); err != nil || r.Timezone == "Local" {
		return r, fmt.Errorf("timezone desconhecido %q (use um nome IANA, ex.: America/Manaus)", r.Timezone)
	}
	return r, nil
}

// QuietHours é a janela diária sem envio, no fuso do destinatário. Start > End
// cruza a meia-noite (ex.: 22:00–07:00).
type QuietHours struct {
	Start Clock
	End   Clock
}

// Clock é um horário do dia em minutos desde 00:00.
type Clock int

// ParseClock lê "HH:MM".
func ParseClock(s string) (Clock, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("horário inválido %q (use HH:MM)", s)
	}
	return Clock(t.Hour()*60 + t.Minute()), nil
}

func (c Clock) String() string { return fmt.Sprintf("%02d:%02d", int(c)/60, int(c)%60) }

// NextAllowed devolve t se estiver fora da janela de silêncio; senão, o fim da
// janela (no fuso loc). Janela com início = fim não silencia nada.
func NextAllowed(t time.Time, loc *time.Location, q *QuietHours) time.Time {
	if q == nil || q.Start == q.End {
		return t
	}
	local := t.In(loc)
	now := Clock(local.Hour()*60 + local.Minute())
	y, m, d := local.Date()
	fim := func(dias int) time.Time {
		return time.Date(y, m, d+dias, int(q.End)/60, int(q.End)%60, 0, 0, loc)
	}
	if q.Start < q.End {
		if now >= q.Start && now < q.End {
			return fim(0)
		}
		return t
	}
	switch { // cruza a meia-noite
	case now >= q.Start:
		return fim(1)
	case now < q.End:
		return fim(0)
	}
	return t
}
