# notifica-api-laravel

Pacote Laravel 12/13 da [notifica-api](../../README.md): cliente HTTP (`NotificaClient`) e middleware `notifica.webhook` que confere o `Notifica-Signature`.

## Instalação

Ainda não está no Packagist: aponte o Composer para o diretório (ou para o repositório).

```json
"repositories": [{ "type": "path", "url": "../notifica-api/sdk/laravel" }]
```

```bash
composer require matheus-henrique-santos/notifica-api-laravel:@dev
php artisan vendor:publish --tag=notifica-config   # opcional
```

`.env`:

```dotenv
NOTIFICA_API_URL=http://localhost:8090
NOTIFICA_API_KEY=nt_dev_matheus_123
NOTIFICA_API_WEBHOOK_SECRET=whsec_...   # devolvido ao criar o webhook
```

## Uso

```php
use NotificaApi\Laravel\NotificaClient;
use NotificaApi\Laravel\NotificaException;

$notifica = app(NotificaClient::class);

// Template versionado (conteúdo igual não cria versão nova)
$notifica->putTemplate('lembrete-revisao', [
    'subject' => 'Revisão do {{.placa}} amanhã',
    'text' => "Olá, {{.nome}}!\nPara não receber mais: {{.UnsubscribeURL}}",
]);

// Destinatário com preferências; o horário de silêncio vale no fuso dele
$notifica->upsertRecipient("cliente-{$cliente->id}", ['email' => $cliente->email, 'phone' => '+5511987654321']);
$notifica->setPreferences("cliente-{$cliente->id}", ['quiet_hours' => ['start' => '22:00', 'end' => '07:00']]);

try {
    // dedupe_key estável: o pedido pode ser repetido (inclusive após queda de conexão) sem enviar em dobro.
    $envio = $notifica->send([
        'channel' => 'email',
        'recipient' => "cliente-{$cliente->id}",
        'template' => 'lembrete-revisao',
        'data' => ['nome' => $cliente->nome, 'placa' => $veiculo->placa],
        'dedupe_key' => "os-{$ordem->id}-lembrete",
    ]);
    // $envio['message']['status']: queued (vai pela fila) ou suppressed (canal desligado pelo cliente)
} catch (NotificaException $e) {
    if ($e->errorCode === 'missing_variable') { /* faltou variável em data */ }
    if ($e->isRetryable()) { /* tente de novo mais tarde com a MESMA dedupe_key */ }
}
```

## Webhook de status

```php
$webhook = $notifica->createWebhook('https://seu-sistema/webhooks/notifica', ['message.sent', 'message.failed']);
// guarde $webhook['secret'] em NOTIFICA_API_WEBHOOK_SECRET: ele só aparece na criação

// routes/api.php (rotas de API não passam pelo CSRF)
Route::post('/webhooks/notifica', NotificaWebhookController::class)->middleware('notifica.webhook');

// No controller: o evento já conferido
$evento = $request->attributes->get('notifica_event'); // ['id', 'type' => 'message.failed', 'data' => ['id', 'status', 'error', 'dedupeKey', ...]]
```

Se a rota ficar em `routes/web.php`, exclua-a do CSRF (`->withoutMiddleware(\Illuminate\Foundation\Http\Middleware\ValidateCsrfToken::class)`). As entregas podem repetir: deduplique pelo `id` do evento.
