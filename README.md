# notifica-api

Serviço de **notificações multicanal** (e-mail, WhatsApp, Web Push e webhook) que qualquer sistema pluga por HTTP: o sistema pede "avise o cliente X com o template Y" e o notifica-api cuida de fila, tentativas, deduplicação, preferências do destinatário e status de entrega.

Nasceu de uma necessidade repetida nos meus projetos: lembretes de agendamento do **Torque** (oficinas), alertas de orçamento do **Meus Gastos**, convites do **Super Gestão** e lembretes da **controlador_agendas**. Em vez de cada um reimplementar e-mail e WhatsApp, todos falam com um serviço só — e continuam funcionando sem ele (cada projeto tem um adaptador com driver local padrão).

## Decisões

| Tema | Escolha | Por quê |
|---|---|---|
| Linguagem | Go 1.26 | Despacho é E/S concorrente; binário único e leve; imagem final distroless de poucos MB. |
| HTTP | `net/http` da biblioteca padrão | Os padrões `MÉTODO /caminho` do Go 1.22+ cobrem o roteamento sem dependência extra. |
| Banco | PostgreSQL 17 + pgx v5 | Fonte da verdade e, na fase C, também a fila (River) — outbox transacional sem Redis. |
| Migrations | goose, embutidas no binário | `notifica migrate` ou `AUTO_MIGRATE=true`; não depende de arquivos no servidor. |
| E-mail | `net/smtp` + `mime/multipart` da biblioteca padrão | Texto + HTML (multipart/alternative), quoted-printable; com usuário configurado exige STARTTLS antes de autenticar. |
| Templates | `text/template` (assunto/texto) e `html/template` (HTML) | HTML escapa as variáveis; variável faltando, ou `null` impresso, é erro 422, nunca `<no value>` (campo opcional: `{{if .campo}}`). Números saem por extenso; ids acima de 2^53 devem ir como texto. |
| Autenticação | Chave de API por cliente (`Bearer nt_…`) | Só o SHA-256 da chave fica no banco; escopos por chave; clientes isolados entre si. |
| Erros | RFC 9457 (`application/problem+json`) com `code` estável | O cliente trata pelo código, não pelo texto. |
| Testes | `go test` + Testcontainers (PostgreSQL real) | Constraint e migration testadas no banco de verdade, não em mock. |

## Roadmap

- [x] **A** — scaffold, CI, chave de API multi-cliente, migrations, Docker e scripts de desenvolvimento
- [x] **B** — e-mail (SMTP; Mailpit no dev) e templates versionados por cliente (envio síncrono até a fase C)
- [x] **C** — fila no PostgreSQL (River), tentativas com backoff, deduplicação por chave, agendamento (`send_at`)
- [x] **D** — preferências do destinatário, opt-out por link e horário de silêncio
- [x] **E** — WhatsApp Cloud API (template aprovado, token cifrado, driver fake no dev); Web Push (VAPID) fica para depois
- [x] **F** — webhooks de status assinados com HMAC-SHA256 e confirmações de entrega/leitura do WhatsApp
- [x] **G** — OpenAPI 3.1 + Swagger UI, SDK TypeScript e pacote Laravel
- [ ] **H** — revisão de ponta a ponta (domínio, segurança e documentação)

## API

Todas as rotas `/v1` exigem `Authorization: Bearer nt_…`. Cada cliente só enxerga os próprios templates e mensagens (de outro cliente → `404`).

A especificação completa (OpenAPI 3.1, com exemplos, códigos de erro e o formato do evento de webhook) fica em `GET /openapi.json`, e a documentação navegável em **http://localhost:8090/docs** (Swagger UI; clique em *Authorize* e cole `nt_dev_matheus_123`). Um teste garante que a especificação descreve exatamente as rotas do servidor, e o CI a valida com o Redocly.

Clientes prontos: [SDK TypeScript](sdk/typescript/README.md) (sem dependências, com `verifyWebhook`) e [pacote Laravel 12/13](sdk/laravel/README.md) (`NotificaClient` + middleware `notifica.webhook`). Os dois assinam e conferem webhooks com o mesmo vetor de teste do servidor.

