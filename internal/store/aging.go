package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ReadyAtKey é a chave, no metadata do job de envio, do instante (microssegundos
// desde 1970, relógio do banco) em que a mensagem ficou pronta para sair. A
// espera do envelhecimento conta daí, e não do scheduled_at: o snooze de quem
// passou do teto do cliente reescreve o scheduled_at, e a espera recomeçaria.
// Inteiro em jsonb (e não texto de data): a comparação no índice é imutável e
// um valor estranho nunca derruba uma inserção.
const ReadyAtKey = "ready_at_us"

// agingIndex apoia a rodada de envelhecimento: só os envios de prioridade menor
// prontos (some do índice quando sobe para 1 ou sai de available), por cliente e
// por espera. Job sem a marca (gravado antes desta versão) conta como 0: o mais
// antigo, e sobe na primeira rodada (dentro do teto por cliente). Na ordem do
// jsonb, marca de texto ou null também conta como a mais antiga; booleano,
// objeto ou lista, como mais nova que qualquer número (só com metadata corrompido).
const (
	agingIndex     = "river_job_aging_v1_idx" // nome versionado: mudou a definição → nome novo (IF NOT EXISTS não compara)
	agingPredicate = `state = 'available' AND queue = 'default' AND kind = 'send_message' AND priority > 1`
	agingReady     = `coalesce(metadata->'` + ReadyAtKey + `', '0'::jsonb)`
)

// agingCandidates escolhe, para cada cliente, até $2 envios de prioridade menor
// prontos desde antes de $1 (jsonb com microssegundos), os mais antigos dele.
// Percorre o índice pulando de cliente em cliente (skip-scan recursivo: uma
// descida por cliente com envio de prioridade menor, nunca a fila inteira) e,
// por cliente, lê só as primeiras linhas na ordem da espera. Jobs sem cliente
// (anteriores ao teto por cliente) formam um grupo próprio.
const agingCandidates = `
clientes(id) AS (
    (SELECT args->>'client_id' FROM river_job
      WHERE ` + agingPredicate + ` AND args->>'client_id' IS NOT NULL
      ORDER BY args->>'client_id' LIMIT 1)
  UNION ALL
    SELECT (SELECT args->>'client_id' FROM river_job
             WHERE ` + agingPredicate + ` AND args->>'client_id' > c.id
             ORDER BY args->>'client_id' LIMIT 1)
      FROM clientes c WHERE c.id IS NOT NULL
),
envelhecidos(id) AS (
    SELECT e.id FROM clientes c CROSS JOIN LATERAL (
        SELECT id FROM river_job
         WHERE ` + agingPredicate + ` AND args->>'client_id' = c.id AND ` + agingReady + ` <= $1::jsonb
         ORDER BY args->>'client_id', ` + agingReady + `, id LIMIT $2) e
  UNION ALL
    (SELECT id FROM river_job
      WHERE ` + agingPredicate + ` AND args->>'client_id' IS NULL AND ` + agingReady + ` <= $1::jsonb
      ORDER BY args->>'client_id', ` + agingReady + `, id LIMIT $2)
)`

// agingWindow é a mesma escolha de agingCandidates por janela sobre todos os
// envios de prioridade menor prontos (lê e ordena a fila inteira): só para
// quando o índice ainda não existe ou ficou inválido. Sem o índice, o skip-scan
// varreria a fila uma vez por cliente.
const agingWindow = `
envelhecidos(id) AS (
    SELECT id FROM (
        SELECT id, row_number() OVER (PARTITION BY args->>'client_id' ORDER BY ` + agingReady + `, id) AS n
          FROM river_job
         WHERE ` + agingPredicate + ` AND ` + agingReady + ` <= $1::jsonb) t
     WHERE n <= $2
)`

// agingChoice escolhe a consulta da rodada: skip-scan pelo índice, ou a janela
// sobre a fila inteira quando o índice não está pronto.
func agingChoice(indexed bool) string {
	if indexed {
		return `RECURSIVE ` + agingCandidates
	}
	return agingWindow
}

// AgingIndexReady diz se o índice da rodada de envelhecimento existe e é válido.
func (s *Store) AgingIndexReady(ctx context.Context) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, agingIndexValid, agingIndex).Scan(&ok)
	return ok, err
}

