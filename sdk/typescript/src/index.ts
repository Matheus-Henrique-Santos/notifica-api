/**
 * Cliente da notifica-api sem dependências: usa fetch e Web Crypto do runtime (Node 20+, Bun,
 * Deno, edge). Erros da API viram NotificaError com o `code` do problem+json.
 */

export type Channel = 'email' | 'whatsapp';
/** unknown: o envio ficou sem resultado por mais de um dia (pode ter saído; não é reenviado). */
export type MessageStatus = 'queued' | 'sent' | 'failed' | 'suppressed' | 'unknown';

export interface WhatsAppTemplate {
  /** Nome do template aprovado na Meta. */
  name: string;
  /** Ex.: "pt_BR". */
  language: string;
  /** Parâmetros do corpo, em Go text/template: ["{{.nome}}", "{{.placa}}"]. */
  params?: string[];
}

export interface TemplateInput {
  subject?: string;
  text?: string;
  html?: string;
  whatsapp?: WhatsAppTemplate;
}

export interface Template {
  name: string;
  version: number;
  subject: string;
  text: string;
  html?: string;
  whatsapp?: WhatsAppTemplate;
  createdAt: string;
}

/** Informe `to` OU `recipient`. */
export interface MessageInput {
  channel: Channel;
  /** E-mail, ou telefone E.164 (+5511987654321) no WhatsApp. */
  to?: string;
  /** external_id de um destinatário cadastrado (respeita preferências, silêncio e descadastro). */
  recipient?: string;
  template: string;
  data?: Record<string, unknown>;
  /** Única por cliente: repetir devolve a mesma mensagem, sem novo envio. */
  dedupe_key?: string;
  /** ISO-8601 no futuro, em até 30 dias. */
  send_at?: string;
}

export interface Message {
  id: string;
  channel: Channel;
  to: string;
  recipient?: string;
  template: string;
  templateVersion: number;
  status: MessageStatus;
  error?: string;
  dedupeKey?: string;
  sendAt?: string;
  attempts: number;
  createdAt: string;
  sentAt?: string;
  deliveredAt?: string;
  readAt?: string;
  providerMessageId?: string;
}

export interface Channels {
  email: boolean;
  whatsapp: boolean;
  push: boolean;
}

export interface QuietHours {
  /** "HH:MM" no fuso do destinatário; a janela pode cruzar a meia-noite (22:00–07:00). */
  start: string;
  end: string;
}

export interface RecipientInput {
  email?: string;
  phone?: string;
  /** Fuso IANA; padrão America/Sao_Paulo. */
  timezone?: string;
}

export interface Recipient {
  external_id: string;
  email?: string;
  phone?: string;
  timezone: string;
  channels: Channels;
  quiet_hours: QuietHours | null;
  createdAt: string;
  updatedAt: string;
}

export interface PreferencesInput {
  /** Atualização parcial: canal omitido fica como está. */
  channels?: Partial<Channels>;
  /** null desliga o horário de silêncio. */
  quiet_hours?: QuietHours | null;
}

export type WebhookEventName =
  | 'message.sent'
  | 'message.failed'
  | 'message.suppressed'
  | 'message.delivered'
  | 'message.read'
  | 'message.unknown';

export interface Webhook {
  id: string;
  url: string;
  events: WebhookEventName[];
  /** whsec_… — só vem na criação. */
  secret?: string;
  createdAt: string;
}

export interface WebhookDelivery {
  id: string;
  eventId: string;
  eventType: WebhookEventName;
  status: 'pending' | 'delivered' | 'failed';
  attempts: number;
  lastStatusCode?: number;
  lastError?: string;
  createdAt: string;
  deliveredAt?: string;
}

/** Corpo que a notifica-api envia ao webhook (o mesmo texto que foi assinado). */
export interface WebhookEvent {
  id: string;
  type: WebhookEventName;
  createdAt: string;
  data: Pick<
    Message,
    | 'id'
    | 'channel'
    | 'to'
    | 'recipient'
    | 'template'
    | 'templateVersion'
    | 'status'
    | 'error'
    | 'dedupeKey'
    | 'attempts'
    | 'providerMessageId'
    | 'createdAt'
    | 'sentAt'
    | 'deliveredAt'
    | 'readAt'
  >;
}

