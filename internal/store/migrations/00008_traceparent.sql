-- +goose Up
-- Contexto de rastreio W3C (traceparent) do pedido que criou a mensagem: o
-- worker continua o mesmo rastreio no envio. Coluna nova, anulável e sem
-- default nem CHECK: o ALTER só mexe no catálogo, sem varrer nem reescrever a
-- tabela (o valor é sempre gerado pelo próprio serviço, com 55 caracteres).
-- O ALTER pede ACCESS EXCLUSIVE: atrás de uma transação longa, desiste em 3 s
-- em vez de enfileirar todo INSERT/UPDATE de messages enquanto espera.
SET LOCAL lock_timeout = '3s';
ALTER TABLE messages ADD COLUMN traceparent text;

-- +goose Down
ALTER TABLE messages DROP COLUMN traceparent;