const agingIndexValid = `SELECT coalesce((SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)), false)`

// PromoteAged sobe para a prioridade 1 os envios de prioridade menor prontos há
// mais que age (desde a marca ReadyAtKey: a hora em que entraram na fila, a hora
// pedida no agendamento ou o fim do horário de silêncio; o snooze do teto do
// cliente e as novas tentativas não zeram a espera). Por rodada sobem no máximo
// perClient de cada cliente, os mais antigos dele: quem despejou milhares
// envelhece aos poucos e não passa na frente de todo mundo de uma vez. Devolve
// quantos subiram (0 se outra réplica está no meio de uma rodada).
func (s *Store) PromoteAged(ctx context.Context, age time.Duration, perClient int) (int64, error) {
	var n int64
	// Uma rodada por vez entre as réplicas (troca de líder, fila de manutenção
	// atrasada): duas juntas subiriam o dobro por cliente.
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var (
			ok, indexed bool
			cutoff      []byte
		)
		if err := tx.QueryRow(ctx,
			`SELECT pg_try_advisory_xact_lock(hashtextextended('notifica/age-priorities', 0)),
			        to_jsonb((extract(epoch FROM now() - make_interval(secs => $1)) * 1000000)::bigint),
			        coalesce((SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($2)), false)`,
			age.Seconds(), agingIndex).Scan(&ok, &cutoff, &indexed); err != nil || !ok {
			return err
		}
		escolha := agingChoice(indexed)
		// A linha pode ter sido pega (running) ou subido entre a escolha e a
		// gravação: a condição repetida no UPDATE é conferida de novo nela.
		tag, err := tx.Exec(ctx, `WITH `+escolha+`
			UPDATE river_job j SET priority = 1 FROM envelhecidos e
			 WHERE j.id = e.id AND j.state = 'available' AND j.priority > 1`, cutoff, perClient)
		n = tag.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("store: envelhecer prioridades: %w", err)
	}
	return n, nil
}

// EnsureAgingIndex cria o índice da rodada de envelhecimento. Roda depois das
// migrations do River (a tabela river_job é dele, e o goose roda antes) e fora
// do caminho da subida: a rodada funciona sem o índice, só mais devagar. Com
// CONCURRENTLY, para não parar as inserções na fila. Uma criação interrompida
// (subida cancelada, réplica derrubada) deixa o índice inválido, que o
// planejador ignora e IF NOT EXISTS não refaz: aqui ele é derrubado e criado de
// novo. Só uma réplica por vez, por trava de sessão TENTADA (esperar numa
// consulta seguraria um snapshot, e o CONCURRENTLY da outra réplica esperaria
// por ela: deadlock); quem não pega a trava segue sem fazer nada. Jobs sem a
// marca (de antes desta versão, ou gravados por uma réplica antiga durante a
// troca) não são reescritos: contam como os mais antigos (ver agingReady).
// Devolve se criou o índice agora.
func (s *Store) EnsureAgingIndex(ctx context.Context) (bool, error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('notifica/aging-index', 0))`).Scan(&ok); err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended('notifica/aging-index', 0))`)
	}()

	var valid *bool
	err = conn.QueryRow(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, agingIndex).Scan(&valid)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if valid != nil && *valid {
		return false, nil
	}
	if valid != nil { // existe, mas inválido
		if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+agingIndex); err != nil {
			return false, fmt.Errorf("store: derrubar índice inválido do envelhecimento: %w", err)
		}
	}
	if _, err := conn.Exec(ctx, `CREATE INDEX CONCURRENTLY IF NOT EXISTS `+agingIndex+`
		ON river_job ((args->>'client_id'), (`+agingReady+`), id) WHERE `+agingPredicate); err != nil {
		return false, fmt.Errorf("store: criar índice do envelhecimento: %w", err)
	}
	return true, nil
}
