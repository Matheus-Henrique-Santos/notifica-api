package queue

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/mailer"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/store"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
)

// slowMail demora em cada envio, conta os envios por domínio e o pico de
// envios simultâneos de cada domínio. antes roda no início de cada envio.
type slowMail struct {
	mu      sync.Mutex
	delay   time.Duration
	falhar  map[string]int // falha as N primeiras tentativas deste destinatário
	tries   map[string]int
	sent    map[string]int
	running map[string]int
	pico    map[string]int
	antes   func(to string)
}

func newSlowMail(delay time.Duration) *slowMail {
	return &slowMail{delay: delay, falhar: map[string]int{}, tries: map[string]int{}, sent: map[string]int{},
		running: map[string]int{}, pico: map[string]int{}}
}

func dominio(to string) string { return to[strings.LastIndex(to, "@")+1:] }

func (f *slowMail) Send(_ context.Context, e mailer.Email) error {
	d := dominio(e.To)
	f.mu.Lock()
	f.tries[e.To]++
	try := f.tries[e.To]
	f.running[d]++
	f.pico[d] = max(f.pico[d], f.running[d])
	antes := f.antes
	f.mu.Unlock()
	if antes != nil {
		antes(e.To)
	}
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[d]--
	if try <= f.falhar[e.To] {
		return fmt.Errorf("421 servidor ocupado")
	}
	f.sent[e.To]++
	return nil
}

func (f *slowMail) count(fn func(map[string]int) int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fn(f.sent)
}

