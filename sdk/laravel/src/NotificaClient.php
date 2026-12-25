<?php

namespace NotificaApi\Laravel;

use Illuminate\Http\Client\ConnectionException;
use Illuminate\Http\Client\PendingRequest;
use Illuminate\Http\Client\RequestException;
use Illuminate\Http\Client\Response;
use Illuminate\Support\Facades\Http;

/**
 * Cliente fino da notifica-api. Devolve os arrays da API (como no OpenAPI em /docs) e transforma
 * erros problem+json em NotificaException com o código estável (missing_variable, unknown_template…).
 */
class NotificaClient
{
    public function __construct(
        private readonly string $baseUrl,
        private readonly string $apiKey,
        private readonly int $timeout = 15,
        private readonly int $retries = 2,
    ) {
    }

    /** @return array{id: string, name: string, scopes: list<string>} */
    public function me(): array
    {
        return $this->json('get', '/v1/me');
    }

    /**
     * Cria uma versão nova do template quando o conteúdo muda; conteúdo igual devolve a última
     * versão (created = false). Corpo em Go text/template: "Olá, {{.nome}}".
     *
     * @param  array{subject?: string, text?: string, html?: string, whatsapp?: array{name: string, language: string, params?: list<string>}}  $template
     * @return array{template: array<string, mixed>, created: bool}
     */
    public function putTemplate(string $name, array $template): array
    {
        $resposta = $this->request('put', '/v1/templates/'.rawurlencode($name), $template, idempotent: true);

        return ['template' => $resposta->json(), 'created' => $resposta->status() === 201];
    }

    public function getTemplate(string $name): array
    {
        return $this->json('get', '/v1/templates/'.rawurlencode($name));
    }

    /**
     * Enfileira a mensagem (status queued) ou devolve suppressed quando o destinatário desligou o
     * canal. Com dedupe_key (ex.: "os-123-lembrete") o pedido pode ser repetido com segurança,
     * inclusive após queda de conexão: a API devolve a mesma mensagem (replayed = true).
     *
     * @param  array{channel: 'email'|'whatsapp', to?: string, recipient?: string, template: string, data?: array<string, mixed>, dedupe_key?: string, send_at?: string}  $message
     * @return array{message: array<string, mixed>, replayed: bool}
     */
    public function send(array $message): array
    {
        $chave = isset($message['dedupe_key']) && $message['dedupe_key'] !== '' ? (string) $message['dedupe_key'] : null;
        $resposta = $this->call('post', '/v1/messages', $message, $chave !== null, $chave);

        return ['message' => $resposta->json(), 'replayed' => $resposta->header('Idempotent-Replayed') === 'true'];
    }

    public function getMessage(string $id): array
    {
        return $this->json('get', '/v1/messages/'.rawurlencode($id));
    }

    /**
     * @param  array{email?: string, phone?: string, timezone?: string}  $recipient
     * @return array{recipient: array<string, mixed>, created: bool}
     */
    public function upsertRecipient(string $externalId, array $recipient): array
    {
        $resposta = $this->request('put', '/v1/recipients/'.rawurlencode($externalId), $recipient, idempotent: true);

        return ['recipient' => $resposta->json(), 'created' => $resposta->status() === 201];
    }

    public function getRecipient(string $externalId): array
    {
        return $this->json('get', '/v1/recipients/'.rawurlencode($externalId));
    }

    /**
     * Atualização parcial: ['channels' => ['whatsapp' => false], 'quiet_hours' => ['start' => '22:00', 'end' => '07:00']].
     * 'quiet_hours' => null desliga o horário de silêncio.
     */
    public function setPreferences(string $externalId, array $preferences): array
    {
        return $this->json('post', '/v1/recipients/'.rawurlencode($externalId).'/preferences', $preferences);
    }

    /**
     * O segredo (whsec_…) só vem nesta resposta: guarde-o em NOTIFICA_API_WEBHOOK_SECRET.
     *
     * @param  list<string>  $events  message.sent, message.failed, message.suppressed, message.delivered, message.read, message.unknown
     */
    public function createWebhook(string $url, array $events): array
    {
        return $this->json('post', '/v1/webhooks', ['url' => $url, 'events' => $events]);
    }

    public function listWebhooks(): array
    {
        return $this->json('get', '/v1/webhooks')['data'];
    }

    public function deleteWebhook(string $id): void
    {
        $this->request('delete', '/v1/webhooks/'.rawurlencode($id));
    }

    public function listDeliveries(string $webhookId, ?int $limit = null): array
    {
        $query = $limit !== null ? ['limit' => $limit] : [];

        return $this->json('get', '/v1/webhooks/'.rawurlencode($webhookId).'/deliveries', $query)['data'];
    }

    /**
     * Novas tentativas em queda de conexão e 502/503/504, só quando o pedido é seguro de repetir:
     * leitura, PUT (idempotente por natureza) ou envio com dedupe_key.
     */
    private function http(bool $repeatable): PendingRequest
    {
        if ($this->apiKey === '') {
            throw new NotificaException(0, 'missing_api_key', 'Configure NOTIFICA_API_KEY.');
        }

        return Http::baseUrl(rtrim($this->baseUrl, '/'))
            ->withToken($this->apiKey)
            ->acceptJson()
            ->timeout($this->timeout)
            ->retry(
                $this->retries + 1,
                fn (int $tentativa) => 200 * $tentativa,
                fn ($e) => $repeatable && ($e instanceof ConnectionException
                    || ($e instanceof RequestException && in_array($e->response->status(), [502, 503, 504], true))),
                throw: false,
            );
    }

    private function json(string $method, string $path, array $body = []): array
    {
        return $this->request($method, $path, $body)->json() ?? [];
    }

    private function request(string $method, string $path, array $body = [], bool $idempotent = false): Response
    {
        return $this->call($method, $path, $body, $method === 'get' || $idempotent);
    }

    private function call(string $method, string $path, array $body, bool $repeatable, ?string $idempotencyKey = null): Response
    {
        $pendente = $this->http($repeatable);
        if ($idempotencyKey !== null) {
            $pendente = $pendente->withHeaders(['Idempotency-Key' => $idempotencyKey]);
        }
        $resposta = match ($method) {
            'get' => $pendente->get($path, $body),
            'delete' => $pendente->delete($path),
            default => $pendente->asJson()->send(strtoupper($method), $path, ['json' => (object) $body]),
        };
        if ($resposta->failed()) {
            $problema = $resposta->json();
            $problema = is_array($problema) ? $problema : [];

            throw new NotificaException(
                $resposta->status(),
                is_string($problema['code'] ?? null) ? $problema['code'] : 'http_error',
                is_string($problema['detail'] ?? null) ? $problema['detail'] : mb_substr($resposta->body(), 0, 300),
                $problema,
            );
        }

        return $resposta;
    }
}
