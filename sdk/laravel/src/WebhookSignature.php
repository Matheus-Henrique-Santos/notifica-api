<?php

namespace NotificaApi\Laravel;

/**
 * Cabeçalho Notifica-Signature: "t=<unix>,v1=<hex HMAC-SHA256(segredo, "<t>.<corpo>")>".
 * Pode trazer mais de um v1 (rotação de segredo). Sempre confira o corpo CRU recebido
 * ($request->getContent()), não o JSON re-serializado.
 */
class WebhookSignature
{
    public const HEADER = 'Notifica-Signature';

    public static function sign(string $secret, string $rawBody, int $timestamp): string
    {
        return 't='.$timestamp.',v1='.hash_hmac('sha256', $timestamp.'.'.$rawBody, $secret);
    }

    /**
     * Devolve o evento decodificado ou lança InvalidWebhookSignature.
     *
     * @return array<string, mixed>
     */
    public static function verify(string $rawBody, ?string $header, string $secret, int $toleranceSeconds = 300, ?int $now = null): array
    {
        if ($secret === '') {
            throw new InvalidWebhookSignature('Segredo do webhook não configurado (NOTIFICA_API_WEBHOOK_SECRET).');
        }
        if ($header === null || $header === '') {
            throw new InvalidWebhookSignature('Cabeçalho Notifica-Signature ausente.');
        }

        $t = '';
        $assinaturas = [];
        foreach (explode(',', $header) as $parte) {
            [$chave, $valor] = array_pad(explode('=', $parte, 2), 2, '');
            $chave = trim($chave);
            if ($chave === 't') {
                $t = trim($valor);
            } elseif ($chave === 'v1') {
                $assinaturas[] = strtolower(trim($valor));
            }
        }
        if (! ctype_digit($t) || $assinaturas === []) {
            throw new InvalidWebhookSignature('Cabeçalho Notifica-Signature malformado.');
        }
        if (abs(($now ?? time()) - (int) $t) > $toleranceSeconds) {
            throw new InvalidWebhookSignature('Assinatura fora da janela de tempo aceita.');
        }
        $esperado = hash_hmac('sha256', $t.'.'.$rawBody, $secret);
        $confere = false;
        foreach ($assinaturas as $v1) {
            $confere = hash_equals($esperado, $v1) || $confere;
        }
        if (! $confere) {
            throw new InvalidWebhookSignature('Assinatura não confere.');
        }

        $evento = json_decode($rawBody, true);
        if (! is_array($evento)) {
            throw new InvalidWebhookSignature('Corpo do webhook não é JSON.');
        }

        return $evento;
    }
}
