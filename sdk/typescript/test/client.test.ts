import { describe, expect, it } from 'vitest';
import { Notifica, NotificaError, signWebhook, verifyWebhook, WebhookSignatureError } from '../src/index.js';

interface Chamada {
  method: string;
  url: string;
  headers: Record<string, string>;
  body: unknown;
}

/** fetch falso: registra a chamada e devolve a resposta da fila. */
function fakeFetch(respostas: Array<{ status: number; body?: unknown; headers?: Record<string, string>; raw?: string }>) {
  const chamadas: Chamada[] = [];
  const impl = (async (url: string, init: RequestInit) => {
    chamadas.push({
      method: String(init.method),
      url,
      headers: init.headers as Record<string, string>,
      body: init.body ? JSON.parse(String(init.body)) : undefined,
    });
    const r = respostas.shift()!;
    const corpo = r.status === 204 ? null : (r.raw ?? JSON.stringify(r.body ?? {}));
    return new Response(corpo, {
      status: r.status,
      headers: { 'content-type': r.status >= 400 ? 'application/problem+json' : 'application/json', ...(r.headers ?? {}) },
    });
  }) as unknown as typeof fetch;
  return { impl, chamadas };
}

const mensagem = {
  id: '11111111-1111-1111-1111-111111111111',
  channel: 'email',
  to: 'ana@exemplo.com',
  template: 'lembrete',
  templateVersion: 1,
  status: 'queued',
  dedupeKey: 'os-42',
  attempts: 0,
  createdAt: '2026-12-07T06:00:00Z',
};

describe('Notifica', () => {
  it('envia a mensagem com a chave, o corpo do contrato e devolve replayed', async () => {
    const { impl, chamadas } = fakeFetch([
      { status: 202, body: mensagem },
      { status: 200, body: mensagem, headers: { 'idempotent-replayed': 'true' } },
    ]);
    const n = new Notifica({ apiKey: 'nt_dev_matheus_123', baseUrl: 'http://notifica:8090/', fetch: impl });
    const entrada = { channel: 'email', to: 'ana@exemplo.com', template: 'lembrete', data: { nome: 'Ana' }, dedupe_key: 'os-42' } as const;

    const primeira = await n.send(entrada);
    expect(primeira).toEqual({ message: mensagem, replayed: false });
    expect(chamadas[0]).toMatchObject({ method: 'POST', url: 'http://notifica:8090/v1/messages', body: entrada });
    expect(chamadas[0]!.headers.authorization).toBe('Bearer nt_dev_matheus_123');
    expect(chamadas[0]!.headers['content-type']).toBe('application/json');

    expect((await n.send(entrada)).replayed).toBe(true);
  });

  it('converte problem+json em NotificaError com code e detail', async () => {
    const { impl } = fakeFetch([
      { status: 422, body: { type: 'about:blank', title: 'Unprocessable Entity', status: 422, code: 'missing_variable', detail: 'falta {{.nome}}' } },
      { status: 503, raw: '<html>gateway</html>' },
    ]);
    const n = new Notifica({ apiKey: 'nt_x', fetch: impl });
    const erro = await n.send({ channel: 'email', to: 'a@b.com', template: 't' }).catch((e: unknown) => e);
    expect(erro).toBeInstanceOf(NotificaError);
    expect(erro).toMatchObject({ status: 422, code: 'missing_variable', detail: 'falta {{.nome}}', retryable: false });

    const indisponivel = await n.getMessage('x').catch((e: unknown) => e);
    expect(indisponivel).toMatchObject({ status: 503, code: 'http_error', detail: '<html>gateway</html>', retryable: true });
  });

  it('templates, destinatários e preferências usam os caminhos e status certos', async () => {
    const tpl = { name: 'lembrete', version: 2, subject: 'Oi', text: 'Olá', createdAt: '2026-12-07T06:00:00Z' };
    const rec = {
      external_id: 'cliente/42',
      email: 'bia@exemplo.com',
      timezone: 'America/Sao_Paulo',
      channels: { email: true, whatsapp: false, push: true },
      quiet_hours: { start: '22:00', end: '07:00' },
      createdAt: 'x',
      updatedAt: 'y',
    };
    const { impl, chamadas } = fakeFetch([
      { status: 201, body: tpl },
      { status: 200, body: tpl },
      { status: 201, body: rec },
      { status: 200, body: rec },
    ]);
    const n = new Notifica({ apiKey: 'nt_x', fetch: impl });

    expect((await n.putTemplate('lembrete', { subject: 'Oi', text: 'Olá' })).created).toBe(true);
    expect((await n.putTemplate('lembrete', { subject: 'Oi', text: 'Olá' })).created).toBe(false);
    expect((await n.upsertRecipient('cliente/42', { email: 'bia@exemplo.com' })).created).toBe(true);
    await n.setPreferences('cliente/42', { channels: { whatsapp: false }, quiet_hours: { start: '22:00', end: '07:00' } });

    expect(chamadas.map((c) => `${c.method} ${c.url}`)).toEqual([
      'PUT http://localhost:8090/v1/templates/lembrete',
      'PUT http://localhost:8090/v1/templates/lembrete',
      'PUT http://localhost:8090/v1/recipients/cliente%2F42',
      'POST http://localhost:8090/v1/recipients/cliente%2F42/preferences',
    ]);
  });

  it('webhooks: cria, lista, remove (204) e lê entregas com limite', async () => {
    const wh = { id: 'w1', url: 'https://torque.exemplo.com/h', events: ['message.sent'], secret: 'whsec_abc', createdAt: 'x' };
    const { impl, chamadas } = fakeFetch([
      { status: 201, body: wh },
      { status: 200, body: { data: [{ ...wh, secret: undefined }] } },
      { status: 200, body: { data: [] } },
      { status: 204 },
    ]);
    const n = new Notifica({ apiKey: 'nt_x', fetch: impl });
    expect((await n.createWebhook(wh.url, ['message.sent'])).secret).toBe('whsec_abc');
    expect(await n.listWebhooks()).toHaveLength(1);
    expect(await n.listDeliveries('w1', 10)).toEqual([]);
    await expect(n.deleteWebhook('w1')).resolves.toBeUndefined();
    expect(chamadas[0]!.body).toEqual({ url: wh.url, events: ['message.sent'] });
    expect(chamadas[2]!.url).toBe('http://localhost:8090/v1/webhooks/w1/deliveries?limit=10');
    expect(chamadas[3]!.method).toBe('DELETE');
  });

  it('exige apiKey', () => {
    expect(() => new Notifica({ apiKey: '' })).toThrow(/apiKey/);
  });
});

