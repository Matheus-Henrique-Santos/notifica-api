package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// novoJob grava um envio direto no river_job. ready: minutos desde que ficou
// pronto (nil = job de antes da marca).
func novoJob(t *testing.T, s *Store, client *string, priority int, state string, ready *int) int64 {
	t.Helper()
	meta := `{}`
	if ready != nil {
		meta = fmt.Sprintf(`{"%s": %d}`, ReadyAtKey, time.Now().Add(-time.Duration(*ready)*time.Minute).UnixMicro())
	}
	args := `{"message_id": "m"}`
	if client != nil {
		args = fmt.Sprintf(`{"message_id": "m", "client_id": %q}`, *client)
	}
	var id int64
	err := s.Pool.QueryRow(context.Background(),
		`INSERT INTO river_job (args, kind, max_attempts, priority, queue, state, scheduled_at, attempted_at, attempt, metadata)
		 VALUES ($1::jsonb, 'send_message', 5, $2, 'default', $3::river_job_state,
		         CASE WHEN $3 = 'scheduled' THEN now() + interval '1 hour' ELSE now() END,
		         CASE WHEN $3 = 'running' THEN now() END, CASE WHEN $3 = 'running' THEN 1 ELSE 0 END, $4::jsonb)
		 RETURNING id`, args, priority, state, meta).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A rodada nova (skip-scan por cliente + índice) escolhe exatamente o que a
// consulta antiga (janela por cliente sobre a fila inteira) escolheria com a
// mesma marca de espera, rodada após rodada, com jobs entrando no meio.
func TestPromoteAgedIgualAConsultaAntiga(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	r := rand.New(rand.NewPCG(7, 24))
	clientes := []*string{nil}
	for i := range 7 {
		c := fmt.Sprintf("cli-%d", i)
		clientes = append(clientes, &c)
	}
	// Esperas sempre a minutos inteiros longe do prazo de 5 min: o now() da
	// referência e o da rodada não trocam ninguém de lado.
	esperas := []int{40, 30, 20, 12, 9, 7, 3, 1, -2}
	inserir := func(n int) {
		for range n {
			var ready *int
			if r.IntN(10) > 0 {
				e := esperas[r.IntN(len(esperas))]
				ready = &e
			}
			state := []string{"available", "available", "available", "available", "running", "scheduled"}[r.IntN(6)]
			novoJob(t, s, clientes[r.IntN(len(clientes))], 1+r.IntN(3), state, ready)
		}
	}
	// Uma marca que não é número (texto) não quebra a gravação nem a rodada: em
	// jsonb texto vem antes de número, e ela conta como a mais antiga (igual a sem marca).
	c0 := "cli-0"
	estranho := novoJob(t, s, &c0, 3, "available", nil)
	if _, err := s.Pool.Exec(ctx, `UPDATE river_job SET metadata = '{"ready_at_us": "ontem"}' WHERE id = $1`, estranho); err != nil {
		t.Fatal(err)
	}
	inserir(600)

	const porCliente = 4
	referencia := func() []int64 {
		t.Helper()
		rows, err := s.Pool.Query(ctx, `SELECT id FROM (
		    SELECT id, row_number() OVER (PARTITION BY args->>'client_id' ORDER BY `+agingReady+`, id) AS n
		      FROM river_job
		     WHERE `+agingPredicate+`
		       AND `+agingReady+` <= to_jsonb((extract(epoch FROM now() - interval '5 minutes') * 1000000)::bigint)) t
		  WHERE n <= $1 ORDER BY id`, porCliente)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return ids
	}
	baixas := func() map[int64]bool {
		t.Helper()
		rows, err := s.Pool.Query(ctx, `SELECT id FROM river_job WHERE priority > 1`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[int64]bool{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out[id] = true
		}
		return out
	}

	total := 0
	for rodada := 1; rodada <= 4; rodada++ {
		want := referencia()
		antes := baixas()
		n, err := s.PromoteAged(ctx, 5*time.Minute, porCliente)
		if err != nil {
			t.Fatal(err)
		}
		depois := baixas()
		var subiram []int64
		for id := range antes {
			if !depois[id] {
				subiram = append(subiram, id)
			}
		}
		slices.Sort(subiram)
		if !slices.Equal(subiram, want) || int(n) != len(want) {
			t.Fatalf("rodada %d: subiram %v (n=%d), a consulta antiga escolheria %v", rodada, subiram, n, want)
		}
		if rodada == 1 && !slices.Contains(subiram, estranho) {
			t.Fatal("marca não numérica não contou como a mais antiga")
		}
		total += len(subiram)
		inserir(40)
	}
	if total < 40 {
		t.Fatalf("só %d subiram em 4 rodadas: o teste não exercitou a rodada", total)
	}
}

// Uma criação interrompida deixa o índice inválido: a chamada seguinte o refaz.
// Índice válido não é mexido, e réplicas subindo juntas não se travam.
func TestIndiceDoEnvelhecimento(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	estado := func() (oid uint32, valido bool) {
		t.Helper()
		if err := s.Pool.QueryRow(ctx, `SELECT indexrelid::oid, indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, agingIndex).Scan(&oid, &valido); err != nil {
			t.Fatal(err)
		}
		return
	}
	oid, valido := estado()
	if !valido {
		t.Fatal("índice inválido logo depois de criado")
	}
	if criou, err := s.EnsureAgingIndex(ctx); err != nil || criou {
		t.Fatalf("índice válido foi recriado: %v %v", criou, err)
	}
	if o, _ := estado(); o != oid {
		t.Fatal("índice válido trocou de oid")
	}

	// A rodada usa o índice (sem seq scan disponível, o plano diz qual índice leu).
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	var plano strings.Builder
	rows, err := tx.Query(ctx, `EXPLAIN WITH RECURSIVE `+agingCandidates+` SELECT id FROM envelhecidos`, []byte(`0`), 5)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		plano.WriteString(l + "\n")
	}
	rows.Close()
	if strings.Count(plano.String(), agingIndex) < 3 || strings.Contains(plano.String(), "Sort") {
		t.Fatalf("a rodada não percorre o índice (skip-scan, por cliente e sem cliente):\n%s", plano.String())
	}
	_ = tx.Rollback(ctx)

	if _, err := s.Pool.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = to_regclass($1)`, agingIndex); err != nil {
		t.Fatal(err)
	}
	if _, valido := estado(); valido {
		t.Fatal("não consegui simular o índice inválido")
	}
	// Três réplicas ao mesmo tempo: uma refaz, as outras seguem sem esperar (nada de deadlock).
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		criou  int
		falhas []error
	)
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := s.EnsureAgingIndex(ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				falhas = append(falhas, err)
			}
			if c {
				criou++
			}
		}()
	}
	wg.Wait()
	if len(falhas) > 0 || criou != 1 {
		t.Fatalf("3 réplicas juntas: criou %d vezes, erros %v", criou, falhas)
	}
	if o, valido := estado(); !valido || o == oid {
		t.Fatal("o índice inválido não foi refeito")
	}
}

