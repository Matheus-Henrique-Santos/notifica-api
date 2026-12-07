<?php

namespace NotificaApi\Laravel;

use RuntimeException;

/** Resposta de erro da notifica-api (application/problem+json) com o código estável da API. */
class NotificaException extends RuntimeException
{
    /** @param array<string, mixed> $body */
    public function __construct(
        public readonly int $status,
        public readonly string $errorCode,
        public readonly string $detail,
        public readonly array $body = [],
    ) {
        parent::__construct("notifica-api {$status} {$errorCode}: {$detail}", $status);
    }

    /** Vale tentar de novo mais tarde (serviço fora)? Repita com a MESMA dedupe_key. */
    public function isRetryable(): bool
    {
        return in_array($this->status, [429, 502, 503, 504], true);
    }
}