export interface NotificaOptions {
  /** Chave nt_… criada com `create-client` (ou nt_dev_matheus_123 no ambiente local). */
  apiKey: string;
  /** Padrão: http://localhost:8090 */
  baseUrl?: string;
  /** Tempo máximo de cada requisição (padrão 15 s). */
  timeoutMs?: number;
  /** Para testes ou runtimes sem fetch global. */
  fetch?: typeof fetch;
}

/** Resposta de erro da API (application/problem+json, RFC 9457). */
export class NotificaError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly detail: string,
    readonly body: Record<string, unknown> = {},
  ) {
    super(`notifica-api ${status} ${code}: ${detail}`);
    this.name = 'NotificaError';
  }

  /** Vale tentar de novo mais tarde? Repita com a MESMA dedupe_key para não duplicar o envio. */
  get retryable(): boolean {
    return this.status === 502 || this.status === 503 || this.status === 504 || this.status === 429;
  }
}

/** Resultado do envio: `replayed` = a mesma dedupe_key já tinha criado esta mensagem. */
export interface SendResult {
  message: Message;
  replayed: boolean;
}

export class Notifica {
  private readonly baseUrl: string;
  private readonly fetchImpl: typeof fetch;
  private readonly timeoutMs: number;

  constructor(private readonly options: NotificaOptions) {
    if (!options.apiKey) throw new Error('Informe a apiKey da notifica-api.');
    this.baseUrl = (options.baseUrl ?? 'http://localhost:8090').replace(/\/+$/, '');
    this.fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.timeoutMs = options.timeoutMs ?? 15_000;
  }

  me(): Promise<{ id: string; name: string; scopes: string[] }> {
    return this.request('GET', '/v1/me');
  }

  // ---- templates ----

  /** Cria uma versão nova quando o conteúdo muda; com conteúdo igual devolve a última (idempotente). */
  async putTemplate(name: string, input: TemplateInput): Promise<{ template: Template; created: boolean }> {
    const r = await this.call<Template>('PUT', `/v1/templates/${enc(name)}`, input);
    return { template: r.body, created: r.status === 201 };
  }

  getTemplate(name: string): Promise<Template> {
    return this.request('GET', `/v1/templates/${enc(name)}`);
  }

  // ---- mensagens ----

  /**
   * Enfileira a mensagem (status queued) ou devolve suppressed quando o destinatário desligou o
   * canal. Use dedupe_key (ex.: "os-42-lembrete"): repetir depois de um timeout não envia de novo.
   */
  async send(input: MessageInput): Promise<SendResult> {
    const r = await this.call<Message>('POST', '/v1/messages', input);
    return { message: r.body, replayed: r.replayed };
  }

  getMessage(id: string): Promise<Message> {
    return this.request('GET', `/v1/messages/${enc(id)}`);
  }

  // ---- destinatários ----

  async upsertRecipient(externalId: string, input: RecipientInput): Promise<{ recipient: Recipient; created: boolean }> {
    const r = await this.call<Recipient>('PUT', `/v1/recipients/${enc(externalId)}`, input);
    return { recipient: r.body, created: r.status === 201 };
  }

  getRecipient(externalId: string): Promise<Recipient> {
    return this.request('GET', `/v1/recipients/${enc(externalId)}`);
  }

  setPreferences(externalId: string, input: PreferencesInput): Promise<Recipient> {
    return this.request('POST', `/v1/recipients/${enc(externalId)}/preferences`, input);
  }

  // ---- webhooks ----

  /** O `secret` (whsec_…) só vem nesta resposta: guarde-o para verificar as entregas. */
  createWebhook(url: string, events: WebhookEventName[]): Promise<Webhook> {
    return this.request('POST', '/v1/webhooks', { url, events });
  }

  async listWebhooks(): Promise<Webhook[]> {
    return (await this.request<{ data: Webhook[] }>('GET', '/v1/webhooks')).data;
  }

  async deleteWebhook(id: string): Promise<void> {
    await this.request('DELETE', `/v1/webhooks/${enc(id)}`);
  }

  async listDeliveries(webhookId: string, limit?: number): Promise<WebhookDelivery[]> {
    const q = limit ? `?limit=${limit}` : '';
    return (await this.request<{ data: WebhookDelivery[] }>('GET', `/v1/webhooks/${enc(webhookId)}/deliveries${q}`)).data;
  }

  private async request<T>(method: string, path: string, body?: unknown): Promise<T> {
    return (await this.call<T>(method, path, body)).body;
  }

