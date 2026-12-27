package queue

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/metrics"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/store"
)

type marcaDoJob struct {
	State     string
	Scheduled time.Time
	Ready     time.Time
	Snoozes   int
}

func marca(t *testing.T, s *store.Store, m messages.Message) marcaDoJob {
	t.Helper()
	var (
		j  marcaDoJob
		us int64
	)
	err := s.Pool.QueryRow(context.Background(),
		`SELECT state::text, scheduled_at, (metadata->>$2)::bigint, coalesce((metadata->>'snoozes')::int, 0) FROM river_job
		  WHERE args @> jsonb_build_object('message_id', $1::text)`, m.ID, store.ReadyAtKey).Scan(&j.State, &j.Scheduled, &us, &j.Snoozes)
	if err != nil {
		t.Fatal(err)
	}
	j.Ready = time.UnixMicro(us)
	return j
}

// A marca de "pronta desde" nasce com o job: agora (relógio do banco) ou a
// hora pedida, se o envio é agendado para o futuro.
func TestMarcaDeProntaNaInsercao(t *testing.T) {
	s := novoBanco(t)
	c := preparar(t, s, "Loja")
	q := novaFila(t, s, newSlowMail(0), Options{})

	agora := enfileirar(t, q, pedidoAviso(c, "agora@a.test", ""))
	if j := marca(t, s, agora); time.Since(j.Ready).Abs() > 5*time.Second {
		t.Fatalf("envio imediato: pronta desde %s", j.Ready)
	}
	futura := pedidoAviso(c, "futura@a.test", "")
	quando := time.Now().Add(2 * time.Hour).Truncate(time.Microsecond)
	futura.SendAt = &quando
	if j := marca(t, s, enfileirar(t, q, futura)); !j.Ready.Equal(quando) {
		t.Fatalf("agendada: pronta desde %s, queria %s", j.Ready, quando)
	}
	passada := pedidoAviso(c, "passada@a.test", "")
	antes := time.Now().Add(-2 * time.Hour)
	passada.SendAt = &antes
	if j := marca(t, s, enfileirar(t, q, passada)); time.Since(j.Ready).Abs() > 5*time.Second {
		t.Fatalf("agendada no passado conta de quando entrou na fila: pronta desde %s", j.Ready)
	}
}

// Quem passa do teto do cliente volta para a fila (snooze) sem perder a espera:
// o scheduled_at muda, a marca não.
func TestSnoozeDoTetoMantemAEspera(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	c := preparar(t, s, "Loja")
	mail := newSlowMail(1500 * time.Millisecond)
	q := novaFila(t, s, mail, Options{Workers: 2, ClientMaxRunning: 1})
	a := enfileirar(t, q, pedidoAviso(c, "a@a.test", ""))
	b := enfileirar(t, q, pedidoAviso(c, "b@a.test", ""))
	inicial := map[string]time.Time{a.ID: marca(t, s, a).Ready, b.ID: marca(t, s, b).Ready}
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)

	prazo := time.Now().Add(10 * time.Second)
	for {
		for _, m := range []messages.Message{a, b} {
			j := marca(t, s, m)
			if j.Snoozes == 0 {
				continue
			}
			if !j.Ready.Equal(inicial[m.ID]) {
				t.Fatalf("snooze do teto mudou a marca: %s → %s", inicial[m.ID], j.Ready)
			}
			if !j.Scheduled.After(j.Ready) {
				t.Fatalf("o snooze devia ter reescrito o scheduled_at (%s) e mantido a marca (%s)", j.Scheduled, j.Ready)
			}
			return
		}
		if time.Now().After(prazo) {
			t.Fatal("nenhum envio passou pelo snooze do teto em 10 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Fora do horário de silêncio a mensagem não está pronta: a espera recomeça no
// fim da janela, como num agendamento.
func TestSilencioRecomecaAEsperaNoFimDaJanela(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	c := preparar(t, s, "Torque")
	if _, _, err := s.UpsertRecipient(ctx, c.ID, recipients.Recipient{ExternalID: "ana", Email: "ana@t.test", Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdatePreferences(ctx, c.ID, "ana", recipients.PreferencesPatch{SetQuiet: true, Quiet: silencioAgora()}); err != nil {
		t.Fatal(err)
	}
	q := novaFila(t, s, newSlowMail(0), Options{})
	m := enfileirar(t, q, pedidoAviso(c, "ana@t.test", "ana"))
	inicial := marca(t, s, m).Ready
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)

	prazo := time.Now().Add(10 * time.Second)
	for {
		j := marca(t, s, m)
		if j.State == "scheduled" && time.Until(j.Scheduled) > 30*time.Minute {
			if j.Ready.Sub(inicial) < 30*time.Minute || j.Ready.Sub(j.Scheduled).Abs() > time.Second {
				t.Fatalf("marca %s (antes %s); devia acompanhar o fim da janela %s", j.Ready, inicial, j.Scheduled)
			}
			return
		}
		if time.Now().After(prazo) {
			t.Fatalf("não foi adiada para o fim da janela: %+v", j)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A rodada sem índice (criação interrompida em outra réplica) tenta criá-lo de
// novo em segundo plano e segue promovendo.
func TestRodadaRecriaOIndice(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	if _, err := s.Pool.Exec(ctx, `DROP INDEX IF EXISTS river_job_aging_v1_idx`); err != nil {
		t.Fatal(err)
	}
	c := preparar(t, s, "Loja")
	reg := metrics.New(nil, nil)
	q := novaFila(t, s, newSlowMail(0), Options{Aging: time.Minute, Metrics: reg})
	m := enfileirar(t, q, pedidoAviso(c, "a@a.test", ""))
	if _, err := s.Pool.Exec(ctx, `UPDATE river_job SET priority = 3, `+umaHoraPronta+`
	  WHERE args @> jsonb_build_object('message_id', $1::text)`, m.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := q.Age(ctx); err != nil || n != 1 {
		t.Fatalf("rodada sem índice: %d %v", n, err)
	}
	prazo := time.Now().Add(10 * time.Second)
	for {
		if ok, err := s.AgingIndexReady(ctx); err != nil {
			t.Fatal(err)
		} else if ok {
			break
		}
		if time.Now().After(prazo) {
			t.Fatal("a rodada não recriou o índice em 10 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A rodada sem índice aparece nas métricas; com ele de volta, também.
	temMetricas(t, reg, `notifica_aging_rounds_total{path="window"} 1`, `notifica_aging_index_ready 0`)
	if _, err := q.Age(ctx); err != nil {
		t.Fatal(err)
	}
	temMetricas(t, reg, `notifica_aging_rounds_total{path="index"} 1`, `notifica_aging_rounds_total{path="window"} 1`,
		`notifica_aging_index_ready 1`)
	if err := q.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

func temMetricas(t *testing.T, reg *metrics.Registry, linhas ...string) {
	t.Helper()
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	corpo, _ := io.ReadAll(rec.Body)
	for _, l := range linhas {
		if !strings.Contains(string(corpo), l+"\n") {
			t.Errorf("faltou %q em:\n%s", l, corpo)
		}
	}
}