describe('verifyWebhook', () => {
  // Mesmo vetor travado no servidor (internal/webhooks TestSignVetorConhecido).
  const corpo = '{"id":"evt_1"}';
  const header = 't=1700000000,v1=31990b21db6e691e9d06119b035ae03281fc33a6ed6d5da88dd09b6b93d6859e';
  const agora = () => 1_700_000_000_000;

  it('assina exatamente como o servidor Go', async () => {
    expect(await signWebhook('whsec_teste', corpo, 1_700_000_000)).toBe(header);
  });

  it('aceita a assinatura do servidor e devolve o evento', async () => {
    await expect(verifyWebhook(corpo, header, 'whsec_teste', { now: agora })).resolves.toEqual({ id: 'evt_1' });
  });

  it('aceita quando um dos v1 confere (rotação de segredo)', async () => {
    const duplo = header.replace('v1=', 'v1=00ff,v1=');
    await expect(verifyWebhook(corpo, duplo, 'whsec_teste', { now: agora })).resolves.toEqual({ id: 'evt_1' });
  });

  it('recusa corpo alterado, segredo errado, cabeçalho ausente ou malformado e timestamp velho', async () => {
    const casos: Array<[string, string | undefined, string, () => number]> = [
      ['{"id":"evt_2"}', header, 'whsec_teste', agora],
      [corpo, header, 'whsec_outro', agora],
      [corpo, undefined, 'whsec_teste', agora],
      [corpo, 'v1=abc', 'whsec_teste', agora],
      [corpo, header, 'whsec_teste', () => 1_700_000_000_000 + 301_000],
    ];
    for (const [b, h, s, now] of casos) {
      await expect(verifyWebhook(b, h, s, { now })).rejects.toBeInstanceOf(WebhookSignatureError);
    }
  });
});