| Método | Rota | Escopo | Resposta |
|---|---|---|---|
| GET | `/health` | pública | `200 {"status":"ok","database":"up"}` ou `503` se o banco cair |
| GET | `/v1/me` | qualquer | `200 {"id","name","scopes"}` — quem é o cliente da chave |
| PUT | `/v1/templates/{nome}` | `messages:write` | `201` versão nova · `200` conteúdo igual ao da última (idempotente) · `422 invalid_template` |
| GET | `/v1/templates/{nome}` | `messages:read` | `200` última versão · `404` |
| POST | `/v1/messages` | `messages:write` | `202 {"id","status":"queued",…}` + `Location` · `200` + `Idempotent-Replayed: true` se a `dedupe_key` já foi usada no mesmo pedido (outro canal, destinatário, template ou dados → `422 idempotency_key_reused`) · `200 suppressed` se o destinatário desligou o canal · `422` (`unsupported_channel`, `invalid_recipient`, `unknown_recipient`, `recipient_without_email`, `recipient_without_phone`, `unknown_template`, `template_without_whatsapp`, `template_without_email`, `missing_variable`, `invalid_send_at`, `invalid_dedupe_key`, `idempotency_key_reused`) |
| PUT | `/v1/recipients/{external_id}` | `messages:write` | `201` criado · `200` atualizado — `{"email","phone" (E.164),"timezone" (IANA, padrão America/Sao_Paulo)}` · `422 invalid_recipient` |
| GET | `/v1/recipients/{external_id}` | `messages:read` | `200` contatos, `channels` e `quiet_hours` · `404` |
| POST | `/v1/recipients/{external_id}/preferences` | `messages:write` | `200` — altera só o que vier: `{"channels":{"email":false},"quiet_hours":{"start":"22:00","end":"07:00"}}` (`null` desliga a janela) · `422 invalid_quiet_hours` |
| GET/POST | `/v1/unsubscribe/{token}` | pública (token assinado) | GET mostra a confirmação; POST desliga o canal · `400` link adulterado |
| GET | `/v1/messages/{id}` | `messages:read` | `200` com `status` (`queued`/`sent`/`failed`/`suppressed`), `attempts`, `error` (último), `sendAt`, `sentAt`, `deliveredAt`/`readAt` e `providerMessageId` (WhatsApp) · `404` |
| PUT | `/v1/channels/whatsapp` | `admin` | `200 {"phone_number_id","configured":true}` — `{"phone_number_id","access_token"}` da Meta; o token é cifrado e nunca volta · `422` · `503 whatsapp_unavailable` sem `WHATSAPP_TOKEN_KEY` |
| POST | `/v1/webhooks` | `messages:write` | `201 {"id","url","events","secret","createdAt"}` — `{"url","events":[…]}` · `422 invalid_url` / `invalid_events` / `too_many_webhooks` (10) |
| GET | `/v1/webhooks` | `messages:read` | `200 {"data":[…]}` (sem o segredo) |
| DELETE | `/v1/webhooks/{id}` | `messages:write` | `204` · `404 webhook_not_found` |
| GET | `/v1/webhooks/{id}/deliveries` | `messages:read` | `200 {"data":[{"eventType","status","attempts","lastStatusCode","lastError",…}]}` · `?limit=` 1–200 |
| GET/POST | `/v1/whatsapp/webhook` | assinatura da Meta | callback de status do WhatsApp (desafio `hub.challenge` e `X-Hub-Signature-256`) |
| GET | `/v1/channels/whatsapp` | `messages:read` | `200 {"phone_number_id","configured"}` |
| GET | `/v1/dev/outbox` | `messages:read` | só com o driver fake fora de produção: `200 {"data":[{"message_id","to","template","language","params"}]}` |

Erros seguem a RFC 9457, sempre com `code`:

```json
{"type":"about:blank","title":"Unauthorized","status":401,"code":"unauthorized","detail":"chave de API inválida ou revogada"}
```

Escopos: `messages:write`, `messages:read` e `admin` (que inclui os outros).

