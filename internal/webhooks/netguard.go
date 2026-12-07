package webhooks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrPrivateAddress indica destino em rede interna (proteção contra SSRF).
var ErrPrivateAddress = errors.New("webhooks: destino em endereço privado ou reservado")

// MaxURL é o tamanho máximo da URL de um webhook.
const MaxURL = 2048

// Faixas reservadas que netip não classifica sozinho.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 pode apontar para IPv4 interno
	netip.MustParsePrefix("2001:db8::/32"),
}

// IsPublic diz se o IP é roteável na internet (nem loopback, privado, link-local,
// multicast, metadados de nuvem 169.254.169.254 nem faixas reservadas).
func IsPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Resolver resolve o host da URL (net.DefaultResolver.LookupNetIP em produção).
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

// DefaultResolver usa o DNS do sistema.
func DefaultResolver(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// ValidateURL confere a URL na inscrição. Com allowPrivate=false (produção):
// só https e todo IP resolvido precisa ser público. Com allowPrivate=true
// (desenvolvimento): aceita http e localhost, para testar com um receptor local.
// A checagem definitiva é na conexão (NewHTTPClient), que também barra DNS que
// muda de resposta depois da inscrição.
func ValidateURL(ctx context.Context, raw string, allowPrivate bool, resolve Resolver) error {
	if len(raw) > MaxURL {
		return fmt.Errorf("url acima de %d caracteres", MaxURL)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return errors.New("url inválida (ex.: https://torque.exemplo.com/webhooks/notifica)")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && allowPrivate:
	default:
		return errors.New("url deve usar https")
	}
	if u.User != nil {
		return errors.New("url não pode conter usuário/senha")
	}
	if u.Fragment != "" {
		return errors.New("url não pode conter fragmento (#)")
	}
	if allowPrivate {
		return nil
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if !IsPublic(ip) {
			return ErrPrivateAddress
		}
		return nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return ErrPrivateAddress
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := resolve(ctx, host)
	if err != nil || len(addrs) == 0 {
		return fmt.Errorf("não foi possível resolver %s", host)
	}
	for _, a := range addrs {
		if !IsPublic(a) {
			return ErrPrivateAddress
		}
	}
	return nil
}

// NewHTTPClient monta o cliente das entregas: sem proxy, sem seguir
// redirecionamento e, com allowPrivate=false, recusando conectar em IP não
// público. A checagem roda no Control do dialer, ou seja, no IP efetivamente
// conectado (inclusive cada IP tentado), o que fecha o DNS rebinding.
func NewHTTPClient(allowPrivate bool, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	if !allowPrivate {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !IsPublic(ap.Addr()) {
				return ErrPrivateAddress
			}
			return nil
		}
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: timeout,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
