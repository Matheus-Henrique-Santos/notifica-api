-- +goose Up
-- Fase C: envio assíncrono pela fila (River). A mensagem e o job nascem na mesma
-- transação; dedupe_key evita envio duplicado quando o cliente repete o pedido.
ALTER TABLE messages
    ADD COLUMN dedupe_key text CHECK (dedupe_key IS NULL OR length(dedupe_key) BETWEEN 1 AND 128),
    ADD COLUMN send_at    timestamptz,
    ADD COLUMN attempts   integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();

CREATE UNIQUE INDEX messages_client_dedupe_key ON messages (client_id, dedupe_key) WHERE dedupe_key IS NOT NULL;

-- +goose Down
DROP INDEX messages_client_dedupe_key;
ALTER TABLE messages DROP COLUMN dedupe_key, DROP COLUMN send_at, DROP COLUMN attempts, DROP COLUMN updated_at;
