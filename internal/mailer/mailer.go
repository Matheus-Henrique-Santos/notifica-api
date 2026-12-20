// Package mailer monta e envia e-mails por SMTP usando só a biblioteca padrão.
package mailer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

// Email é uma mensagem pronta (texto obrigatório; HTML opcional).
type Email struct {
	From    string
	To      string
	Subject string
	Text    string
	HTML    string
	// Unsubscribe é o link de descadastro de um clique (RFC 8058). Vazio = sem
	// os cabeçalhos List-Unsubscribe/List-Unsubscribe-Post.
	Unsubscribe string
}

// DefaultAcceptTimeout é o prazo padrão da resposta ao fim do corpo.
const DefaultAcceptTimeout = 60 * time.Second

const quitTimeout = 2 * time.Second

// Sender envia um e-mail.
type Sender interface {
	Send(ctx context.Context, e Email) error
}

// SMTP envia por um servidor SMTP. Com Username, exige STARTTLS antes de autenticar.
type SMTP struct {
	Host     string
	Port     int
	Username string
	Password string
	// Timeout cobre a conversa até o corpo ser enviado (padrão 30 s).
	Timeout time.Duration
	// AcceptTimeout é quanto esperar pela resposta ao fim do corpo (padrão 60 s).
	// É maior de propósito: nessa hora o servidor passa antivírus e antispam, e
	// desistir antes da resposta faz a fila reenviar um e-mail que pode ter saído.
	AcceptTimeout time.Duration
}

// Send entrega o e-mail (conexão por envio; a fila da fase C reaproveita).
func (s SMTP) Send(ctx context.Context, e Email) error {
	from, err := mail.ParseAddress(e.From)
	if err != nil {
		return fmt.Errorf("mailer: remetente inválido: %w", err)
	}
	to, err := mail.ParseAddress(e.To)
	if err != nil {
		return fmt.Errorf("mailer: destinatário inválido: %w", err)
	}
	msg, err := Build(e, time.Now())
	if err != nil {
		return err
	}
	timeout := s.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	accept := s.AcceptTimeout
	if accept == 0 {
		accept = DefaultAcceptTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addr := net.JoinHostPort(s.Host, fmt.Sprint(s.Port))
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("mailer: conectar em %s: %w", addr, err)
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("mailer: handshake: %w", err)
	}
	defer c.Close()
	if err := c.Hello("notifica-api"); err != nil {
		return err
	}
	if s.Username != "" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("mailer: servidor sem STARTTLS; credenciais não serão enviadas em texto puro")
		}
		if err := c.StartTLS(&tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("mailer: STARTTLS: %w", err)
		}
		if err := c.Auth(smtp.PlainAuth("", s.Username, s.Password, s.Host)); err != nil {
			return fmt.Errorf("mailer: autenticação: %w", err)
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return fmt.Errorf("mailer: MAIL FROM: %w", err)
	}
	if err := c.Rcpt(to.Address); err != nil {
		return fmt.Errorf("mailer: RCPT TO: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("mailer: DATA: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("mailer: corpo: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(accept))
	if err := w.Close(); err != nil {
		return fmt.Errorf("mailer: fim do DATA: %w", err)
	}
	// O servidor já aceitou a mensagem: um erro no QUIT (conexão fechada, demora)
	// não é falha de envio. Devolvê-lo faria a fila mandar o mesmo e-mail de novo.
	_ = conn.SetDeadline(time.Now().Add(quitTimeout))
	_ = c.Quit()
	return nil
}

// unsubscribeHeader aceita só URL http(s) absoluta e sem caracteres que
// quebrariam o cabeçalho (CR/LF, espaço, "<" e ">").
func unsubscribeHeader(raw string) (string, bool) {
	if raw == "" || strings.ContainsAny(raw, "\r\n\t <>") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", false
	}
	return raw, true
}

// Build gera a mensagem RFC 5322 (multipart/alternative quando há HTML).
func Build(e Email, now time.Time) ([]byte, error) {
	from, err := mail.ParseAddress(e.From)
	if err != nil {
		return nil, fmt.Errorf("mailer: remetente inválido: %w", err)
	}
	to, err := mail.ParseAddress(e.To)
	if err != nil {
		return nil, fmt.Errorf("mailer: destinatário inválido: %w", err)
	}
	subject := strings.Join(strings.Fields(e.Subject), " ")
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	domain := "notifica.local"
	if at := strings.LastIndex(from.Address, "@"); at >= 0 {
		domain = from.Address[at+1:]
	}

	var b bytes.Buffer
	h := func(k, v string) { fmt.Fprintf(&b, "%s: %s\r\n", k, v) }
	h("From", from.String())
	h("To", to.String())
	h("Subject", mime.QEncoding.Encode("utf-8", subject))
	h("Date", now.Format(time.RFC1123Z))
	h("Message-ID", fmt.Sprintf("<%s@%s>", hex.EncodeToString(id), domain))
	h("MIME-Version", "1.0")
	if u, ok := unsubscribeHeader(e.Unsubscribe); ok {
		// Gmail e Yahoo exigem os dois cabeçalhos de remetentes em volume; o
		// POST "List-Unsubscribe=One-Click" vai para o mesmo link, que desliga o canal.
		h("List-Unsubscribe", "<"+u+">")
		h("List-Unsubscribe-Post", "List-Unsubscribe=One-Click")
	}

	if e.HTML == "" {
		h("Content-Type", "text/plain; charset=utf-8")
		h("Content-Transfer-Encoding", "quoted-printable")
		b.WriteString("\r\n")
		if err := writeQP(&b, e.Text); err != nil {
			return nil, err
		}
		return b.Bytes(), nil
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h("Content-Type", "multipart/alternative; boundary="+mw.Boundary())
	b.WriteString("\r\n")
	for _, part := range []struct{ ct, content string }{
		{"text/plain; charset=utf-8", e.Text},
		{"text/html; charset=utf-8", e.HTML},
	} {
		pw, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part.ct},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		if err := writeQP(pw, part.content); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	b.Write(body.Bytes())
	return b.Bytes(), nil
}

type writer interface{ Write([]byte) (int, error) }

func writeQP(w writer, s string) error {
	qp := quotedprintable.NewWriter(w)
	if _, err := qp.Write([]byte(s)); err != nil {
		return err
	}
	return qp.Close()
}
