# @notifica-api/client

Cliente TypeScript da [notifica-api](../../README.md), sem dependências: usa `fetch` e Web Crypto do runtime (Node 20+, Bun, Deno, edge).

## Instalação

Ainda não está no npm: gere o `dist` e instale a partir do diretório.

```bash
git clone https://github.com/Matheus-Henrique-Santos/notifica-api.git
cd notifica-api/sdk/typescript && npm ci && npm run build
cd ../../../seu-projeto && npm install ../notifica-api/sdk/typescript
```

## Uso

```ts
import { Notifica, NotificaError } from '@notifica-api/client';

const notifica = new Notifica({ apiKey: process.env.NOTIFICA_KEY!, baseUrl: 'http://localhost:8090' });

// Template versionado (idempotente: conteúdo igual não cria versão nova)
await notifica.putTemplate('lembrete-revisao', {
  subject: 'Revisão do {{.placa}} amanhã',
  text: 'Olá, {{.nome}}! Para não receber mais: {{.UnsubscribeURL}}',
  whatsapp: { name: 'lembrete_revisao', language: 'pt_BR', params: ['{{.nome}}', '{{.placa}}'] },
});

// Destinatário com preferências e horário de silêncio (no fuso dele)
await notifica.upsertRecipient('cliente-42', { email: 'ana@exemplo.com', phone: '+5511987654321' });
await notifica.setPreferences('cliente-42', { quiet_hours: { start: '22:00', end: '07:00' } });

try {
  // dedupe_key estável: repetir após timeout não envia em dobro (replayed = true)
  const { message, replayed } = await notifica.send({
    channel: 'email',
    recipient: 'cliente-42',
    template: 'lembrete-revisao',
    data: { nome: 'Ana', placa: 'ABC1D23' },
    dedupe_key: 'os-42-lembrete',
  });
  // message.status: queued (vai pela fila) ou suppressed (o cliente desligou o canal)
} catch (e) {
  if (e instanceof NotificaError && e.code === 'missing_variable') {/* faltou variável no data */}
  if (e instanceof NotificaError && e.retryable) {/* tente de novo com a MESMA dedupe_key */}
}
```

## Webhook de status

```ts
import { verifyWebhook, WebhookSignatureError } from '@notifica-api/client';

const { secret } = await notifica.createWebhook('https://seu-sistema/webhooks/notifica', ['message.sent', 'message.failed']);
// guarde o secret (whsec_…): ele só aparece na criação

// Express: use o corpo CRU (express.raw), não o JSON re-serializado.
app.post('/webhooks/notifica', express.raw({ type: 'application/json' }), async (req, res) => {
  try {
    const evento = await verifyWebhook(req.body.toString('utf8'), req.header('notifica-signature'), process.env.NOTIFICA_WEBHOOK_SECRET!);
    // evento.type: message.sent | message.failed | message.suppressed | message.delivered | message.read | message.unknown
    // As entregas podem repetir: deduplique por evento.id.
    res.sendStatus(204);
  } catch (e) {
    res.sendStatus(e instanceof WebhookSignatureError ? 400 : 500);
  }
});
```