  // "send" é o método público de envio de mensagem; este é o transporte HTTP.
  private async call<T>(method: string, path: string, body?: unknown): Promise<{ body: T; status: number; replayed: boolean }> {
    const headers: Record<string, string> = { authorization: `Bearer ${this.options.apiKey}`, accept: 'application/json' };
    let payload: string | undefined;
    if (body !== undefined) {
      headers['content-type'] = 'application/json';
      payload = JSON.stringify(body);
    }
    const resposta = await this.fetchImpl(this.baseUrl + path, {
      method,
      headers,
      body: payload,
      signal: AbortSignal.timeout(this.timeoutMs),
    });
    if (!resposta.ok) {
      const texto = await resposta.text();
      let problema: Record<string, unknown> = {};
      try {
        problema = JSON.parse(texto) as Record<string, unknown>;
      } catch {
        // corpo não-JSON (proxy, HTML de erro): segue com o texto como detalhe
      }
      throw new NotificaError(
        resposta.status,
        typeof problema.code === 'string' ? problema.code : 'http_error',
        typeof problema.detail === 'string' ? problema.detail : texto.slice(0, 300) || resposta.statusText,
        problema,
      );
    }
    const replayed = resposta.headers.get('idempotent-replayed') === 'true';
    if (resposta.status === 204) return { body: undefined as T, status: 204, replayed };
    return { body: (await resposta.json()) as T, status: resposta.status, replayed };
  }
}

function enc(segmento: string): string {
  return encodeURIComponent(segmento);
}

export class WebhookSignatureError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'WebhookSignatureError';
  }
}

const encoder = new TextEncoder();

function hex(bytes: ArrayBuffer): string {
  return Array.from(new Uint8Array(bytes), (b) => b.toString(16).padStart(2, '0')).join('');
}

/** Comparação em tempo constante (não revela em que posição a assinatura difere). */
function iguais(a: string, b: string): boolean {
  if (a.length !== b.length) return false;
  let diferenca = 0;
  for (let i = 0; i < a.length; i++) diferenca |= a.charCodeAt(i) ^ b.charCodeAt(i);
  return diferenca === 0;
}

/** Assina como o servidor: "t=<unix>,v1=<hex HMAC-SHA256(segredo, `${t}.${corpo}`)>". Útil em testes. */
export async function signWebhook(secret: string, rawBody: string, timestamp: number): Promise<string> {
  const chave = await crypto.subtle.importKey('raw', encoder.encode(secret), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign']);
  const assinatura = await crypto.subtle.sign('HMAC', chave, encoder.encode(`${timestamp}.${rawBody}`));
  return `t=${timestamp},v1=${hex(assinatura)}`;
}

/**
 * Confere o cabeçalho Notifica-Signature contra o corpo CRU recebido (não o JSON re-serializado)
 * e devolve o evento. Recusa assinatura errada e timestamp fora da tolerância (padrão ±5 min).
 * Aceita mais de um v1 (rotação de segredo). Entregas podem repetir: deduplique pelo `id` do evento.
 */
export async function verifyWebhook(
  rawBody: string,
  signatureHeader: string | null | undefined,
  secret: string,
  { toleranceSeconds = 300, now = () => Date.now() }: { toleranceSeconds?: number; now?: () => number } = {},
): Promise<WebhookEvent> {
  if (!signatureHeader) throw new WebhookSignatureError('Cabeçalho Notifica-Signature ausente.');
  let t = Number.NaN;
  const assinaturas: string[] = [];
  for (const parte of signatureHeader.split(',')) {
    const i = parte.indexOf('=');
    if (i < 0) continue;
    const k = parte.slice(0, i).trim();
    const v = parte.slice(i + 1).trim();
    if (k === 't') t = Number(v);
    if (k === 'v1') assinaturas.push(v.toLowerCase());
  }
  if (!Number.isInteger(t) || assinaturas.length === 0) throw new WebhookSignatureError('Cabeçalho Notifica-Signature malformado.');
  if (Math.abs(Math.floor(now() / 1000) - t) > toleranceSeconds) {
    throw new WebhookSignatureError('Assinatura fora da janela de tempo aceita.');
  }
  const esperado = (await signWebhook(secret, rawBody, t)).split('v1=')[1]!;
  if (!assinaturas.some((a) => iguais(esperado, a))) throw new WebhookSignatureError('Assinatura não confere.');
  return JSON.parse(rawBody) as WebhookEvent;
}
