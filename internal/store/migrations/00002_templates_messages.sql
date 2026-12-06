-- +goose Up
-- Versões imutáveis de templates por cliente; a "atual" é a de maior versão.
CREATE TABLE templates (
    client_id   uuid        NOT NULL REFERENCES api_clients (id),
    name        text        NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    version     integer     NOT NULL CHECK (version > 0),
    subject     text        NOT NULL,
    body_text   text        NOT NULL,
    body_html   text        NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (client_id, name, version)
);

CREATE TABLE messages (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    client_id         uuid        NOT NULL REFERENCES api_clients (id),
    channel           text        NOT NULL CHECK (channel IN ('email')),
    recipient         text        NOT NULL,
    template_name     text        NOT NULL,
    template_version  integer     NOT NULL,
    data              jsonb       NOT NULL DEFAULT '{}',
    status            text        NOT NULL CHECK (status IN ('queued', 'sent', 'failed')),
    error             text        NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    sent_at           timestamptz,
    FOREIGN KEY (client_id, template_name, template_version) REFERENCES templates (client_id, name, version),
    CHECK ((status = 'sent') = (sent_at IS NOT NULL))
);

CREATE INDEX messages_client_created_idx ON messages (client_id, created_at DESC);

-- +goose Down
DROP TABLE messages;
DROP TABLE templates;
