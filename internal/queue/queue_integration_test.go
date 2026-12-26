package queue

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/mailer"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/store"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
)

// fakeMail falha as primeiras N vezes por destinatário (-1 = sempre).
type fakeMail struct {
	mu     sync.Mutex
	falhas map[string]int
	sent   []mailer.Email
	tries  map[string]int
}

func (f *fakeMail) Send(_ context.Context, e mailer.Email) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tries[e.To]++
	if strings.HasPrefix(e.To, "latin1@") {
		return errors.New("550 Usu\xe1rio inexistente") // resposta em Latin-1
	}
	if n := f.falhas[e.To]; n < 0 || f.tries[e.To] <= n {
		return errors.New("421 servidor ocupado")
	}
	f.sent = append(f.sent, e)
	return nil
}

func (f *fakeMail) enviados(to string) []mailer.Email {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []mailer.Email
	for _, e := range f.sent {
		if e.To == to {
			out = append(out, e)
		}
	}
	return out
}

func novoBanco(t *testing.T) *store.Store {
	t.Helper()
	if testing.Short() {
		t.Skip("integração com Docker; rode sem -short")
	}
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:17-alpine",
		postgres.WithDatabase("notifica"), postgres.WithUsername("notifica"), postgres.WithPassword("notifica"),
		postgres.BasicWaitStrategies())
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureAgingIndex(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func iniciar(t *testing.T, s *store.Store, mail mailer.Sender, max int) *Queue {
	t.Helper()
	q, err := New(s, mail, "Torque <nao-responda@torque.test>", slog.New(slog.NewTextHandler(io.Discard, nil)),
		Options{MaxAttempts: max, RetryBase: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return q
}

func parar(t *testing.T, q *Queue) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := q.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

// esperar consulta a mensagem até ela sair de queued (ou o prazo vencer).
func esperar(t *testing.T, s *store.Store, clientID, id string) messages.Message {
	t.Helper()
	prazo := time.Now().Add(60 * time.Second)
	for {
		m, err := s.MessageByID(context.Background(), clientID, id)
		if err != nil {
			t.Fatal(err)
		}
		if m.Status != messages.StatusQueued || time.Now().After(prazo) {
			return m
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestFilaIntegracao(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	c, _, err := s.CreateClient(ctx, "Torque", []string{clients.ScopeAdmin})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SaveTemplate(ctx, c.ID, templates.Template{Name: "lembrete", Subject: "Revisão do {{.placa}}", Text: "Olá, {{.nome}}"}); err != nil {
		t.Fatal(err)
	}
	// Versão 2 depois do pedido: o worker deve usar a versão gravada na mensagem.
	pedido := func(to string) messages.Message {
		return messages.Message{ClientID: c.ID, Channel: "email", Recipient: to, Template: "lembrete", TemplateVersion: 1,
			Data: map[string]any{"placa": "ABC1D23", "nome": "Ana"}}
	}
	mail := &fakeMail{falhas: map[string]int{"instavel@exemplo.com": 2, "fora@exemplo.com": -1}, tries: map[string]int{}}

	q := iniciar(t, s, mail, DefaultMaxAttempts)

	t.Run("entrega → sent com a versão do template do pedido", func(t *testing.T) {
		m, criou, err := q.Enqueue(ctx, pedido("ana@exemplo.com"))
		if err != nil || !criou || m.Status != messages.StatusQueued {
			t.Fatalf("enqueue: %+v %v", m, err)
		}
		if _, _, err := s.SaveTemplate(ctx, c.ID, templates.Template{Name: "lembrete", Subject: "NOVO", Text: "novo"}); err != nil {
			t.Fatal(err)
		}
		m = esperar(t, s, c.ID, m.ID)
		if m.Status != messages.StatusSent || m.Attempts != 1 || m.SentAt == nil {
			t.Fatalf("mensagem: %+v", m)
		}
		if e := mail.enviados("ana@exemplo.com"); len(e) != 1 || e[0].Subject != "Revisão do ABC1D23" || e[0].Text != "Olá, Ana" {
			t.Fatalf("e-mail: %+v", e)
		}
	})

	t.Run("SMTP falha 2x e depois aceita → sent com attempts=3", func(t *testing.T) {
		m, _, err := q.Enqueue(ctx, pedido("instavel@exemplo.com"))
		if err != nil {
			t.Fatal(err)
		}
		m = esperar(t, s, c.ID, m.ID)
		if m.Status != messages.StatusSent || m.Attempts != 3 || len(mail.enviados("instavel@exemplo.com")) != 1 {
			t.Fatalf("mensagem: %+v", m)
		}
	})

	t.Run("erro fora do UTF-8 → failed com o motivo, não queued para sempre", func(t *testing.T) {
		m, _, err := q.Enqueue(ctx, pedido("latin1@exemplo.com"))
		if err != nil {
			t.Fatal(err)
		}
		m = esperar(t, s, c.ID, m.ID)
		if m.Status != messages.StatusFailed || m.Error != "550 Usu?rio inexistente" {
			t.Fatalf("mensagem: %+v", m)
		}
	})

	t.Run("dedupe concorrente → 1 mensagem e 1 job", func(t *testing.T) {
		const n = 12
		ids := make(chan string, n)
		criados := make(chan bool, n)
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				p := pedido("dedupe@exemplo.com")
				p.DedupeKey = "os-42-lembrete"
				m, criou, err := q.Enqueue(ctx, p)
				if err != nil {
					t.Error(err)
					return
				}
				ids <- m.ID
				criados <- criou
			}()
		}
		wg.Wait()
		close(ids)
		close(criados)
		unicos := map[string]bool{}
		for id := range ids {
			unicos[id] = true
		}
		novos := 0
		for c := range criados {
			if c {
				novos++
			}
		}
		if len(unicos) != 1 || novos != 1 {
			t.Fatalf("ids distintos=%d criados=%d", len(unicos), novos)
		}
		var id string
		for k := range unicos {
			id = k
		}
		var jobs int
		if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE args->>'message_id' = $1`, id).Scan(&jobs); err != nil || jobs != 1 {
			t.Fatalf("jobs = %d (%v)", jobs, err)
		}
		if m := esperar(t, s, c.ID, id); m.Status != messages.StatusSent || len(mail.enviados("dedupe@exemplo.com")) != 1 {
			t.Fatalf("dedupe enviou %d vezes: %+v", len(mail.enviados("dedupe@exemplo.com")), m)
		}
	})

	t.Run("descadastro depois do pedido → suppressed sem envio", func(t *testing.T) {
		if _, _, err := s.UpsertRecipient(ctx, c.ID, recipients.Recipient{ExternalID: "cliente-optout", Email: "optout@exemplo.com"}); err != nil {
			t.Fatal(err)
		}
		quando := time.Now().Add(time.Hour).UTC()
		p := pedido("optout@exemplo.com")
		p.RecipientID, p.SendAt = "cliente-optout", &quando
		m, _, err := q.Enqueue(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DisableChannel(ctx, c.ID, "cliente-optout", "email"); err != nil {
			t.Fatal(err)
		}
		// Antecipa o job agendado: o worker roda já, com o canal desligado.
		if _, err := s.Pool.Exec(ctx, `UPDATE river_job SET state = 'available', scheduled_at = now() WHERE args->>'message_id' = $1`, m.ID); err != nil {
			t.Fatal(err)
		}
		m = esperar(t, s, c.ID, m.ID)
		if m.Status != messages.StatusSuppressed || len(mail.enviados("optout@exemplo.com")) != 0 {
			t.Fatalf("mensagem: %+v, enviados=%d", m, len(mail.enviados("optout@exemplo.com")))
		}
	})

	t.Run("send_at no futuro → job agendado, nada enviado antes", func(t *testing.T) {
		quando := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
		p := pedido("agenda@exemplo.com")
		p.SendAt = &quando
		m, _, err := q.Enqueue(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		var estado string
		var agendado time.Time
		if err := s.Pool.QueryRow(ctx, `SELECT state::text, scheduled_at FROM river_job WHERE args->>'message_id' = $1`, m.ID).
			Scan(&estado, &agendado); err != nil {
			t.Fatal(err)
		}
		if estado != "scheduled" || !agendado.Equal(quando) {
			t.Fatalf("job: estado=%s agendado=%s (esperado %s)", estado, agendado, quando)
		}
		time.Sleep(300 * time.Millisecond)
		if len(mail.enviados("agenda@exemplo.com")) != 0 {
			t.Fatal("enviou antes do send_at")
		}
		if m, _ := s.MessageByID(ctx, c.ID, m.ID); m.Status != messages.StatusQueued || m.SendAt == nil {
			t.Fatalf("mensagem agendada: %+v", m)
		}
	})
	parar(t, q)

	t.Run("sempre falhando com MaxAttempts=2 → failed com o erro", func(t *testing.T) {
		q2 := iniciar(t, s, mail, 2)
		defer parar(t, q2)
		m, _, err := q2.Enqueue(ctx, pedido("fora@exemplo.com"))
		if err != nil {
			t.Fatal(err)
		}
		m = esperar(t, s, c.ID, m.ID)
		if m.Status != messages.StatusFailed || m.Attempts != 2 || !strings.Contains(m.Error, "421") {
			t.Fatalf("mensagem: %+v", m)
		}
	})
}
