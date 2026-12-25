-- +goose Up
-- Status final unknown (envio começou e o resultado nunca foi gravado) e o
-- tracestate W3C que chega junto do traceparent.
-- O CHECK novo entra NOT VALID: vale já para toda escrita, sem varrer a tabela
-- segurando o ACCESS EXCLUSIVE; a conferência das linhas antigas fica para a
-- 00010, que não bloqueia INSERT/UPDATE. Atrás de uma transação longa, o ALTER
-- desiste em 3 s em vez de enfileirar a escrita em messages enquanto espera.
SET LOCAL lock_timeout = '3s';
ALTER TABLE messages
    DROP CONSTRAINT messages_status_check,
    ADD CONSTRAINT messages_status_check CHECK (status IN ('queued', 'sent', 'failed', 'suppressed', 'unknown')) NOT VALID,
    ADD COLUMN tracestate text;

-- +goose Down
-- unknown vira failed (o motivo fica em error). O CHECK antigo volta NOT VALID,
-- como no Up, para não varrer a tabela segurando o ACCESS EXCLUSIVE.
SET LOCAL lock_timeout = '3s';
UPDATE messages SET status = 'failed' WHERE status = 'unknown';
ALTER TABLE messages
    DROP COLUMN tracestate,
    DROP CONSTRAINT messages_status_check,
    ADD CONSTRAINT messages_status_check CHECK (status IN ('queued', 'sent', 'failed', 'suppressed')) NOT VALID;
