package optout

import (
	"errors"
	"strings"
	"testing"
)

func TestTokenIdaEVolta(t *testing.T) {
	s := NewSigner("segredo-de-teste")
	alvo := Target{ClientID: "c1", ExternalID: "cliente-42", Channel: "email"}
	got, err := s.Verify(s.Token(alvo))
	if err != nil || got != alvo {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestTokenAdulteradoOuDeOutroSegredo(t *testing.T) {
	s := NewSigner("segredo-de-teste")
	tok := s.Token(Target{ClientID: "c1", ExternalID: "cliente-42", Channel: "email"})
	payload, sig, _ := strings.Cut(tok, ".")
	outro := s.Token(Target{ClientID: "c2", ExternalID: "cliente-42", Channel: "email"})
	outroPayload, _, _ := strings.Cut(outro, ".")
	ruins := []string{
		"", "abc", tok + "x", outroPayload + "." + sig, payload + "." + sig[:len(sig)-2],
		NewSigner("outro-segredo").Token(Target{ClientID: "c1", ExternalID: "cliente-42", Channel: "email"}),
	}
	for _, r := range ruins {
		if _, err := s.Verify(r); !errors.Is(err, ErrInvalid) {
			t.Errorf("aceitou %q", r)
		}
	}
}
