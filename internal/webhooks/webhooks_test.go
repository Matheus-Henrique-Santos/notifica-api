package webhooks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// Vetor calculado fora do Go (Python hmac) para travar o formato do cabeçalho.
func TestSignVetorConhecido(t *testing.T) {
	got := Sign("whsec_teste", time.Unix(1700000000, 0), []byte(`{"id":"evt_1"}`))
	want := "t=1700000000,v1=31990b21db6e691e9d06119b035ae03281fc33a6ed6d5da88dd09b6b93d6859e"
	if got != want {
		t.Fatalf("Sign = %s, quer %s", got, want)
	}
}

func TestVerify(t *testing.T) {
	agora := time.Unix(1700000000, 0)
	corpo := []byte(`{"type":"message.sent"}`)
	h := Sign("whsec_a", agora, corpo)

	if err := Verify("whsec_a", h, corpo, agora.Add(time.Minute), Tolerance); err != nil {
		t.Fatalf("assinatura válida recusada: %v", err)
	}
	if err := Verify("whsec_b", h, corpo, agora, Tolerance); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("segredo errado = %v", err)
	}
	if err := Verify("whsec_a", h, []byte(`{"type":"message.failed"}`), agora, Tolerance); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("corpo adulterado = %v", err)
	}
	if err := Verify("whsec_a", h, corpo, agora.Add(6*time.Minute), Tolerance); !errors.Is(err, ErrExpired) {
		t.Fatalf("replay antigo = %v", err)
	}
	if err := Verify("whsec_a", "v1=abc", corpo, agora, Tolerance); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("sem t = %v", err)
	}
	// Rotação: aceita se qualquer v1 bater.
	if err := Verify("whsec_a", h+",v1=00", corpo, agora, Tolerance); err != nil {
		t.Fatalf("v1 extra = %v", err)
	}
}

func TestNewSecret(t *testing.T) {
	a, _ := NewSecret()
	b, _ := NewSecret()
	if !strings.HasPrefix(a, "whsec_") || len(a) < 40 || a == b {
		t.Fatalf("segredos %q %q", a, b)
	}
}

func TestIsPublic(t *testing.T) {
	casos := map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.9": false, "192.168.0.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false,
		"fd00::1": false, "fe80::1": false, "::ffff:127.0.0.1": false, "64:ff9b::a00:1": false,
		"224.0.0.1": false, "255.255.255.255": false,
	}
	for ip, want := range casos {
		if got := IsPublic(netip.MustParseAddr(ip)); got != want {
			t.Errorf("IsPublic(%s) = %v", ip, got)
		}
	}
}

func TestValidateURL(t *testing.T) {
	ctx := context.Background()
	dns := func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "torque.exemplo.com":
			return []netip.Addr{netip.MustParseAddr("203.0.114.10")}, nil
		case "interno.exemplo.com":
			return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.5")}, nil
		}
		return nil, errors.New("NXDOMAIN")
	}
	ok := []string{"https://torque.exemplo.com/webhooks/notifica", "https://8.8.8.8/hook"}
	for _, u := range ok {
		if err := ValidateURL(ctx, u, false, dns); err != nil {
			t.Errorf("%s recusada: %v", u, err)
		}
	}
	ruins := []string{
		"http://torque.exemplo.com/x",    // sem TLS em produção
		"https://interno.exemplo.com/x",  // um dos IPs é privado
		"https://127.0.0.1/x",            // IP literal
		"https://[::1]/x",                // IPv6 literal
		"https://localhost/x",            // nome local
		"https://169.254.169.254/latest", // metadados de nuvem
		"https://user:senha@torque.exemplo.com/x",
		"https://naoexiste.exemplo.com/x",
		"ftp://torque.exemplo.com/x",
		"torque.exemplo.com/x",
	}
	for _, u := range ruins {
		if err := ValidateURL(ctx, u, false, dns); err == nil {
			t.Errorf("%s aceita em produção", u)
		}
	}
	// Desenvolvimento: receptor local liberado.
	if err := ValidateURL(ctx, "http://localhost:9000/hook", true, dns); err != nil {
		t.Fatalf("dev recusou localhost: %v", err)
	}
	if err := ValidateURL(ctx, "ftp://localhost/x", true, dns); err == nil {
		t.Fatal("dev aceitou ftp")
	}
}

// O cliente de produção recusa conectar num IP privado mesmo que a URL tenha
// passado na inscrição (ex.: DNS que passou a responder 127.0.0.1).
func TestClienteRecusaConexaoPrivada(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()

	_, err := NewHTTPClient(false, 2*time.Second).Post(srv.URL, "application/json", strings.NewReader("{}"))
	if !errors.Is(err, ErrPrivateAddress) {
		t.Fatalf("produção conectou em %s: %v", srv.URL, err)
	}
	resp, err := NewHTTPClient(true, 2*time.Second).Post(srv.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("dev: %v", err)
	}
	resp.Body.Close()
}

func TestClienteNaoSegueRedirecionamento(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
	}))
	defer srv.Close()
	resp, err := NewHTTPClient(true, 2*time.Second).Post(srv.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("seguiu o redirecionamento: %d", resp.StatusCode)
	}
}
