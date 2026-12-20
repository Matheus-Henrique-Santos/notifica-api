package whatsapp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

const token = "EAAG-segredo-do-cliente"

func fakeGraph(t *testing.T, status int, body string, seen *map[string]any) *Cloud {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v23.0/1234567890/messages" || r.Method != http.MethodPost {
			t.Errorf("rota inesperada %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		if seen != nil {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, seen)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c, err := NewCloud(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var cred = Credentials{PhoneNumberID: "1234567890", AccessToken: token}

var lembrete = Message{To: "+55 (11) 98765-4321", Template: "lembrete_revisao", Language: "pt_BR", Params: []string{"Ana", "24/05 às 09:00"}}

func TestSendTemplateOK(t *testing.T) {
	var seen map[string]any
	c := fakeGraph(t, 200, `{"messaging_product":"whatsapp","contacts":[{"wa_id":"5511987654321"}],"messages":[{"id":"wamid.ABC"}]}`, &seen)
	id, err := c.Send(context.Background(), cred, lembrete)
	if err != nil || id != "wamid.ABC" {
		t.Fatalf("Send = %q, %v", id, err)
	}
	// json.Marshal de map ordena as chaves.
	want := `{"messaging_product":"whatsapp","recipient_type":"individual","template":{"components":[{"parameters":[{"text":"Ana","type":"text"},{"text":"24/05 às 09:00","type":"text"}],"type":"body"}],"language":{"code":"pt_BR"},"name":"lembrete_revisao"},"to":"5511987654321","type":"template"}`
	got, _ := json.Marshal(seen)
	if string(got) != want {
		t.Fatalf("corpo enviado:\n%s\nesperado:\n%s", got, want)
	}
}

func TestSendClassifiesErrors(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		permanent bool
	}{
		{"número sem WhatsApp (131026) é definitivo", 400, `{"error":{"message":"Message undeliverable","type":"OAuthException","code":131026}}`, true},
		{"template inexistente (132001) é definitivo", 404, `{"error":{"message":"Template name does not exist in the translation","code":132001}}`, true},
		{"token inválido (190) é definitivo", 401, `{"error":{"message":"Invalid OAuth access token","code":190}}`, true},
		{"HTTP 429 tenta de novo", 429, `{"error":{"message":"Too many requests","code":130429}}`, false},
		{"limite de taxa com HTTP 400 tenta de novo", 400, `{"error":{"message":"Rate limit hit","code":80007}}`, false},
		{"5xx sem corpo tenta de novo", 503, ``, false},
		{"2xx sem id não repete (a Meta já aceitou)", 200, `{"messages":[]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fakeGraph(t, tc.status, tc.body, nil)
			_, err := c.Send(context.Background(), cred, lembrete)
			if err == nil {
				t.Fatal("esperava erro")
			}
			if IsPermanent(err) != tc.permanent {
				t.Fatalf("IsPermanent = %v, esperado %v (%v)", IsPermanent(err), tc.permanent, err)
			}
		})
	}
}

func TestTokenNeverInErrors(t *testing.T) {
	c := fakeGraph(t, 400, `{"error":{"message":"bad token `+token+`","code":190}}`, nil)
	_, err := c.Send(context.Background(), cred, lembrete)
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("erro expõe o token: %v", err)
	}
	// Rede fora do ar: erro temporário e sem o token.
	down, _ := NewCloud("http://127.0.0.1:1", "")
	_, err = down.Send(context.Background(), cred, lembrete)
	if err == nil || IsPermanent(err) || strings.Contains(err.Error(), token) {
		t.Fatalf("falha de rede: %v", err)
	}
}

func TestValidationIsPermanentWithoutCallingMeta(t *testing.T) {
	c, _ := NewCloud("http://127.0.0.1:1", "")
	for _, m := range []Message{
		{To: "+5511987654321", Template: "Lembrete", Language: "pt_BR"},
		{To: "+5511987654321", Template: "lembrete", Language: "portugues"},
		{To: "11987654321", Template: "lembrete", Language: "pt_BR"},
		{To: "+5511987654321", Template: "lembrete", Language: "pt_BR", Params: []string{"linha\nquebrada"}},
		{To: "+5511987654321", Template: "lembrete", Language: "pt_BR", Params: []string{" "}},
	} {
		if _, err := c.Send(context.Background(), cred, m); !IsPermanent(err) {
			t.Errorf("%+v: esperava erro definitivo, veio %v", m, err)
		}
	}
	if _, err := c.Send(context.Background(), Credentials{}, lembrete); !IsPermanent(err) {
		t.Errorf("sem credenciais: %v", err)
	}
	if _, err := NewCloud("", "23.0"); err == nil {
		t.Error("versão sem v deveria falhar")
	}
}

func TestNormalizePhone(t *testing.T) {
	ok := map[string]string{
		"+5511987654321":      "+5511987654321",
		"+55 (11) 98765-4321": "+5511987654321",
		"+55 92 3234-5678":    "+559232345678",
		"+14155552671":        "+14155552671",
		"+351 912 345 678":    "+351912345678",
	}
	for in, want := range ok {
		if got, err := NormalizePhone(in); err != nil || got != want {
			t.Errorf("NormalizePhone(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "11987654321", "+55 01 98765-4321", "+55 10 98765-4321", "+55 11 88765-4321", "+55 11 9876-543", "+55 11 68765432", "+0123456789", "+55119876543210", "+55 11 9876a-4321"} {
		if got, err := NormalizePhone(in); err == nil {
			t.Errorf("NormalizePhone(%q) aceitou %q", in, got)
		}
	}
}

func TestSealer(t *testing.T) {
	s, err := NewSealer("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.Seal(token, "cliente-a")
	b, _ := s.Seal(token, "cliente-a")
	if a == b || strings.Contains(a, token) {
		t.Fatalf("Seal deveria usar nonce novo e esconder o token: %q %q", a, b)
	}
	if got, err := s.Open(a, "cliente-a"); err != nil || got != token {
		t.Fatalf("Open = %q, %v", got, err)
	}
	if _, err := s.Open(a, "cliente-b"); err == nil {
		t.Fatal("token de outro cliente abriu")
	}
	adulterado := a[:len(a)-4] + "AAAA"
	if _, err := s.Open(adulterado, "cliente-a"); err == nil {
		t.Fatal("texto adulterado abriu")
	}
	outra, _ := NewSealer("ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=")
	if _, err := outra.Open(a, "cliente-a"); err == nil {
		t.Fatal("abriu com outra chave")
	}
	if _, err := NewSealer("curta"); err == nil {
		t.Fatal("chave curta aceita")
	}
}

// Um erro cortado no meio de um caractere não poderia ser gravado no banco.
func TestErroLongoContinuaUTF8(t *testing.T) {
	for n := 295; n <= 302; n++ {
		c := fakeGraph(t, 400, `{"error":{"message":"`+strings.Repeat("a", n)+`ção inválida","code":100}}`, nil)
		if _, err := c.Send(context.Background(), cred, lembrete); err == nil || !utf8.ValidString(err.Error()) {
			t.Fatalf("n=%d: %q", n, err)
		}
	}
}
