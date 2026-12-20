package mailer

import (
	"bufio"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func TestBuildMultipart(t *testing.T) {
	raw, err := Build(Email{
		From:    "Torque <nao-responda@torque.test>",
		To:      "ana@exemplo.com",
		Subject: "Revisão amanhã",
		Text:    "Olá, Ana",
		HTML:    "<p>Olá, <b>Ana</b></p>",
	}, time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	m, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	dec := new(mime.WordDecoder)
	if s, _ := dec.DecodeHeader(m.Header.Get("Subject")); s != "Revisão amanhã" {
		t.Fatalf("assunto %q", s)
	}
	mt, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/alternative" {
		t.Fatalf("content-type %q %v", mt, err)
	}
	mr := multipart.NewReader(m.Body, params["boundary"])
	var tipos, corpos []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(p) // NextPart decodifica quoted-printable
		tipos = append(tipos, p.Header.Get("Content-Type"))
		corpos = append(corpos, string(b))
	}
	if len(tipos) != 2 || !strings.HasPrefix(tipos[0], "text/plain") || !strings.HasPrefix(tipos[1], "text/html") {
		t.Fatalf("partes: %v", tipos)
	}
	if corpos[0] != "Olá, Ana" || corpos[1] != "<p>Olá, <b>Ana</b></p>" {
		t.Fatalf("corpos: %q", corpos)
	}
}

func TestBuildSoTextoESemInjecaoDeCabecalho(t *testing.T) {
	raw, err := Build(Email{From: "a@b.test", To: "c@d.test", Subject: "Oi\r\nBcc: x@y.test", Text: "corpo"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if m.Header.Get("Bcc") != "" {
		t.Fatal("cabeçalho injetado pelo assunto")
	}
	if !strings.HasPrefix(m.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("content-type %q", m.Header.Get("Content-Type"))
	}
}

func TestBuildRecusaEnderecoInvalido(t *testing.T) {
	if _, err := Build(Email{From: "a@b.test", To: "não é e-mail", Subject: "x", Text: "y"}, time.Now()); err == nil {
		t.Fatal("aceitou destinatário inválido")
	}
}

func TestBuildListUnsubscribeUmClique(t *testing.T) {
	link := "https://notifica.exemplo.com/v1/unsubscribe/abc.DEF-1_2"
	raw, err := Build(Email{From: "a@b.test", To: "c@d.test", Subject: "x", Text: "y", Unsubscribe: link}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Header.Get("List-Unsubscribe"); got != "<"+link+">" {
		t.Fatalf("List-Unsubscribe = %q", got)
	}
	if got := m.Header.Get("List-Unsubscribe-Post"); got != "List-Unsubscribe=One-Click" {
		t.Fatalf("List-Unsubscribe-Post = %q", got)
	}
}

func TestBuildSemListUnsubscribeQuandoLinkAusenteOuInvalido(t *testing.T) {
	for _, link := range []string{
		"",
		"javascript:alert(1)",
		"/v1/unsubscribe/relativo",
		"https://x.test/a\r\nBcc: z@y.test",
		"https://x.test/a>, <mailto:z@y.test",
	} {
		raw, err := Build(Email{From: "a@b.test", To: "c@d.test", Subject: "x", Text: "y", Unsubscribe: link}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		m, err := mail.ReadMessage(strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if m.Header.Get("List-Unsubscribe") != "" || m.Header.Get("List-Unsubscribe-Post") != "" || m.Header.Get("Bcc") != "" {
			t.Fatalf("link %q gerou cabeçalho: %v", link, m.Header)
		}
	}
}

// servidorSMTP aceita uma conexão e responde 250 ao corpo depois de `demora`;
// em seguida fecha, sem responder ao QUIT. Devolve a porta e o total de aceites.
func servidorSMTP(t *testing.T, demora time.Duration) (int, chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	aceitos := make(chan struct{}, 8)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		diz := func(s string) { _, _ = io.WriteString(conn, s+"\r\n") }
		diz("220 teste")
		for {
			linha, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if !strings.HasPrefix(linha, "DATA") {
				diz("250 ok")
				continue
			}
			diz("354 manda")
			for linha != ".\r\n" {
				if linha, err = r.ReadString('\n'); err != nil {
					return
				}
			}
			time.Sleep(demora)
			diz("250 na fila")
			aceitos <- struct{}{}
			return
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, aceitos
}

// Depois do 250 o e-mail já saiu: devolver erro faria a fila mandá-lo de novo.
func TestAceitoPeloServidorNaoViraErro(t *testing.T) {
	e := Email{From: "a@b.test", To: "c@d.test", Subject: "Oi", Text: "corpo"}
	for nome, demora := range map[string]time.Duration{
		"conexão fechada antes do QUIT":       0,
		"resposta mais lenta que o da sessão": 400 * time.Millisecond,
	} {
		t.Run(nome, func(t *testing.T) {
			porta, aceitos := servidorSMTP(t, demora)
			s := SMTP{Host: "127.0.0.1", Port: porta, Timeout: 200 * time.Millisecond, AcceptTimeout: 5 * time.Second}
			if err := s.Send(context.Background(), e); err != nil {
				t.Fatalf("aceito pelo servidor, mas Send devolveu %v", err)
			}
			if len(aceitos) != 1 {
				t.Fatalf("aceitos = %d", len(aceitos))
			}
		})
	}
}

func TestSemRespostaAoCorpoEErro(t *testing.T) {
	porta, _ := servidorSMTP(t, time.Second)
	s := SMTP{Host: "127.0.0.1", Port: porta, Timeout: time.Second, AcceptTimeout: 50 * time.Millisecond}
	if err := s.Send(context.Background(), Email{From: "a@b.test", To: "c@d.test", Subject: "Oi", Text: "corpo"}); err == nil {
		t.Fatal("sem o 250 não há garantia de envio: esperava erro")
	}
}
