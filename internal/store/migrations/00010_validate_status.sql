-- +goose Up
-- Confere as linhas antigas contra o CHECK da 00009. VALIDATE CONSTRAINT pega
-- só SHARE UPDATE EXCLUSIVE: leitura e escrita em messages seguem durante a varredura.
ALTER TABLE messages VALIDATE CONSTRAINT messages_status_check;

-- +goose Down
SELECT 1;
