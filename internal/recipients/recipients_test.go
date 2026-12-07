package recipients

import (
	"testing"
	"time"
)

func clock(t *testing.T, s string) Clock {
	t.Helper()
	c, err := ParseClock(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNextAllowedJanelaQueCruzaMeiaNoite(t *testing.T) {
	sp, _ := time.LoadLocation("America/Sao_Paulo")
	q := &QuietHours{Start: clock(t, "22:00"), End: clock(t, "07:00")}
	casos := []struct{ em, esperado string }{
		{"2026-12-07T23:00:00-03:00", "2026-12-08T07:00:00-03:00"}, // depois do início → amanhã 07:00
		{"2026-12-08T03:15:00-03:00", "2026-12-08T07:00:00-03:00"}, // madrugada → hoje 07:00
		{"2026-12-08T07:00:00-03:00", "2026-12-08T07:00:00-03:00"}, // fim da janela já é permitido
		{"2026-12-08T21:59:00-03:00", "2026-12-08T21:59:00-03:00"}, // antes do início
		{"2026-12-31T22:30:00-03:00", "2027-01-01T07:00:00-03:00"}, // virada de ano
	}
	for _, c := range casos {
		em, _ := time.Parse(time.RFC3339, c.em)
		esperado, _ := time.Parse(time.RFC3339, c.esperado)
		if got := NextAllowed(em, sp, q); !got.Equal(esperado) {
			t.Errorf("%s → %s, esperado %s", c.em, got.In(sp), c.esperado)
		}
	}
}

func TestNextAllowedUsaOFusoDoDestinatario(t *testing.T) {
	sp, _ := time.LoadLocation("America/Sao_Paulo")
	manaus, _ := time.LoadLocation("America/Manaus")
	q := &QuietHours{Start: clock(t, "22:00"), End: clock(t, "07:00")}
	// 01:30Z = 22:30 em SP (silêncio) e 21:30 em Manaus (liberado).
	em := time.Date(2026, 12, 8, 1, 30, 0, 0, time.UTC)
	if got := NextAllowed(em, manaus, q); !got.Equal(em) {
		t.Fatalf("Manaus deveria enviar já: %s", got)
	}
	if got := NextAllowed(em, sp, q); !got.Equal(time.Date(2026, 12, 8, 7, 0, 0, 0, sp)) {
		t.Fatalf("SP: %s", got)
	}
	// Em Manaus o fim da janela é 07:00 local = 11:00Z.
	tarde := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC) // 23:00 Manaus
	if got := NextAllowed(tarde, manaus, q); !got.Equal(time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("Manaus: %s", got.UTC())
	}
}

func TestNextAllowedJanelaNoMesmoDiaEVazia(t *testing.T) {
	sp, _ := time.LoadLocation("America/Sao_Paulo")
	almoco := &QuietHours{Start: clock(t, "12:00"), End: clock(t, "13:30")}
	em := time.Date(2026, 12, 8, 12, 10, 0, 0, sp)
	if got := NextAllowed(em, sp, almoco); !got.Equal(time.Date(2026, 12, 8, 13, 30, 0, 0, sp)) {
		t.Fatalf("almoço: %s", got)
	}
	if got := NextAllowed(em, sp, &QuietHours{Start: 600, End: 600}); !got.Equal(em) {
		t.Fatal("janela vazia silenciou")
	}
	if got := NextAllowed(em, sp, nil); !got.Equal(em) {
		t.Fatal("sem janela silenciou")
	}
}

func TestNormalize(t *testing.T) {
	r, err := Normalize(Recipient{ExternalID: "cliente-42", Email: "ana@exemplo.com", Phone: "+5511987654321"})
	if err != nil || r.Timezone != DefaultTimezone {
		t.Fatalf("%+v %v", r, err)
	}
	ruins := []Recipient{
		{ExternalID: ""},
		{ExternalID: "a/b"},
		{ExternalID: "x", Email: "Ana <ana@exemplo.com>"},
		{ExternalID: "x", Phone: "11987654321"},
		{ExternalID: "x", Timezone: "America/Atlantida"},
		{ExternalID: "x", Timezone: "Local"},
	}
	for _, r := range ruins {
		if _, err := Normalize(r); err == nil {
			t.Errorf("aceitou %+v", r)
		}
	}
	if _, err := ParseClock("25:00"); err == nil {
		t.Fatal("aceitou 25:00")
	}
}
