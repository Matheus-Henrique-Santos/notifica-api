-- +goose NO TRANSACTION
-- Fila justa e sem mensagem presa (item NT-R3).
-- Sem transação para criar os índices com CONCURRENTLY (não bloqueia a escrita
-- em messages); as colunas novas são só metadado (sem varredura da tabela).

-- +goose Up
-- in_flight_since: marcado logo antes de chamar o provedor e limpo ao gravar o
-- resultado. Mensagem queued com a marca pode já ter saído (o provedor aceitou
-- e o processo ou o banco caiu): nem a nova tentativa nem a varredura reenviam.
-- requeued: quantas vezes a varredura recolocou a mensagem na fila (teto).
ALTER TABLE messages
    ADD COLUMN IF NOT EXISTS in_flight_since timestamptz,
    ADD COLUMN IF NOT EXISTS requeued integer NOT NULL DEFAULT 0;

-- Varredura (queued mais antigas) e fila acumulada por cliente (prioridade).
CREATE INDEX CONCURRENTLY IF NOT EXISTS messages_queued_updated_idx ON messages (updated_at) WHERE status = 'queued';
CREATE INDEX CONCURRENTLY IF NOT EXISTS messages_queued_client_idx ON messages (client_id, send_at) WHERE status = 'queued';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS messages_queued_client_idx;
DROP INDEX CONCURRENTLY IF EXISTS messages_queued_updated_idx;
ALTER TABLE messages DROP COLUMN IF EXISTS requeued, DROP COLUMN IF EXISTS in_flight_since;
