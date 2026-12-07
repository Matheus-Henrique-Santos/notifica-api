-- +goose Up
-- Fase D: destinatários por cliente, preferências de canal e horário de silêncio.
CREATE TABLE recipients (
    client_id         uuid        NOT NULL REFERENCES api_clients (id),
    external_id       text        NOT NULL CHECK (length(external_id) BETWEEN 1 AND 128),
    email             text        NOT NULL DEFAULT '',
    phone             text        NOT NULL DEFAULT '' CHECK (phone = '' OR phone ~ '^\+[1-9][0-9]{7,14}$'),
    timezone          text        NOT NULL DEFAULT 'America/Sao_Paulo',
    email_enabled     boolean     NOT NULL DEFAULT true,
    whatsapp_enabled  boolean     NOT NULL DEFAULT true,
    push_enabled      boolean     NOT NULL DEFAULT true,
    quiet_start       smallint    CHECK (quiet_start BETWEEN 0 AND 1439),
    quiet_end         smallint    CHECK (quiet_end BETWEEN 0 AND 1439),
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (client_id, external_id),
    CHECK ((quiet_start IS NULL) = (quiet_end IS NULL))
);

ALTER TABLE messages ADD COLUMN recipient_external_id text;
ALTER TABLE messages DROP CONSTRAINT messages_status_check;
ALTER TABLE messages ADD CONSTRAINT messages_status_check CHECK (status IN ('queued', 'sent', 'failed', 'suppressed'));

-- +goose Down
ALTER TABLE messages DROP CONSTRAINT messages_status_check;
ALTER TABLE messages ADD CONSTRAINT messages_status_check CHECK (status IN ('queued', 'sent', 'failed'));
ALTER TABLE messages DROP COLUMN recipient_external_id;
DROP TABLE recipients;
