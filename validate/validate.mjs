#!/usr/bin/env node
// Validação local do notifica-api: `./dev.sh validate` ou `.\dev.ps1 Validate`.
// Os e-mails caem no Mailpit e o WhatsApp no driver fake: nada sai do computador.
// Usa destinatários novos a cada execução; pode rodar várias vezes no mesmo banco.
import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { client, main, waitFor } from './runner.mjs';

const run = randomUUID().slice(0, 8);
const inbox = `ana-${run}@exemplo.com`;

const sent = (api, id) =>
  waitFor(async () => {
    const { json } = await api('GET', `/v1/messages/${id}`);
    assert.equal(json.status, 'sent', `mensagem ${id} ficou em "${json.status}"`);
    return json;
  });

const flows = [
  {
    name: 'Saúde, contrato OpenAPI e Swagger UI',
    async run({ anonymous }) {
      assert.equal((await anonymous('GET', '/health')).json.database, 'up');
      const { json } = await anonymous('GET', '/openapi.json');
      assert.ok(json.paths['/v1/messages'], 'o contrato não traz /v1/messages');
      await anonymous('GET', '/docs');
      return `${Object.keys(json.paths).length} rotas`;
    },
  },
  {
    name: 'Chave dev identifica o Matheus; sem chave, 401',
    async run({ api, anonymous }) {
      assert.equal((await api('GET', '/v1/me')).json.name, 'Matheus');
      assert.equal((await anonymous('GET', '/v1/me', { status: 401 })).json.code, 'unauthorized');
    },
  },
  {
    name: 'Cria (ou mantém) o template do lembrete',
    async run({ api, state }) {
      const body = { subject: 'Revisão do {{.placa}} amanhã', text: 'Olá, {{.nome}}!', html: '<p>Olá, <b>{{.nome}}</b>!</p>' };
      const { json } = await api('PUT', '/v1/templates/validate-lembrete', { body, status: [200, 201] });
      state.template = json.name ?? 'validate-lembrete';
    },
  },
  {
    name: 'Envia o e-mail pela fila; repetir a Idempotency-Key não envia outro',
    async run({ api, mailpit, need, save }) {
      const request = {
        headers: { 'Idempotency-Key': `validate-${run}` },
        body: { channel: 'email', to: inbox, template: need('template'), data: { placa: 'ABC1D23', nome: 'Ana' } },
      };
      const { json: queued } = await api('POST', '/v1/messages', { ...request, status: 202 });
      assert.equal((await api('POST', '/v1/messages', { ...request, status: 200 })).json.id, queued.id);
      await sent(api, queued.id);

      const { json: found } = await mailpit('GET', `/api/v1/search?query=${encodeURIComponent(`to:${inbox}`)}`);
      assert.deepEqual(found.messages.map((mail) => mail.Subject), ['Revisão do ABC1D23 amanhã']);
      const { json: mail } = await mailpit('GET', `/api/v1/message/${found.messages[0].ID}`);
      assert.match(mail.HTML, /<b>Ana<\/b>/);
      save('email.html', mail.HTML);
    },
  },
  {
    name: 'Recusa variável faltando e horário de envio no passado',
    async run({ api, need }) {
      const body = { channel: 'email', to: inbox, template: need('template') };
      assert.equal((await api('POST', '/v1/messages', { body: { ...body, data: {} }, status: 422 })).json.code, 'missing_variable');
      const late = { ...body, data: { placa: 'X', nome: 'Y' }, send_at: '2020-01-01T00:00:00Z' };
      assert.equal((await api('POST', '/v1/messages', { body: late, status: 422 })).json.code, 'invalid_send_at');
    },
  },
  {
    name: 'Descadastro pelo link do e-mail suprime os próximos envios',
    async run({ api, mailpit, anonymous }) {
      const recipient = `cliente-${run}`;
      const address = `bia-${run}@exemplo.com`;
      await api('PUT', `/v1/recipients/${recipient}`, { body: { email: address }, status: 201 });
      await api('PUT', '/v1/templates/validate-aviso', { body: { subject: 'Aviso', text: 'Para sair: {{.UnsubscribeURL}}' }, status: [200, 201] });
      const body = { channel: 'email', recipient, template: 'validate-aviso', data: {} };
      await sent(api, (await api('POST', '/v1/messages', { body, status: 202 })).json.id);

      const { json: found } = await mailpit('GET', `/api/v1/search?query=${encodeURIComponent(`to:${address}`)}`);
      const { json: mail } = await mailpit('GET', `/api/v1/message/${found.messages[0].ID}`);
      const link = mail.Text.match(/\/v1\/unsubscribe\/[A-Za-z0-9_.-]+/)?.[0];
      assert.ok(link, 'o e-mail não traz o link de descadastro');
      assert.match((await anonymous('GET', link)).bytes.toString('utf8'), /Confirmar descadastro/);
      await anonymous('POST', link, { headers: { 'Content-Type': 'application/x-www-form-urlencoded' } });

      const { json: next } = await api('POST', '/v1/messages', { body, status: [200, 201, 202] });
      assert.equal(next.status, 'suppressed');
    },
  },
  {
    name: 'WhatsApp pelo driver fake, com o telefone normalizado',
    async run({ api }) {
      const template = { whatsapp: { name: 'lembrete_revisao', language: 'pt_BR', params: ['{{.nome}}', '{{.placa}}'] } };
      await api('PUT', '/v1/templates/validate-whatsapp', { body: template, status: [200, 201] });
      const body = { channel: 'whatsapp', to: '+55 (11) 98765-4321', template: 'validate-whatsapp', data: { nome: 'Ana', placa: 'ABC1D23' } };
      const { json: queued } = await api('POST', '/v1/messages', { body, status: 202 });
      await sent(api, queued.id);
      const { json: outbox } = await api('GET', '/v1/dev/outbox');
      const delivered = outbox.data.find((item) => item.message_id === queued.id);
      assert.equal(delivered?.to, '+5511987654321');
      assert.deepEqual(delivered.params, ['Ana', 'ABC1D23']);
    },
  },
  {
    name: 'Cadastra e remove um webhook; evento desconhecido é recusado',
    async run({ api }) {
      const url = 'http://host.docker.internal:9999/validate';
      assert.equal((await api('POST', '/v1/webhooks', { body: { url, events: ['message.lido'] }, status: 422 })).json.code, 'invalid_events');
      const { json } = await api('POST', '/v1/webhooks', { body: { url, events: ['message.sent'] }, status: 201 });
      assert.match(json.secret, /^whsec_/);
      await api('DELETE', `/v1/webhooks/${json.id}`, { status: 204 });
    },
  },
];

await main({
  service: 'notifica-api',
  defaults: { baseUrl: 'http://localhost:8090', mailpitUrl: 'http://localhost:8095', key: 'nt_dev_matheus_123' },
  flows,
  makeContext: ({ baseUrl, mailpitUrl, key }) => ({
    anonymous: client(baseUrl),
    api: client(baseUrl, { Authorization: `Bearer ${key}` }),
    mailpit: client(mailpitUrl),
  }),
});
