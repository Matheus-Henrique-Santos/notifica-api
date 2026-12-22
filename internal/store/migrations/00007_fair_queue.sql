-- +goose Up
-- Fila justa e sem mensagem presa (item NT-R3).
-- in_flight_since: marcado logo antes de chamar o provedor e limpo ao gravar o
-- resultado. Mensagem queued com a marca e sem job vivo pode já ter saído (o
-- provedor aceitou e o banco caiu): a varredura não a reenvia.
-- requeued: quantas vezes a varredura recolocou a mensagem na fila (teto).
ALTER TABLE messages
    ADD COLUMN in_flight_since timestamptz,
    ADD COLUMN requeued integer NOT NULL DEFAULT 0 CHECK (requeued >= 0);

-- Varredura (queued mais antigas) e fila acumulada por cliente (prioridade).
CREATE INDEX messages_queued_updated_idx ON messages (updated_at) WHERE status = 'queued';
CREATE INDEX messages_queued_client_idx ON messages (client_id, send_at) WHERE status = 'queued';

-- +goose Down
DROP INDEX messages_queued_client_idx;
DROP INDEX messages_queued_updated_idx;
ALTER TABLE messages DROP COLUMN requeued, DROP COLUMN in_flight_since;