func preparar(t *testing.T, s *store.Store, nome string) clients.Client {
	t.Helper()
	c, _, err := s.CreateClient(context.Background(), nome, []string{clients.ScopeAdmin})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SaveTemplate(context.Background(), c.ID, templates.Template{Name: "aviso", Subject: "Aviso", Text: "Olá"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func pedidoAviso(c clients.Client, to, recipientID string) messages.Message {
	return messages.Message{ClientID: c.ID, Channel: "email", Recipient: to, Template: "aviso", TemplateVersion: 1,
		RecipientID: recipientID, Data: map[string]any{}}
}

func novaFila(t *testing.T, s *store.Store, mail mailer.Sender, o Options) *Queue {
	t.Helper()
	o.RetryBase = 20 * time.Millisecond
	if o.SweepInterval == 0 {
		o.SweepInterval = -1 // a varredura é chamada à mão nos testes
	}
	q, err := New(s, mail, "Torque <nao-responda@torque.test>", slog.New(slog.NewTextHandler(io.Discard, nil)), o)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func enfileirar(t *testing.T, q *Queue, m messages.Message) messages.Message {
	t.Helper()
	saved, _, err := q.Enqueue(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// Um cliente com 1.000 mensagens na fila não segura a mensagem de outro, e
// nunca passa do teto de envios simultâneos.
func TestFilaJustaEntreClientes(t *testing.T) {
	s := novoBanco(t)
	a, b := preparar(t, s, "Loja"), preparar(t, s, "Torque")
	mail := newSlowMail(30 * time.Millisecond)
	q := novaFila(t, s, mail, Options{Workers: 4, ClientMaxRunning: 2, BacklogStep: 10})
	for i := range 1000 {
		enfileirar(t, q, pedidoAviso(a, fmt.Sprintf("cliente%d@a.test", i), ""))
	}
	enfileirar(t, q, pedidoAviso(b, "oficina@b.test", ""))

	inicio := time.Now()
	if err := q.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)
	for mail.count(func(m map[string]int) int { return m["oficina@b.test"] }) == 0 {
		if time.Since(inicio) > 15*time.Second {
			t.Fatal("a mensagem do cliente B não saiu em 15 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	espera := time.Since(inicio)
	deA := mail.count(func(m map[string]int) int {
		n := 0
		for to, v := range m {
			if strings.HasSuffix(to, "@a.test") {
				n += v
			}
		}
		return n
	})
	// Sem a fila justa, B esperaria as 1.000 de A (≈ 1.000 × 30 ms / 4 ≈ 7,5 s).
	if deA > 300 {
		t.Fatalf("B só saiu depois de %d envios de A (%s)", deA, espera)
	}
	mail.mu.Lock()
	pico := mail.pico["a.test"]
	mail.mu.Unlock()
	if pico > 2 {
		t.Fatalf("cliente A teve %d envios simultâneos; teto é 2", pico)
	}
	t.Logf("B entregue em %s, depois de %d envios de A; pico de A = %d", espera, deA, pico)
}

func TestPrioridadePelaFila(t *testing.T) {
	for _, c := range []struct{ backlog, want int }{{0, 1}, {100, 1}, {101, 2}, {1000, 2}, {1001, 3}} {
		if got := priorityFor(c.backlog, 100); got != c.want {
			t.Errorf("priorityFor(%d) = %d, queria %d", c.backlog, got, c.want)
		}
	}
}

// A varredura recoloca mensagem cujo job foi descartado ou apagado, nunca a
// que pode ter saído (marcada "em envio"), e desiste depois de MaxRequeue voltas.
func TestVarreduraDeMensagensPresas(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	c := preparar(t, s, "Torque")
	mail := newSlowMail(0)
	q := novaFila(t, s, mail, Options{SweepMinAge: -1})
	descartada := enfileirar(t, q, pedidoAviso(c, "descartada@t.test", ""))
	apagada := enfileirar(t, q, pedidoAviso(c, "apagada@t.test", ""))
	duvida := enfileirar(t, q, pedidoAviso(c, "duvida@t.test", ""))
	cansada := enfileirar(t, q, pedidoAviso(c, "cansada@t.test", ""))
	viva := enfileirar(t, q, pedidoAviso(c, "viva@t.test", ""))
	// Job vivo, mas uma tentativa anterior parou entre o envio e o registro
	// (processo morto; o River devolve o job): a nova tentativa não reenvia.
	retomada := enfileirar(t, q, pedidoAviso(c, "retomada@t.test", ""))
	// "Em envio" há mais de um dia, sem job: o resultado não vem mais → unknown.
	esquecida := enfileirar(t, q, pedidoAviso(c, "esquecida@t.test", ""))

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	jobDe := `args @> jsonb_build_object('message_id', $1::text)`
	for _, id := range []string{descartada.ID, duvida.ID, cansada.ID, esquecida.ID} {
		exec(`UPDATE river_job SET state = 'discarded', finalized_at = now() WHERE `+jobDe, id)
	}
	exec(`DELETE FROM river_job WHERE `+jobDe, apagada.ID)
	exec(`UPDATE messages SET in_flight_since = now() WHERE id = ANY($1::uuid[])`, []string{duvida.ID, retomada.ID})
	exec(`UPDATE messages SET requeued = $2 WHERE id = $1`, cansada.ID, MaxRequeue)
	exec(`UPDATE messages SET in_flight_since = now() - interval '25 hours' WHERE id = $1`, esquecida.ID)

	res, err := q.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Requeued != 2 || res.GaveUp != 1 || len(res.Uncertain) != 1 || res.Uncertain[0] != duvida.ID ||
		len(res.Unknown) != 1 || res.Unknown[0] != esquecida.ID {
		t.Fatalf("1ª varredura: %+v", res)
	}
	if m := esperarStatus(t, s, c.ID, esquecida.ID); m.Status != messages.StatusUnknown || !strings.Contains(m.Error, "confira no provedor") {
		t.Fatalf("mensagem em envio há mais de um dia: %+v", m)
	}
	// Segunda varredura: as recolocadas já têm job vivo e a unknown é final; nada muda.
	if res, err = q.Sweep(ctx); err != nil || res.Requeued != 0 || res.GaveUp != 0 || len(res.Uncertain) != 1 || len(res.Unknown) != 0 {
		t.Fatalf("2ª varredura: %+v %v", res, err)
	}
	if m := esperarStatus(t, s, c.ID, cansada.ID); m.Status != messages.StatusFailed || !strings.Contains(m.Error, "desistimos") {
		t.Fatalf("mensagem que passou do teto: %+v", m)
	}

	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)
	for _, m := range []messages.Message{descartada, apagada, viva} {
		if got := esperar(t, s, c.ID, m.ID); got.Status != messages.StatusSent {
			t.Fatalf("%s: %+v", m.Recipient, got)
		}
	}
	for {
		var state string
		if err := s.Pool.QueryRow(ctx, `SELECT state::text FROM river_job WHERE `+jobDe, retomada.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "cancelled" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	for to, want := range map[string]int{"descartada@t.test": 1, "apagada@t.test": 1, "viva@t.test": 1, "duvida@t.test": 0, "cansada@t.test": 0, "retomada@t.test": 0, "esquecida@t.test": 0} {
		if got := mail.count(func(m map[string]int) int { return m[to] }); got != want {
			t.Errorf("%s: %d envios, queria %d", to, got, want)
		}
	}
	for _, id := range []string{duvida.ID, retomada.ID} {
		if m, _ := s.MessageByID(ctx, c.ID, id); m.Status != messages.StatusQueued {
			t.Fatalf("mensagem em dúvida mudou sozinha: %+v", m)
		}
	}
	// Na varredura seguinte, a retomada (agora sem job vivo) também fica de fora.
	if res, err := q.Sweep(ctx); err != nil || res.Requeued != 0 || len(res.Uncertain) != 2 {
		t.Fatalf("3ª varredura: %+v %v", res, err)
	}
}

func esperarStatus(t *testing.T, s *store.Store, clientID, id string) messages.Message {
	t.Helper()
	m, err := s.MessageByID(context.Background(), clientID, id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// silencioAgora é uma janela de 2 h em volta do horário atual (UTC).
func silencioAgora() *recipients.QuietHours {
	agora := time.Now().UTC()
	agoraMin := agora.Hour()*60 + agora.Minute()
	return &recipients.QuietHours{Start: recipients.Clock((agoraMin + 1440 - 60) % 1440), End: recipients.Clock((agoraMin + 60) % 1440)}
}

// O horário de silêncio é conferido no envio e em cada nova tentativa, não só no pedido.
func TestSilencioNoEnvioENaNovaTentativa(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	c := preparar(t, s, "Torque")
	for _, id := range []string{"ana", "bia"} {
		if _, _, err := s.UpsertRecipient(ctx, c.ID, recipients.Recipient{ExternalID: id, Email: id + "@t.test", Timezone: "UTC"}); err != nil {
			t.Fatal(err)
		}
	}
	mail := newSlowMail(0)
	mail.falhar["bia@t.test"] = 1
	var once sync.Once
	mail.antes = func(to string) {
		if to == "bia@t.test" { // a janela começa a valer entre a 1ª tentativa e a nova tentativa
			once.Do(func() {
				if _, err := s.UpdatePreferences(ctx, c.ID, "bia", recipients.PreferencesPatch{SetQuiet: true, Quiet: silencioAgora()}); err != nil {
					t.Error(err)
				}
			})
		}
	}
	q := novaFila(t, s, mail, Options{})
	ana := enfileirar(t, q, pedidoAviso(c, "ana@t.test", "ana"))
	// Pedido feito fora da janela; a janela começou depois, antes do envio.
	if _, err := s.UpdatePreferences(ctx, c.ID, "ana", recipients.PreferencesPatch{SetQuiet: true, Quiet: silencioAgora()}); err != nil {
		t.Fatal(err)
	}
	bia := enfileirar(t, q, pedidoAviso(c, "bia@t.test", "bia"))
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)

	prazo := time.Now().Add(10 * time.Second)
	for _, m := range []messages.Message{ana, bia} {
		for {
			var state string
			var scheduled time.Time
			err := s.Pool.QueryRow(ctx, `SELECT state::text, scheduled_at FROM river_job
				WHERE args @> jsonb_build_object('message_id', $1::text)`, m.ID).Scan(&state, &scheduled)
			if err != nil {
				t.Fatal(err)
			}
			if state == "scheduled" && time.Until(scheduled) > 30*time.Minute {
				break // adiada para o fim da janela (≈ 1 h)
			}
			if time.Now().After(prazo) {
				t.Fatalf("%s não foi adiada: job %s para %s", m.Recipient, state, scheduled)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if got := mail.count(func(m map[string]int) int { return m["ana@t.test"] + m["bia@t.test"] }); got != 0 {
		t.Fatalf("%d envios dentro do horário de silêncio", got)
	}
	mail.mu.Lock()
	tentativasBia := mail.tries["bia@t.test"]
	mail.mu.Unlock()
	if tentativasBia != 1 {
		t.Fatalf("bia: %d tentativas, queria só a 1ª (antes da janela)", tentativasBia)
	}
	for _, m := range []messages.Message{ana, bia} {
		if got := esperarStatus(t, s, c.ID, m.ID); got.Status != messages.StatusQueued {
			t.Fatalf("%s: %+v", m.Recipient, got)
		}
	}
}

// Mensagem de prioridade menor que espera além do prazo passa a valer como
// normal, mas no máximo AgingPerClient de cada cliente por rodada: quem tem
// muita coisa parada envelhece aos poucos e não fura a fila dos outros.
func TestEnvelhecimentoDaPrioridade(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	a, b, c := preparar(t, s, "Loja"), preparar(t, s, "Torque"), preparar(t, s, "Clínica")
	var (
		mu    sync.Mutex
		ordem []string
	)
	mail := newSlowMail(0)
	mail.antes = func(to string) {
		mu.Lock()
		defer mu.Unlock()
		ordem = append(ordem, to)
	}
	q := novaFila(t, s, mail, Options{Workers: 1, ClientMaxRunning: -1, Aging: 5 * time.Minute, AgingPerClient: 2})

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Prioridade e há quanto tempo o envio está pronto, por mensagem.
	montar := func(cl clients.Client, to string, prioridade int, espera string) {
		t.Helper()
		m := enfileirar(t, q, pedidoAviso(cl, to, ""))
		exec(`UPDATE river_job SET priority = $2, scheduled_at = now() - $3::interval,
		         metadata = metadata || jsonb_build_object('ready_at_us', (extract(epoch FROM now() - $3::interval) * 1000000)::bigint)
		       WHERE args @> jsonb_build_object('message_id', $1::text)`, m.ID, prioridade, espera)
	}
	// A despejou muita coisa: 4 paradas há muito tempo com prioridade 3.
	montar(a, "a1@a.test", 3, "40 minutes")
	montar(a, "a2@a.test", 3, "30 minutes")
	montar(a, "a3@a.test", 3, "20 minutes")
	montar(a, "a4@a.test", 3, "10 minutes")
	// B: uma de prioridade 2 vencida e outra que ainda está no prazo.
	montar(b, "b-velha@b.test", 2, "6 minutes")
	montar(b, "b-nova@b.test", 2, "1 minute")
	// C: mensagens normais que chegaram agora.
	montar(c, "c1@c.test", 1, "1 second")
	montar(c, "c2@c.test", 1, "0 seconds")

	prioridades := func() map[string]int {
		t.Helper()
		rows, err := s.Pool.Query(ctx, `SELECT m.recipient, j.priority FROM river_job j
		  JOIN messages m ON j.args @> jsonb_build_object('message_id', m.id::text) WHERE j.kind = 'send_message'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]int{}
		for rows.Next() {
			var to string
			var p int
			if err := rows.Scan(&to, &p); err != nil {
				t.Fatal(err)
			}
			out[to] = p
		}
		return out
	}

	// 1ª rodada: as 2 mais antigas de A e a vencida de B sobem; a nova de B fica.
	if n, err := q.Age(ctx); err != nil || n != 3 {
		t.Fatalf("1ª rodada: %d %v", n, err)
	}
	want := map[string]int{"a1@a.test": 1, "a2@a.test": 1, "a3@a.test": 3, "a4@a.test": 3,
		"b-velha@b.test": 1, "b-nova@b.test": 2, "c1@c.test": 1, "c2@c.test": 1}
	if got := prioridades(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("prioridades depois da 1ª rodada:\n got %v\nwant %v", got, want)
	}

	// A pega segue a prioridade e depois a espera: as envelhecidas saem antes
	// das normais que chegaram agora, e as de A que não subiram ficam por último.
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer parar(t, q)
	prazo := time.Now().Add(15 * time.Second)
	for _, to := range []string{"a1@a.test", "a2@a.test", "a3@a.test", "a4@a.test", "b-velha@b.test", "b-nova@b.test", "c1@c.test", "c2@c.test"} {
		for mail.count(func(m map[string]int) int { return m[to] }) == 0 {
			if time.Now().After(prazo) {
				mu.Lock()
				t.Fatalf("%s não saiu em 15 s; enviadas: %v", to, ordem)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	mu.Lock()
	got := strings.Join(ordem, " ")
	mu.Unlock()
	if want := "a1@a.test a2@a.test b-velha@b.test c1@c.test c2@c.test b-nova@b.test a3@a.test a4@a.test"; got != want {
		t.Fatalf("ordem de envio:\n got %s\nwant %s", got, want)
	}
}

// Com o envelhecimento desligado nada muda, e a rodada não pega o que não está pronto.
func TestEnvelhecimentoDesligadoEAgendadas(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	a := preparar(t, s, "Loja")
	q := novaFila(t, s, newSlowMail(0), Options{Aging: -1})
	m := enfileirar(t, q, pedidoAviso(a, "a@a.test", ""))
	if _, err := s.Pool.Exec(ctx, `UPDATE river_job SET priority = 3, scheduled_at = now() - interval '1 hour', `+umaHoraPronta+`
	  WHERE args @> jsonb_build_object('message_id', $1::text)`, m.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := q.Age(ctx); err != nil || n != 0 {
		t.Fatalf("desligado: %d %v", n, err)
	}

	ligada := novaFila(t, s, newSlowMail(0), Options{})
	// Agendada (state scheduled) e já em envio (running) não são mexidas.
	if _, err := s.Pool.Exec(ctx, `UPDATE river_job SET state = 'running', attempted_at = now(), attempt = 1
	  WHERE args @> jsonb_build_object('message_id', $1::text)`, m.ID); err != nil {
		t.Fatal(err)
	}
	futura := pedidoAviso(a, "futura@a.test", "")
	quando := time.Now().Add(time.Hour)
	futura.SendAt = &quando
	f := enfileirar(t, ligada, futura)
	if _, err := s.Pool.Exec(ctx, `UPDATE river_job SET priority = 3 WHERE args @> jsonb_build_object('message_id', $1::text)`, f.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := ligada.Age(ctx); err != nil || n != 0 {
		t.Fatalf("running e scheduled não sobem: %d %v", n, err)
	}
}

// umaHoraPronta marca o job como pronto há 1 hora (a espera conta da marca, não do scheduled_at).
const umaHoraPronta = `metadata = metadata || jsonb_build_object('ready_at_us', (extract(epoch FROM now() - interval '1 hour') * 1000000)::bigint)`

func TestIntervaloDoEnvelhecimento(t *testing.T) {
	for aging, want := range map[time.Duration]time.Duration{
		5 * time.Minute: time.Minute, 2 * time.Minute: 24 * time.Second, 10 * time.Second: 2 * time.Second, time.Second: time.Second,
	} {
		if got := agingInterval(aging); got != want {
			t.Errorf("agingInterval(%s) = %s, queria %s", aging, got, want)
		}
	}
}

// Nenhuma fica esquecida: rodada a rodada, as de A que sobraram também sobem.
func TestEnvelhecimentoAosPoucos(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	a := preparar(t, s, "Loja")
	q := novaFila(t, s, newSlowMail(0), Options{Aging: time.Minute, AgingPerClient: 2})
	for i := range 5 {
		m := enfileirar(t, q, pedidoAviso(a, fmt.Sprintf("a%d@a.test", i), ""))
		if _, err := s.Pool.Exec(ctx, `UPDATE river_job SET priority = 3, scheduled_at = now() - interval '1 hour', `+umaHoraPronta+`
		  WHERE args @> jsonb_build_object('message_id', $1::text)`, m.ID); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []int64{2, 2, 1, 0} {
		if n, err := q.Age(ctx); err != nil || n != want {
			t.Fatalf("rodada %d: %d %v, queria %d", i+1, n, err, want)
		}
	}

	// Com outra rodada em andamento (trava segurada por outra conexão), esta não faz nada.
	m := enfileirar(t, q, pedidoAviso(a, "outra@a.test", ""))
	if _, err := s.Pool.Exec(ctx, `UPDATE river_job SET priority = 3, scheduled_at = now() - interval '1 hour', `+umaHoraPronta+`
	  WHERE args @> jsonb_build_object('message_id', $1::text)`, m.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('notifica/age-priorities', 0))`); err != nil {
		t.Fatal(err)
	}
	if n, err := q.Age(ctx); err != nil || n != 0 {
		t.Fatalf("com a trava de outra réplica: %d %v", n, err)
	}
	_ = tx.Rollback(ctx)
	if n, err := q.Age(ctx); err != nil || n != 1 {
		t.Fatalf("depois de soltar a trava: %d %v", n, err)
	}
}
