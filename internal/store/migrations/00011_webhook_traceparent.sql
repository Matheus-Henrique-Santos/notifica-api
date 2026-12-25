-- +goose Up
-- Rastreio do evento (o da mensagem) em cada entrega de webhook: o worker abre
-- um trecho filho por tentativa e manda traceparent/tracestate ao receptor.
-- Colunas anuláveis sem default: só catálogo, sem reescrever a tabela.
SET LOCAL lock_timeout = '3s';
ALTER TABLE webhook_deliveries ADD COLUMN traceparent text, ADD COLUMN tracestate text;

-- +goose Down
SET LOCAL lock_timeout = '3s';
ALTER TABLE webhook_deliveries DROP COLUMN tracestate, DROP COLUMN traceparent;