### Exemplo: lembrete de revisão do Torque

```bash
H='Authorization: Bearer nt_dev_matheus_123'
curl -X PUT http://localhost:8090/v1/templates/lembrete-revisao -H "$H" -H 'content-type: application/json' \
  -d '{"subject":"Revisão do {{.placa}} amanhã","text":"Olá, {{.nome}}! Sua revisão é às {{.hora}}.","html":"<p>Olá, <b>{{.nome}}</b>! Sua revisão é às {{.hora}}.</p>"}'

curl http://localhost:8090/v1/messages -H "$H" -H 'content-type: application/json' \
  -d '{"channel":"email","to":"ana@exemplo.com","template":"lembrete-revisao","data":{"placa":"ABC1D23","nome":"Ana","hora":"09:00"}}'
```

O e-mail aparece no Mailpit em http://localhost:8095. Mudar o conteúdo do template cria a versão 2; mensagens antigas guardam (e são enviadas com) a versão usada no pedido.

### Fila, tentativas, deduplicação e agendamento

- O `POST /v1/messages` valida e renderiza na hora (erro de template volta `422` já) e responde `202 queued`; o envio sai da fila [River](https://riverqueue.com) no próprio PostgreSQL. A mensagem e o job são gravados **na mesma transação**: não existe pedido aceito sem envio agendado.
- Falha no SMTP → nova tentativa com backoff exponencial, até **5 tentativas**; esgotou → `failed` com o último erro. Acompanhe por `GET /v1/messages/{id}` (`attempts`, `error`).
- `dedupe_key` (até 128 caracteres, única por cliente) — ou o header `Idempotency-Key`, quando o corpo não traz — evita envio duplicado: repetir o pedido devolve `200` com a mensagem original, mesmo com pedidos simultâneos. Vale mesmo que, entre um e outro, o `send_at` tenha passado ou o template tenha mudado; o `send_at` da repetição é ignorado (fica o agendamento original).
- `send_at` (RFC 3339, no futuro e em até 30 dias) agenda o envio: `"send_at":"2026-12-24T09:00:00-03:00"`.
- **Fila justa entre clientes:** um sistema que despeja milhares de mensagens não segura os outros. Cada cliente tem um teto de envios simultâneos (`QUEUE_CLIENT_MAX_RUNNING`, padrão metade dos workers; `0` desliga), e quem tem mais de 100 mensagens na fila passa a entrar com prioridade menor, então a mensagem avulsa de outro cliente sai logo. A prioridade menor não vira esquecimento: mensagem que espera mais que `QUEUE_AGING` (padrão 5 min) passa a valer como normal, mas no máximo o teto do cliente por rodada (uma rodada a cada quinto do prazo, até 1 min), então quem despejou milhares envelhece aos poucos e não passa na frente dos outros de uma vez (o ritmo acompanha o prazo: com `5m`, até o teto por minuto; sem teto, até `QUEUE_WORKERS`). A espera conta desde que a mensagem ficou pronta (a entrada na fila, pelo relógio do banco; a hora pedida no agendamento; ou o fim do horário de silêncio do destinatário): voltar para a fila porque o cliente estava no teto, ou uma nova tentativa depois de erro, não zera a espera. A rodada pula de cliente em cliente por um índice parcial e lê só as primeiras mensagens de cada um (medido: ~1 ms com 1 milhão de envios na fila e 50 clientes; cresce com o número de clientes de prioridade menor, não com o tamanho da fila). O índice é criado em segundo plano depois da subida (`CONCURRENTLY`, sem travar a fila; uma réplica por vez) e refeito se uma criação anterior foi interrompida; enquanto o índice não está pronto, a rodada usa uma consulta mais lenta (lê a fila inteira) e tenta criá-lo de novo em segundo plano. Mensagens que já estavam na fila antes desta versão não têm a marca de "pronta desde" e contam como as mais antigas (sobem nas primeiras rodadas, dentro do teto por cliente).
- **Horário de silêncio e descadastro valem até o último momento:** são conferidos no pedido, de novo na hora do envio e em cada nova tentativa (a janela pode ter mudado, e o backoff pode cair dentro dela); dentro da janela o envio é adiado sem gastar tentativa.
- **Nenhuma mensagem presa em `queued`:** uma varredura (a cada `QUEUE_SWEEP_INTERVAL`) recoloca na fila a mensagem que perdeu o job sem gravar o resultado, no máximo 3 vezes antes de virar `failed`. A que estava sendo enviada quando o processo ou o banco caiu pode já ter saído: essa não é reenviada (nem pela varredura nem pela nova tentativa), fica `queued` e vai para o log de erro para conferência no provedor. Se o resultado não aparecer em **um dia**, ela recebe o status final `unknown` (com o horário em que o envio começou no `error`), gera o evento `message.unknown` e vai para o log; continua sem reenvio, porque pode ter chegado.

```bash
curl http://localhost:8090/v1/messages -H "$H" -H 'content-type: application/json' -H 'Idempotency-Key: os-42-lembrete' \
  -d '{"channel":"email","to":"ana@exemplo.com","template":"lembrete-revisao","data":{"placa":"ABC1D23","nome":"Ana","hora":"09:00"},"send_at":"2026-12-24T09:00:00-03:00"}'
```

### Destinatários, preferências e descadastro

Cadastre o destinatário com o id que o seu sistema já usa e envie com `"recipient"` no lugar de `"to"`:

```bash
curl -X PUT http://localhost:8090/v1/recipients/cliente-42 -H "$H" -H 'content-type: application/json' \
  -d '{"email":"ana@exemplo.com","phone":"+5511987654321","timezone":"America/Manaus"}'
curl http://localhost:8090/v1/recipients/cliente-42/preferences -H "$H" -H 'content-type: application/json' \
  -d '{"quiet_hours":{"start":"22:00","end":"07:00"}}'
curl http://localhost:8090/v1/messages -H "$H" -H 'content-type: application/json' \
  -d '{"channel":"email","recipient":"cliente-42","template":"lembrete-revisao","data":{"placa":"ABC1D23","nome":"Ana","hora":"09:00"}}'
```

- **Canal desligado** → a mensagem é registrada como `suppressed` (`200`) e nada é enviado.
- **Horário de silêncio** (no fuso do destinatário; pode cruzar a meia-noite) → o envio é adiado para o fim da janela e `sendAt` mostra quando sai.
- **Descadastro sem login**: com `recipient`, o template ganha a variável `{{.UnsubscribeURL}}` — link assinado com HMAC-SHA256 (`UNSUBSCRIBE_SECRET`, obrigatório em produção) que vale só para aquele destinatário e canal. Abrir o link mostra uma confirmação (antivírus que abrem links sozinhos não descadastram ninguém); o botão — ou um `POST` no mesmo link — desliga o canal. Esses e-mails também levam os cabeçalhos `List-Unsubscribe` e `List-Unsubscribe-Post: List-Unsubscribe=One-Click` (RFC 8058, exigidos por Gmail e Yahoo de remetentes em volume), então o botão "Cancelar inscrição" do próprio provedor funciona sem abrir a página. Mensagens com `to` direto, sem destinatário cadastrado, não levam esses cabeçalhos.
- `PUBLIC_BASE_URL` define o endereço usado no link (padrão `http://localhost:8090`).

### WhatsApp (Cloud API da Meta)

Fora da janela de 24 h de conversa a Meta só aceita **templates aprovados**, então o template do notifica aponta para um deles; os parâmetros do corpo (`{{1}}`, `{{2}}`…) são renderizados com os `data` da mensagem:

```bash
curl -X PUT localhost:8090/v1/templates/revisao -H "$H" -H 'content-type: application/json' -d '{
  "subject": "Revisão do {{.placa}}", "text": "Olá, {{.nome}}",
  "whatsapp": {"name": "lembrete_revisao", "language": "pt_BR", "params": ["{{.nome}}", "{{.placa}}"]}}'
curl localhost:8090/v1/messages -H "$H" -H 'content-type: application/json' \
  -d '{"channel":"whatsapp","to":"+5511987654321","template":"revisao","data":{"nome":"Ana","placa":"ABC1D23"}}'
```

- O mesmo template pode ter e-mail e WhatsApp; `channel` escolhe qual parte vai. Com `recipient`, usa o `phone` cadastrado (E.164; números do Brasil conferem DDD e 9º dígito).
- Credenciais por cliente em `PUT /v1/channels/whatsapp` (escopo `admin`): o token é cifrado com AES-256-GCM (`WHATSAPP_TOKEN_KEY`, com o id do cliente como dado associado) e só é aberto na hora do envio; nunca aparece em resposta nem em log.
- Recusas definitivas da Meta (ex.: `131026` número sem WhatsApp, template inexistente, token inválido) viram `failed` na hora, sem nova tentativa; `429`, `5xx` e limites de taxa tentam de novo com backoff. O `wamid` da Meta é gravado na mesma transação que marca `sent`; se o banco cair logo depois de um envio aceito, o job desiste sem reenviar (nada de mensagem duplicada no celular do cliente) e registra o `wamid` no log para conciliação.
- No PC e no CI o driver é **fake** (`WHATSAPP_DRIVER=fake`, recusado em produção): nada sai para a Meta e os envios aparecem em `GET /v1/dev/outbox`.

### Webhooks de status

O sistema cliente é avisado quando uma mensagem muda de estado: `message.sent`, `message.failed`, `message.suppressed`, `message.unknown` (envio sem resultado há mais de um dia; pode ter saído) e, no WhatsApp, `message.delivered` e `message.read`. Cada entrega leva o rastreio da mensagem (ver "Rastreio e métricas"). Inscrições feitas antes de `message.unknown` existir não o recebem: cadastre de novo o webhook com o evento na lista.

```bash
curl localhost:8090/v1/webhooks -H "$H" -H 'content-type: application/json' \
  -d '{"url":"https://torque.exemplo.com/webhooks/notifica","events":["message.sent","message.failed","message.read"]}'
# → 201 {"id":"…","secret":"whsec_…"}   (o segredo só aparece nesta resposta)
curl localhost:8090/v1/webhooks/ID/deliveries -H "$H"   # últimas entregas: status, tentativas, último HTTP
```

- Corpo: `{"id","type","createdAt","data":{"id","channel","to","recipient","template","status","error","attempts","providerMessageId","sentAt","deliveredAt","readAt"}}`.
- Assinatura no cabeçalho `Notifica-Signature: t=<unix>,v1=<hex>` = HMAC-SHA256 com o `secret` sobre `t + "." + corpo cru` (mesmo formato do doc-forge e da agenda-api). Recuse se o `t` tiver mais de 5 minutos; `Notifica-Event` e `Notifica-Delivery` (id para deduplicar) vêm junto.
- A entrega nasce na **mesma transação** que muda a mensagem (sem evento perdido nem evento de mudança que não aconteceu) e sai pela fila: qualquer 2xx confirma; senão até 8 tentativas com backoff.
- Proteção contra SSRF: em produção só `https` e só IP público — conferido no cadastro e de novo no IP efetivamente conectado (DNS que muda de resposta não escapa); redirecionamentos não são seguidos. No PC (`WEBHOOK_ALLOW_PRIVATE`, padrão fora de produção) dá para apontar para `http://host.docker.internal:PORTA`.

Verificação em PHP (Laravel):

```php
[$t, $v1] = sscanf(str_replace(',', ' ', $request->header('Notifica-Signature')), 't=%d v1=%s');
$ok = abs(time() - $t) <= 300
    && hash_equals(hash_hmac('sha256', $t.'.'.$request->getContent(), config('services.notifica.webhook_secret')), $v1);
```

**Confirmações do WhatsApp:** cadastre na Meta a URL de callback `https://SEU_HOST/v1/whatsapp/webhook` com o `WHATSAPP_VERIFY_TOKEN` e assine o campo `messages`. Cada notificação é conferida pelo `X-Hub-Signature-256` (HMAC com o `WHATSAPP_APP_SECRET`); `delivered` e `read` preenchem `deliveredAt`/`readAt` (fora de ordem e repetidos não duplicam evento) e `failed` tardio vira `failed` com o código da Meta.

### Criar a chave de um sistema cliente

```bash
docker compose exec api /notifica create-client --name Torque --scopes messages:write,messages:read
```

A chave aparece uma única vez; guarde-a no `.env` do sistema cliente.

### Rastreio e métricas

- **Rastreio W3C:** o sistema cliente pode mandar o cabeçalho [`traceparent`](https://www.w3.org/TR/trace-context/) no `POST /v1/messages`. O serviço continua esse rastreio (ou começa um novo, se o cabeçalho faltar ou for inválido), grava-o na mensagem e o worker o continua no envio. Toda linha de log JSON escrita no pedido e no envio leva `trace_id` e `span_id`, então um `grep` pelo `trace_id` do sistema cliente mostra o pedido, cada tentativa e o resultado. O valor não volta na resposta da API. O `tracestate` que vier junto (válido pela especificação; senão é descartado) é repassado sem alteração.
- **Webhooks no mesmo rastreio:** toda entrega de evento (enviada, falhou, unknown e as confirmações da Meta, que chegam com rastreio próprio) continua o rastreio do pedido que criou a mensagem: o receptor recebe `traceparent` (um trecho novo por tentativa) e `tracestate`, e as linhas "webhook entregue"/"webhook falhou" do log levam o mesmo `trace_id`, sem a URL do receptor.
- **Métricas Prometheus:** com `METRICS_ADDR` (no compose, `:9464`, sem porta publicada) o serviço expõe `GET /metrics` num listener separado, para ficar só na rede interna: `notifica_send_attempts_total{channel,result}` (`sent`, `retry`, `failed`, `suppressed`, `uncertain`), `notifica_send_duration_seconds{channel}` (histograma do tempo do provedor) `notifica_queue_jobs{kind,state}` (jobs pendentes; `notifica_queue_scrape_ok` diz se o banco respondeu), `notifica_aging_rounds_total{path}` (rodadas do envelhecimento pelo índice, `index`, ou pela consulta lenta, `window`) e `notifica_aging_index_ready` (1 se a última rodada achou o índice; sugestão de alerta: `notifica_aging_index_ready == 0` por mais de 15 min). Enquanto o índice falta, cada nova tentativa de criá-lo deixa um aviso no log com há quanto tempo a rodada está sem ele. Nenhum rótulo leva cliente, destinatário ou id de mensagem.
- Exportar spans para um coletor OpenTelemetry ainda não existe: o rastreio hoje vive nos logs.

```bash
# a imagem é distroless (sem curl): leia de outro container da rede do compose
docker run --rm --network notifica-api_default curlimages/curl -s http://api:9464/metrics
```

## Imagem Docker

A cada push na `main` com o CI verde, a imagem é publicada no GitHub Container Registry (quando a variável de repositório `GHCR_PUBLISH` está como `true`):

```bash
docker pull ghcr.io/matheus-henrique-santos/notifica-api:latest      # última da main
docker pull ghcr.io/matheus-henrique-santos/notifica-api:sha-<curto> # fixa num commit (recomendado em outro projeto)
```

Para usar em outro `compose.yaml`, troque o `build: .` do serviço `api` por `image: ghcr.io/matheus-henrique-santos/notifica-api:sha-<curto>` e mantenha as mesmas variáveis de ambiente do [`compose.yaml`](compose.yaml) deste repositório. A imagem roda como usuário não-root e traz o rótulo `org.opencontainers.image.revision` com o commit de origem.

## Rodar localmente

Pré-requisito: Docker Desktop (Windows, com backend WSL2) ou Docker Engine (Linux/WSL). Não precisa ter Go instalado.

**Windows (PowerShell)**

```powershell
git clone https://github.com/Matheus-Henrique-Santos/notifica-api.git
cd notifica-api
powershell -ExecutionPolicy Bypass -File .\dev.ps1                 # sobe
powershell -ExecutionPolicy Bypass -File .\dev.ps1 -Acao Status    # Logs | Down | Reset (-Sim pula a confirmação)
```

(Para não repetir o `-ExecutionPolicy Bypass`, rode uma vez `Set-ExecutionPolicy -Scope CurrentUser RemoteSigned`; aí basta `.\dev.ps1 -Acao Status`.)

**WSL / Linux**

```bash
git clone https://github.com/Matheus-Henrique-Santos/notifica-api.git ~/notifica-api
cd ~/notifica-api
./dev.sh          # validate | status | logs | down | reset (-y pula a confirmação)
```

O script confere o Docker, cria o `.env`, recusa as portas se estiverem ocupadas, sobe PostgreSQL + Mailpit + API, aplica as migrations, espera o healthcheck e imprime:

- API: http://localhost:8090 (só em 127.0.0.1; mude `APP_PORT` no `.env` se precisar)
- Caixa de e-mails de teste (Mailpit): http://localhost:8095 (`MAILPIT_PORT`)
- Documentação da API (Swagger UI): http://localhost:8090/docs
- **Chave de desenvolvimento:** `nt_dev_matheus_123` (cliente "Matheus", todos os escopos)

```bash
curl -s http://localhost:8090/v1/me -H 'Authorization: Bearer nt_dev_matheus_123'
```

No PowerShell use `Invoke-RestMethod` (no Windows PowerShell 5.1 `curl` é apelido de outro comando e o `curl.exe` perde as aspas do JSON). O fluxo completo — template, destinatário, envio e consulta:

```powershell
$H = @{ Authorization = 'Bearer nt_dev_matheus_123' }
$api = 'http://localhost:8090'
function Json($obj) { ,[Text.Encoding]::UTF8.GetBytes(($obj | ConvertTo-Json -Depth 6)) }  # byte[] UTF-8 (a vírgula evita o desmonte do array)

Invoke-RestMethod -Method Put "$api/v1/templates/lembrete" -Headers $H -ContentType 'application/json' `
  -Body (Json @{ subject = 'Revisão do {{.placa}} amanhã'; text = 'Olá, {{.nome}}! Sair: {{.UnsubscribeURL}}' })
Invoke-RestMethod -Method Put "$api/v1/recipients/cliente-42" -Headers $H -ContentType 'application/json' `
  -Body (Json @{ email = 'ana@exemplo.com' })
$m = Invoke-RestMethod -Method Post "$api/v1/messages" -Headers ($H + @{ 'Idempotency-Key' = 'os-42-lembrete' }) `
  -ContentType 'application/json' `
  -Body (Json @{ channel = 'email'; recipient = 'cliente-42'; template = 'lembrete'; data = @{ nome = 'Ana'; placa = 'ABC1D23' } })
Start-Sleep 2; Invoke-RestMethod "$api/v1/messages/$($m.id)" -Headers $H    # status: sent (e o e-mail aparece no Mailpit)
```

Em erro 4xx o `Invoke-RestMethod` lança exceção; o corpo `problem+json` (com o `code`) fica em `$_.ErrorDetails.Message` dentro do `catch`.

A chave de desenvolvimento só é criada com `DEV_SEED=true`; com `APP_ENV=production` o serviço **recusa subir** se `DEV_SEED` estiver ligado, porque essa chave é pública — e, mesmo que ela exista num banco restaurado de desenvolvimento, em production ela nunca autentica (401).

### Validar no seu PC

Um comando sobe a stack (se ainda não estiver no ar) e percorre a API como um cliente faria: e-mail pela fila até o Mailpit (repetir a chave não envia outro), template com variável faltando, descadastro pelo link do e-mail, WhatsApp pelo driver fake e webhooks. Nada sai do computador, e cada execução usa destinatários novos.

```bash
./dev.sh validate          # WSL / Linux
```

```powershell
powershell -ExecutionPolicy Bypass -File .\dev.ps1 Validate         # Windows (PowerShell 5.1 ou 7)
```

Precisa do **Node.js 20+** (Windows: `winget install OpenJS.NodeJS.LTS`; WSL: `nvm install --lts`), sem instalar pacote nenhum. Cada fluxo sai com ✓ ou ✗ e o motivo, e no fim vem o resumo:

```text
Validação: 8/8 fluxos ok
Relatório: validacao/2026-12-17_2105/relatorio.md
```

A pasta `validacao/<data>/` (fora do Git) guarda `relatorio.md`, `resultado.json` e `email.html`. O código de saída é diferente de 0 se algum fluxo falhar. O CI roda os dois scripts a cada mudança.

### Variáveis de ambiente

| Variável | Padrão | Uso |
|---|---|---|
| `DATABASE_URL` | — (obrigatória) | conexão PostgreSQL |
| `PORT` | `8090` | porta HTTP |
| `APP_ENV` | `production` | `production`, `local`, `development` ou `test` (outro valor impede a subida); `local` no compose de desenvolvimento |
| `DEV_SEED` | `false` | cria o cliente "Matheus"; recusado em `production` |
| `AUTO_MIGRATE` | `false` | aplica migrations ao subir (ou use `notifica migrate`) |
| `SMTP_HOST` / `SMTP_PORT` | `localhost` / `1025` | servidor SMTP |
| `SMTP_USERNAME` / `SMTP_PASSWORD` | vazios | com usuário, o envio exige STARTTLS |
| `MAIL_FROM` | `notifica-api <nao-responda@notifica.test>` | remetente |
| `WHATSAPP_DRIVER` | `cloud` em production, `fake` fora | `fake` grava em `GET /v1/dev/outbox` (recusado em production) |
| `WHATSAPP_TOKEN_KEY` | vazia (chave dev fora de production) | 32 bytes em base64 (`openssl rand -base64 32`) que cifram os tokens dos clientes |
| `WHATSAPP_APP_SECRET` | vazio (valor dev fora de production) | App Secret da Meta; confere o `X-Hub-Signature-256` do callback (vazio em produção = callback desligado) |
| `WHATSAPP_VERIFY_TOKEN` | vazio (valor dev fora de production) | token do desafio `hub.verify_token` ao cadastrar o callback |
| `WEBHOOK_ALLOW_PRIVATE` | `true` fora de production | aceita webhooks em `http://` e rede local; recusado em production |
| `QUEUE_WORKERS` | `10` | envios simultâneos por instância |
| `QUEUE_CLIENT_MAX_RUNNING` | metade de `QUEUE_WORKERS` | teto de envios simultâneos de um mesmo cliente (no máximo `QUEUE_WORKERS`; `0` = sem teto) |
| `QUEUE_SWEEP_INTERVAL` | `5m` | intervalo da varredura de mensagens presas (10s a 24h) |
| `QUEUE_AGING` | `5m` | espera depois da qual a mensagem de prioridade menor passa a normal (10s a 24h; `0` desliga) |
| `METRICS_ADDR` | vazio (desligado; `:9464` no compose) | endereço do `GET /metrics` (Prometheus), num listener separado do da API; não pode usar a porta da API |
| `WHATSAPP_GRAPH_VERSION` / `WHATSAPP_GRAPH_URL` | `v23.0` / `https://graph.facebook.com` | versão e endereço da Graph API |

## Desenvolvimento

```bash
go test ./...          # unitários + integração (sobe PostgreSQL via Testcontainers; precisa de Docker)
go test -short ./...   # só unitários
```

Estrutura:

```
cmd/notifica          # serve | migrate | create-client | healthcheck
internal/apikey       # geração, formato e hash das chaves
internal/clients      # cliente de API e escopos
internal/config       # variáveis de ambiente (valida DEV_SEED x produção)
internal/httpapi      # rotas, autenticação, problem+json
internal/mailer       # montagem MIME e envio SMTP
internal/messages     # mensagem e estados
internal/optout       # token HMAC do link de descadastro
internal/recipients   # destinatários, canais e horário de silêncio (fuso IANA)
internal/queue        # River: job de envio, tentativas, backoff, fila justa e varredura
internal/store        # pgx + migrations goose embutidas
internal/templates    # validação e renderização (texto e HTML com escape)
```

## Licença

MIT
