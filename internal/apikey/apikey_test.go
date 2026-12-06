package apikey

import (
	"bytes"
	"strings"
	"testing"
)

func TestGenerateProduzChaveValidaEUnica(t *testing.T) {
	vistas := map[string]bool{}
	for range 100 {
		k, err := Generate()
		if err != nil {
			t.Fatal(err)
		}
		if err := Validate(k); err != nil {
			t.Fatalf("chave gerada inválida %q: %v", k, err)
		}
		if vistas[k] {
			t.Fatalf("chave repetida: %q", k)
		}
		vistas[k] = true
	}
}

func TestValidate(t *testing.T) {
	casos := map[string]bool{
		"nt_dev_matheus_123":             true,
		"nt_AbC-123_xyz789":              true,
		"nt_curta":                       false,
		"ag_dev_matheus_123":             false,
		"nt_com espaco_123456":           false,
		"nt_acentuação123456":            false,
		"nt_" + strings.Repeat("a", 200): false,
		"":                               false,
	}
	for k, esperado := range casos {
		if got := Validate(k) == nil; got != esperado {
			t.Errorf("Validate(%q) válido=%v, esperado %v", k, got, esperado)
		}
	}
}

func TestHashDeterministicoE32Bytes(t *testing.T) {
	a, b := Hash("nt_dev_matheus_123"), Hash("nt_dev_matheus_123")
	if !bytes.Equal(a, b) || len(a) != 32 {
		t.Fatalf("hash inesperado: %x / %x", a, b)
	}
	if bytes.Equal(a, Hash("nt_dev_matheus_124")) {
		t.Fatal("chaves diferentes com o mesmo hash")
	}
}

func TestFromAuthorization(t *testing.T) {
	casos := []struct {
		header string
		chave  string
		ok     bool
	}{
		{"Bearer nt_dev_matheus_123", "nt_dev_matheus_123", true},
		{"bearer   nt_dev_matheus_123  ", "nt_dev_matheus_123", true},
		{"Basic nt_dev_matheus_123", "", false},
		{"nt_dev_matheus_123", "", false},
		{"Bearer ", "", false},
		{"Bearer lg_dev_matheus_123", "", false},
	}
	for _, c := range casos {
		k, err := FromAuthorization(c.header)
		if (err == nil) != c.ok || k != c.chave {
			t.Errorf("FromAuthorization(%q) = %q, %v", c.header, k, err)
		}
	}
}

func TestDisplayNaoExpoeAChave(t *testing.T) {
	if d := Display("nt_dev_matheus_123"); d != "nt_dev_mathe" {
		t.Fatalf("Display = %q", d)
	}
}
