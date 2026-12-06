-- +goose Up
-- Clientes de API: cada sistema integrado tem a própria chave (só o hash fica aqui).
CREATE TABLE api_clients (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name        text        NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 100),
    key_prefix  text        NOT NULL,
    key_hash    bytea       NOT NULL UNIQUE CHECK (octet_length(key_hash) = 32),
    scopes      text[]      NOT NULL CHECK (cardinality(scopes) > 0),
    active      boolean     NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT now(),
    revoked_at  timestamptz,
    CHECK (active OR revoked_at IS NOT NULL)
);

-- +goose Down
DROP TABLE api_clients;