// Sem o índice (ausente ou inválido) a rodada não para: escolhe o mesmo pela
// consulta de janela.
func TestPromoteAgedSemIndice(t *testing.T) {
	s := novoBanco(t)
	ctx := context.Background()
	a, b := "a", "b"
	velha, nova := 30, 1
	for range 3 {
		novoJob(t, s, &a, 3, "available", &velha)
	}
	novoJob(t, s, &b, 2, "available", &velha)
	novoJob(t, s, &b, 2, "available", &nova)
	novoJob(t, s, nil, 3, "available", &velha)
	if _, err := s.Pool.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = to_regclass($1)`, agingIndex); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AgingIndexReady(ctx); err != nil || ok {
		t.Fatalf("índice inválido dado como pronto: %v %v", ok, err)
	}
	// Sem índice o skip-scan varreria a fila uma vez por cliente: a escolha é a janela.
	if !strings.Contains(agingChoice(false), "row_number()") || strings.Contains(agingChoice(false), "RECURSIVE") ||
		!strings.Contains(agingChoice(true), "RECURSIVE") {
		t.Fatal("agingChoice não troca de consulta conforme o índice")
	}
	if n, err := s.PromoteAged(ctx, 5*time.Minute, 2); err != nil || n != 4 { // 2 de a, 1 de b, 1 sem cliente
		t.Fatalf("com índice inválido: %d %v", n, err)
	}
	if _, err := s.Pool.Exec(ctx, `DROP INDEX `+agingIndex); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AgingIndexReady(ctx); err != nil || ok {
		t.Fatalf("índice ausente dado como pronto: %v %v", ok, err)
	}
	if n, err := s.PromoteAged(ctx, 5*time.Minute, 2); err != nil || n != 1 { // a última de a
		t.Fatalf("sem índice: %d %v", n, err)
	}
}
