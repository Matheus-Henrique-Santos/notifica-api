-- +goose Up
-- Fase E: canal WhatsApp (Cloud API da Meta).
-- Template pode ter a parte do WhatsApp: nome/idioma do template aprovado na Meta
-- e os parâmetros do corpo (text/template sobre os dados da mensagem).
ALTER TABLE templates
    ADD COLUMN wa_name     text  NOT NULL DEFAULT '',
    ADD COLUMN wa_language text  NOT NULL DEFAULT '',
    ADD COLUMN wa_params   jsonb NOT NULL DEFAULT '[]';

ALTER TABLE messages DROP CONSTRAINT messages_channel_check;
ALTER TABLE messages ADD CONSTRAINT messages_channel_check CHECK (channel IN ('email', 'whatsapp'));
-- Id da mensagem no provedor (wamid), para casar com os status que a Meta devolve.
ALTER TABLE messages ADD COLUMN provider_message_id text;

-- Número remetente de cada cliente; o token fica cifrado (AES-256-GCM com a chave do servidor).
CREATE TABLE whatsapp_accounts (
    client_id        uuid        PRIMARY KEY REFERENCES api_clients (id),
    phone_number_id  text        NOT NULL,
    token_sealed     text        NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- Caixa de saída do driver fake (WHATSAPP_DRIVER=fake, dev e CI).
CREATE TABLE whatsapp_dev_outbox (
    id          bigserial   PRIMARY KEY,
    client_id   uuid        NOT NULL REFERENCES api_clients (id),
    message_id  uuid        NOT NULL REFERENCES messages (id),
    recipient   text        NOT NULL,
    template    text        NOT NULL,
    language    text        NOT NULL,
    params      jsonb       NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX whatsapp_dev_outbox_client_idx ON whatsapp_dev_outbox (client_id, id DESC);

-- +goose Down
DROP TABLE whatsapp_dev_outbox;
DROP TABLE whatsapp_accounts;
ALTER TABLE messages DROP COLUMN provider_message_id;
ALTER TABLE messages DROP CONSTRAINT messages_channel_check;
ALTER TABLE messages ADD CONSTRAINT messages_channel_check CHECK (channel IN ('email'));
ALTER TABLE templates DROP COLUMN wa_params, DROP COLUMN wa_language, DROP COLUMN wa_name;
