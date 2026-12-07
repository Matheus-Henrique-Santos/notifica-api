-- +goose Up
-- Fase F: webhooks de status para os sistemas clientes e confirmações da Meta.
CREATE TABLE webhooks (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    client_id   uuid        NOT NULL REFERENCES api_clients (id),
    url         text        NOT NULL CHECK (length(url) BETWEEN 1 AND 2048),
    events      text[]      NOT NULL CHECK (cardinality(events) > 0),
    secret      text        NOT NULL,
    active      boolean     NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX webhooks_client_active_idx ON webhooks (client_id) WHERE active;

-- Uma linha por (evento, webhook): nasce na transação que muda a mensagem.
CREATE TABLE webhook_deliveries (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    webhook_id        uuid        NOT NULL REFERENCES webhooks (id),
    event_id          uuid        NOT NULL,
    event_type        text        NOT NULL,
    payload           jsonb       NOT NULL,
    status            text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'failed')),
    attempts          integer     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_status_code  integer,
    last_error        text        NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    delivered_at      timestamptz,
    UNIQUE (webhook_id, event_id)
);
CREATE INDEX webhook_deliveries_webhook_idx ON webhook_deliveries (webhook_id, created_at DESC);

-- Confirmações do WhatsApp (entregue/lida) e busca pelo wamid.
ALTER TABLE messages
    ADD COLUMN delivered_at timestamptz,
    ADD COLUMN read_at      timestamptz;
CREATE INDEX messages_provider_id_idx ON messages (provider_message_id) WHERE provider_message_id IS NOT NULL;

-- A Meta pode recusar DEPOIS do envio (failed com sent_at preenchido): a regra
-- passa a ser só "sent exige sent_at".
-- +goose StatementBegin
DO $$
DECLARE c text;
BEGIN
    SELECT conname INTO c FROM pg_constraint
     WHERE conrelid = 'messages'::regclass AND contype = 'c'
       AND pg_get_constraintdef(oid) LIKE '%sent_at IS NOT NULL%';
    IF c IS NOT NULL THEN
        EXECUTE format('ALTER TABLE messages DROP CONSTRAINT %I', c);
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE messages ADD CONSTRAINT messages_sent_at_check CHECK (status <> 'sent' OR sent_at IS NOT NULL);

-- +goose Down
ALTER TABLE messages DROP CONSTRAINT messages_sent_at_check;
ALTER TABLE messages ADD CONSTRAINT messages_check CHECK ((status = 'sent') = (sent_at IS NOT NULL));
DROP INDEX messages_provider_id_idx;
ALTER TABLE messages DROP COLUMN delivered_at, DROP COLUMN read_at;
DROP TABLE webhook_deliveries;
DROP TABLE webhooks;
