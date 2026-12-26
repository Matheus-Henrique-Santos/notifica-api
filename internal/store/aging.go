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
// por espera. Job sem a marca (gravado antes desta versão) conta como 0: o mais antigo.
const (
	agingIndex     = "river_job_aging_idx"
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
			ok     bool
			cutoff []byte
		)
		if err := tx.QueryRow(ctx,
			`SELECT pg_try_advisory_xact_lock(hashtextextended('notifica/age-priorities', 0)),
			        to_jsonb((extract(epoch FROM now() - make_interval(secs => $1)) * 1000000)::bigint)`,
			age.Seconds()).Scan(&ok, &cutoff); err != nil || !ok {
			return err
		}
		// A linha pode ter sido pega (running) ou subido entre a escolha e a
		// gravação: a condição repetida no UPDATE é conferida de novo nela.
		tag, err := tx.Exec(ctx, `WITH RECURSIVE `+agingCandidates+`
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

// ensureAgingIndex cria o índice da rodada de envelhecimento depois das
// migrations do River (a tabela river_job é dele, e o goose roda antes). Com
// CONCURRENTLY, para não parar as inserções na fila; uma criação interrompida
// deixa o índice inválido (o planejador o ignora e IF NOT EXISTS não refaz):
// aqui ele é derrubado e criado de novo. Na primeira vez os jobs pendentes de
// antes desta versão ganham a marca a partir do scheduled_at. Trava de sessão:
// duas réplicas subindo juntas não derrubam o índice que a outra está criando.
func (s *Store) ensureAgingIndex(ctx context.Context) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended('notifica/aging-index', 0))`); err != nil {
		return err
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended('notifica/aging-index', 0))`)
	}()

	var valid *bool
	err = conn.QueryRow(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, agingIndex).Scan(&valid)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if valid != nil && *valid {
		return nil
	}
	if _, err := conn.Exec(ctx, `UPDATE river_job
		   SET metadata = metadata || jsonb_build_object('`+ReadyAtKey+`', (extract(epoch FROM scheduled_at) * 1000000)::bigint)
		 WHERE kind = 'send_message' AND state IN ('available', 'scheduled', 'retryable') AND NOT metadata ? '`+ReadyAtKey+`'`); err != nil {
		return fmt.Errorf("marcar jobs antigos: %w", err)
	}
	if valid != nil { // existe, mas inválido
		if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+agingIndex); err != nil {
			return fmt.Errorf("derrubar índice inválido: %w", err)
		}
	}
	if _, err := conn.Exec(ctx, `CREATE INDEX CONCURRENTLY IF NOT EXISTS `+agingIndex+`
		ON river_job ((args->>'client_id'), (`+agingReady+`), id) WHERE `+agingPredicate); err != nil {
		return fmt.Errorf("criar índice: %w", err)
	}
	return nil
}
