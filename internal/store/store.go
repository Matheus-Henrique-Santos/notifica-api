// Package store é o acesso ao PostgreSQL (pgx) e as migrations (goose, embutidas no binário).
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/apikey"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store guarda o pool de conexões.
type Store struct {
	Pool *pgxpool.Pool
	// deliveries agenda as entregas de webhook criadas numa transação (a fila
	// liga isso em queue.New); nil = ficam pending sem envio (testes do store).
	deliveries DeliveryScheduler
}

// Open cria o pool (as conexões abrem sob demanda).
func Open(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("store: abrir pool: %w", err)
	}
	return &Store{Pool: pool}, nil
}

// Close fecha o pool.
func (s *Store) Close() { s.Pool.Close() }

// Ping confere se o banco responde.
func (s *Store) Ping(ctx context.Context) error { return s.Pool.Ping(ctx) }

// WaitReady tenta o ping até o prazo (o banco pode subir depois do serviço).
func (s *Store) WaitReady(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		err := s.Ping(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("store: banco indisponível após %s: %w", timeout, err)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Migrate aplica as migrations pendentes e devolve quantas rodaram.
func (s *Store) Migrate(ctx context.Context) (int, error) {
	db := stdlib.OpenDBFromPool(s.Pool)
	defer db.Close()
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return 0, err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, sub)
	if err != nil {
		return 0, fmt.Errorf("store: migrations: %w", err)
	}
	results, err := provider.Up(ctx)
	if err != nil {
		return 0, fmt.Errorf("store: migrations: %w", err)
	}
	// Tabelas da fila (River) no mesmo banco: o job nasce na transação da mensagem.
	migrator, err := rivermigrate.New(riverpgxv5.New(s.Pool), nil)
	if err != nil {
		return 0, fmt.Errorf("store: migrations da fila: %w", err)
	}
	res, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	if err != nil {
		return 0, fmt.Errorf("store: migrations da fila: %w", err)
	}
	if err := s.ensureAgingIndex(ctx); err != nil {
		return 0, fmt.Errorf("store: índice do envelhecimento: %w", err)
	}
	return len(results) + len(res.Versions), nil
}

// ClientByKeyHash devolve o cliente ativo dono da chave, ou clients.ErrNotFound.
func (s *Store) ClientByKeyHash(ctx context.Context, hash []byte) (clients.Client, error) {
	var c clients.Client
	err := s.Pool.QueryRow(ctx,
		`SELECT id::text, name, scopes FROM api_clients WHERE key_hash = $1 AND active`,
		hash,
	).Scan(&c.ID, &c.Name, &c.Scopes)
	if errors.Is(err, pgx.ErrNoRows) {
		return clients.Client{}, clients.ErrNotFound
	}
	if err != nil {
		return clients.Client{}, fmt.Errorf("store: buscar cliente: %w", err)
	}
	return c, nil
}

// CreateClient cria um cliente com chave nova e devolve a chave em claro (única vez).
func (s *Store) CreateClient(ctx context.Context, name string, scopes []string) (clients.Client, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return clients.Client{}, "", errors.New("store: nome do cliente deve ter de 1 a 100 caracteres")
	}
	if !clients.ValidScopes(scopes) {
		return clients.Client{}, "", fmt.Errorf("store: escopos inválidos %v (aceitos: %v)", scopes, clients.AllScopes)
	}
	key, err := apikey.Generate()
	if err != nil {
		return clients.Client{}, "", err
	}
	c := clients.Client{Name: name, Scopes: scopes}
	err = s.Pool.QueryRow(ctx,
		`INSERT INTO api_clients (name, key_prefix, key_hash, scopes) VALUES ($1, $2, $3, $4) RETURNING id::text`,
		name, apikey.Display(key), apikey.Hash(key), scopes,
	).Scan(&c.ID)
	if err != nil {
		return clients.Client{}, "", fmt.Errorf("store: criar cliente: %w", err)
	}
	return c, key, nil
}

// EnsureDevClient cria (uma vez) o cliente de desenvolvimento "Matheus" com a chave dada.
// Devolve true se criou agora. Quem chama garante que não é produção.
func (s *Store) EnsureDevClient(ctx context.Context, key string) (bool, error) {
	if err := apikey.Validate(key); err != nil {
		return false, err
	}
	tag, err := s.Pool.Exec(ctx,
		`INSERT INTO api_clients (name, key_prefix, key_hash, scopes) VALUES ('Matheus', $1, $2, $3)
		 ON CONFLICT (key_hash) DO NOTHING`,
		apikey.Display(key), apikey.Hash(key), clients.AllScopes,
	)
	if err != nil {
		return false, fmt.Errorf("store: seed do cliente dev: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// QueueJobs conta os jobs pendentes por tipo e estado (métrica de fila). Só
// estados ativos: o índice de busca do River começa por state.
func (s *Store) QueueJobs(ctx context.Context) (map[[2]string]int, error) {
	rows, err := s.Pool.Query(ctx,
		`SELECT kind, state::text, count(*) FROM river_job
		 WHERE state IN ('available', 'scheduled', 'running', 'retryable')
		 GROUP BY kind, state`)
	if err != nil {
		return nil, fmt.Errorf("store: contar fila: %w", err)
	}
	defer rows.Close()
	out := map[[2]string]int{}
	for rows.Next() {
		var kind, state string
		var n int
		if err := rows.Scan(&kind, &state, &n); err != nil {
			return nil, err
		}
		out[[2]string{kind, state}] = n
	}
	return out, rows.Err()
}
