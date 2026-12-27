package store

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/apikey"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
)

// novoBanco sobe um PostgreSQL 17 descartável (Testcontainers) e aplica as migrations.
func novoBanco(t *testing.T) *Store {
	t.Helper()
	if testing.Short() {
		t.Skip("integração com Docker; rode sem -short")
	}
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:17-alpine",
		postgres.WithDatabase("notifica"),
		postgres.WithUsername("notifica"),
		postgres.WithPassword("notifica"),
		postgres.BasicWaitStrategies(),
	)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if n, err := s.Migrate(ctx); err != nil || n == 0 {
		t.Fatalf("migrate: n=%d err=%v", n, err)
	}
	if criou, err := s.EnsureAgingIndex(ctx); err != nil || !criou {
		t.Fatalf("índice do envelhecimento: criou=%v err=%v", criou, err)
	}
	return s
}

func TestIntegracao(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()

	t.Run("migrations são idempotentes", func(t *testing.T) {
		n, err := s.Migrate(ctx)
		if err != nil || n != 0 {
			t.Fatalf("2ª execução: n=%d err=%v", n, err)
		}
	})

	t.Run("cliente criado é encontrado pelo hash da chave", func(t *testing.T) {
		c, key, err := s.CreateClient(ctx, "Torque", []string{clients.ScopeMessagesWrite})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.ClientByKeyHash(ctx, apikey.Hash(key))
		if err != nil || got.ID != c.ID || got.Name != "Torque" || len(got.Scopes) != 1 {
			t.Fatalf("got=%+v err=%v", got, err)
		}
		var guardado []byte
		if err := s.Pool.QueryRow(ctx, `SELECT key_hash FROM api_clients WHERE id = $1`, c.ID).Scan(&guardado); err != nil {
			t.Fatal(err)
		}
		if string(guardado) == key {
			t.Fatal("a chave em claro foi gravada")
		}
	})

	t.Run("chave desconhecida ou cliente revogado → ErrNotFound", func(t *testing.T) {
		if _, err := s.ClientByKeyHash(ctx, apikey.Hash("nt_nao_existe_123")); !errors.Is(err, clients.ErrNotFound) {
			t.Fatalf("err=%v", err)
		}
		c, key, err := s.CreateClient(ctx, "Meus Gastos", []string{clients.ScopeMessagesRead})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE api_clients SET active = false, revoked_at = now() WHERE id = $1`, c.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClientByKeyHash(ctx, apikey.Hash(key)); !errors.Is(err, clients.ErrNotFound) {
			t.Fatalf("revogado ainda autentica: %v", err)
		}
	})

	t.Run("escopo ou nome inválido é recusado", func(t *testing.T) {
		if _, _, err := s.CreateClient(ctx, "X", []string{"root"}); err == nil {
			t.Fatal("aceitou escopo desconhecido")
		}
		if _, _, err := s.CreateClient(ctx, "   ", []string{clients.ScopeAdmin}); err == nil {
			t.Fatal("aceitou nome vazio")
		}
	})

	t.Run("seed do cliente dev é idempotente", func(t *testing.T) {
		criou, err := s.EnsureDevClient(ctx, "nt_dev_matheus_123")
		if err != nil || !criou {
			t.Fatalf("1ª: criou=%v err=%v", criou, err)
		}
		criou, err = s.EnsureDevClient(ctx, "nt_dev_matheus_123")
		if err != nil || criou {
			t.Fatalf("2ª: criou=%v err=%v", criou, err)
		}
		var n int
		if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM api_clients WHERE name = 'Matheus'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("clientes Matheus = %d (%v)", n, err)
		}
		c, err := s.ClientByKeyHash(ctx, apikey.Hash("nt_dev_matheus_123"))
		if err != nil || !c.Has(clients.ScopeAdmin) {
			t.Fatalf("cliente dev: %+v %v", c, err)
		}
	})

	t.Run("templates versionados e isolados por cliente; mensagens com status", func(t *testing.T) {
		a, _, err := s.CreateClient(ctx, "Cliente A", []string{clients.ScopeAdmin})
		if err != nil {
			t.Fatal(err)
		}
		b, _, err := s.CreateClient(ctx, "Cliente B", []string{clients.ScopeAdmin})
		if err != nil {
			t.Fatal(err)
		}
		tpl := templates.Template{Name: "boas-vindas", Subject: "Oi {{.nome}}", Text: "Bem-vindo, {{.nome}}"}
		v1, criou, err := s.SaveTemplate(ctx, a.ID, tpl)
		if err != nil || !criou || v1.Version != 1 {
			t.Fatalf("v1: %+v criou=%v err=%v", v1, criou, err)
		}
		igual, criou, err := s.SaveTemplate(ctx, a.ID, tpl)
		if err != nil || criou || igual.Version != 1 {
			t.Fatalf("igual: %+v criou=%v err=%v", igual, criou, err)
		}
		tpl.HTML = "<p>Oi {{.nome}}</p>"
		v2, criou, err := s.SaveTemplate(ctx, a.ID, tpl)
		if err != nil || !criou || v2.Version != 2 {
			t.Fatalf("v2: %+v criou=%v err=%v", v2, criou, err)
		}
		if _, err := s.LatestTemplate(ctx, b.ID, "boas-vindas"); !errors.Is(err, templates.ErrNotFound) {
			t.Fatalf("cliente B leu template de A: %v", err)
		}

		semFila := func(context.Context, pgx.Tx, messages.Message) error { return nil }
		m, criou, err := s.InsertMessage(ctx, messages.Message{ClientID: a.ID, Channel: "email", Recipient: "ana@exemplo.com",
			Template: "boas-vindas", TemplateVersion: 2, Data: map[string]any{"nome": "Ana"}}, semFila)
		if err != nil || !criou || m.ID == "" || m.Status != "queued" || m.Data["nome"] != "Ana" {
			t.Fatalf("criar mensagem: %+v %v", m, err)
		}
		if err := s.RecordAttempt(ctx, m.ID, messages.StatusQueued, "conexão recusada", 1); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordAttempt(ctx, m.ID, messages.StatusSent, "", 2); err != nil {
			t.Fatal(err)
		}
		f, err := s.MessageByID(ctx, a.ID, m.ID)
		if err != nil || f.Status != "sent" || f.Attempts != 2 || f.SentAt == nil || f.Error != "" {
			t.Fatalf("sent: %+v %v", f, err)
		}
		// Mensagem final não volta a mudar (entrega repetida do job).
		if err := s.RecordAttempt(ctx, m.ID, messages.StatusFailed, "x", 3); err != nil {
			t.Fatal(err)
		}
		if f, _ := s.MessageByID(ctx, a.ID, m.ID); f.Status != "sent" {
			t.Fatalf("mensagem final mudou: %+v", f)
		}
		entrega, tpl, err := s.Delivery(ctx, m.ID)
		if err != nil || entrega.Recipient != "ana@exemplo.com" || tpl.Version != 2 || tpl.HTML == "" {
			t.Fatalf("delivery: %+v %+v %v", entrega, tpl, err)
		}
		// Falha ao agendar desfaz a mensagem (mesma transação).
		_, _, err = s.InsertMessage(ctx, messages.Message{ClientID: a.ID, Channel: "email", Recipient: "rollback@exemplo.com",
			Template: "boas-vindas", TemplateVersion: 2},
			func(context.Context, pgx.Tx, messages.Message) error { return errors.New("fila fora") })
		var n int
		_ = s.Pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE recipient = 'rollback@exemplo.com'`).Scan(&n)
		if err == nil || n != 0 {
			t.Fatalf("mensagem sem job ficou gravada: err=%v n=%d", err, n)
		}
		if _, err := s.MessageByID(ctx, b.ID, m.ID); !errors.Is(err, messages.ErrNotFound) {
			t.Fatalf("cliente B leu mensagem de A: %v", err)
		}
		if _, _, err := s.InsertMessage(ctx, messages.Message{ClientID: a.ID, Channel: "email", Recipient: "x@y.test",
			Template: "boas-vindas", TemplateVersion: 9}, semFila); err == nil {
			t.Fatal("aceitou versão de template inexistente")
		}
	})

	t.Run("destinatários: upsert, preferências, descadastro, suppressed sem job e isolamento", func(t *testing.T) {
		a, _, _ := s.CreateClient(ctx, "Cliente D", []string{clients.ScopeAdmin})
		b, _, _ := s.CreateClient(ctx, "Cliente E", []string{clients.ScopeAdmin})
		r, criou, err := s.UpsertRecipient(ctx, a.ID, recipients.Recipient{ExternalID: "c-42", Email: "ana@exemplo.com", Timezone: "America/Manaus"})
		if err != nil || !criou || !r.Channels.Email || r.Quiet != nil {
			t.Fatalf("1º upsert: %+v %v %v", r, criou, err)
		}
		if _, criou, err = s.UpsertRecipient(ctx, a.ID, recipients.Recipient{ExternalID: "c-42", Email: "nova@exemplo.com", Timezone: "America/Manaus"}); err != nil || criou {
			t.Fatalf("2º upsert criou de novo: %v %v", criou, err)
		}
		q := &recipients.QuietHours{Start: 22 * 60, End: 7 * 60}
		nao := false
		r, err = s.UpdatePreferences(ctx, a.ID, "c-42", recipients.PreferencesPatch{WhatsApp: &nao, SetQuiet: true, Quiet: q})
		if err != nil || r.Email != "nova@exemplo.com" || !r.Channels.Email || r.Channels.WhatsApp || !r.Channels.Push || r.Quiet == nil || *r.Quiet != *q {
			t.Fatalf("preferências: %+v %v", r, err)
		}
		// Patch sem quiet_hours mantém a janela; campo ausente não reescreve o que outro pedido mudou.
		if _, err := s.DisableChannel(ctx, a.ID, "c-42", "push"); err != nil {
			t.Fatal(err)
		}
		sim := true
		r, err = s.UpdatePreferences(ctx, a.ID, "c-42", recipients.PreferencesPatch{WhatsApp: &sim})
		if err != nil || r.Channels.Push || !r.Channels.WhatsApp || r.Quiet == nil {
			t.Fatalf("patch parcial desfez o descadastro ou a janela: %+v %v", r, err)
		}
		if _, err := s.UpdatePreferences(ctx, b.ID, "c-42", recipients.PreferencesPatch{Email: &sim}); !errors.Is(err, recipients.ErrNotFound) {
			t.Fatalf("cliente E alterou destinatário de D: %v", err)
		}
		r, err = s.UpdatePreferences(ctx, a.ID, "c-42", recipients.PreferencesPatch{WhatsApp: &nao})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Recipient(ctx, b.ID, "c-42"); !errors.Is(err, recipients.ErrNotFound) {
			t.Fatalf("cliente E leu destinatário de D: %v", err)
		}
		if _, err := s.DisableChannel(ctx, b.ID, "c-42", "email"); !errors.Is(err, recipients.ErrNotFound) {
			t.Fatalf("cliente E descadastrou destinatário de D: %v", err)
		}
		r, err = s.DisableChannel(ctx, a.ID, "c-42", "email")
		if err != nil || r.Channels.Email || r.Quiet == nil {
			t.Fatalf("descadastro: %+v %v", r, err)
		}
		if _, _, err := s.SaveTemplate(ctx, a.ID, templates.Template{Name: "t", Subject: "s", Text: "x"}); err != nil {
			t.Fatal(err)
		}
		chamou := false
		m, criou, err := s.InsertMessage(ctx, messages.Message{ClientID: a.ID, Channel: "email", Recipient: r.Email, RecipientID: "c-42",
			Template: "t", TemplateVersion: 1, Status: messages.StatusSuppressed},
			func(context.Context, pgx.Tx, messages.Message) error { chamou = true; return nil })
		if err != nil || !criou || chamou || m.Status != "suppressed" || m.RecipientID != "c-42" {
			t.Fatalf("suppressed: %+v criou=%v agendou=%v err=%v", m, criou, chamou, err)
		}
	})
}
