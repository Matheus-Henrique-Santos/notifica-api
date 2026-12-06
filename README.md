# notifica-api

Serviço de **notificações multicanal** (e-mail, WhatsApp, Web Push e webhook) que qualquer sistema pluga por HTTP: o sistema pede "avise o cliente X com o template Y" e o notifica-api cuida de fila, tentativas, deduplicação, preferências do destinatário e status de entrega.

Nasceu de uma necessidade repetida nos meus projetos: lembretes de agendamento do **Torque** (oficinas), alertas de orçamento do **Meus Gastos**, convites do **Super Gestão** e lembretes da **ZenFisio**. Em vez de cada um reimplementar e-mail e WhatsApp, todos falam com um serviço só — e continuam funcionando sem ele (cada projeto tem um adaptador com driver local padrão).

## Decisões

| Tema | Escolha | Por quê |
|---|---|---|
| Linguagem | Go 1.26 | Despacho é E/S concorrente; binário único e leve; imagem final distroless de poucos MB. |
| HTTP | `net/http` da biblioteca padrão | Os padrões `MÉTODO /caminho` do Go 1.22+ cobrem o roteamento sem dependência extra. |
| Banco | PostgreSQL 17 + pgx v5 | Fonte da verdade e, na fase C, também a fila (River) — outbox transacional sem Redis. |
| Migrations | goose, embutidas no binário | `notifica migrate` ou `AUTO_MIGRATE=true`; não depende de arquivos no servidor. |
| Autenticação | Chave de API por cliente (`Bearer nt_…`) | Só o SHA-256 da chave fica no banco; escopos por chave; clientes isolados entre si. |
| Erros | RFC 9457 (`application/problem+json`) com `code` estável | O cliente trata pelo código, não pelo texto. |
| Testes | `go test` + Testcontainers (PostgreSQL real) | Constraint e migration testadas no banco de verdade, não em mock. |

## Roadmap

- [x] **A** — scaffold, CI, chave de API multi-cliente, migrations, Docker e scripts de desenvolvimento
- [ ] **B** — e-mail (SMTP; Mailpit no dev) e templates por cliente com variáveis
- [ ] **C** — fila no PostgreSQL (River), tentativas com backoff, deduplicação por chave, agendamento (`send_at`)
- [ ] **D** — preferências do destinatário, opt-out por link e horário de silêncio
- [ ] **E** — WhatsApp Cloud API e Web Push (VAPID)
- [ ] **F** — webhooks de status assinados com HMAC-SHA256
- [ ] **G** — OpenAPI 3.1, SDK TypeScript e pacote Laravel
- [ ] **H** — revisão de ponta a ponta (domínio, segurança e documentação)

## API (fase A)

| Método | Rota | Autenticação | Resposta |
|---|---|---|---|
| GET | `/health` | pública | `200 {"status":"ok","database":"up"}` ou `503` se o banco cair |
| GET | `/v1/me` | `Bearer nt_…` | `200 {"id","name","scopes"}` — quem é o cliente da chave |

Sem chave, chave malformada, inexistente ou revogada: `401` com `WWW-Authenticate: Bearer` e

```json
{"type":"about:blank","title":"Unauthorized","status":401,"code":"unauthorized","detail":"chave de API inválida ou revogada"}
```

Escopos: `messages:write`, `messages:read` e `admin` (que inclui os outros). Rotas novas exigem o escopo correspondente (`403 insufficient_scope`).

### Criar a chave de um sistema cliente

```bash
docker compose exec api /notifica create-client --name Torque --scopes messages:write,messages:read
```

A chave aparece uma única vez; guarde-a no `.env` do sistema cliente.

## Rodar localmente

Pré-requisito: Docker Desktop (Windows, com backend WSL2) ou Docker Engine (Linux/WSL). Não precisa ter Go instalado.

**Windows (PowerShell)**

```powershell
git clone https://github.com/Matheus-Henrique-Santos/notifica-api.git
cd notifica-api
powershell -ExecutionPolicy Bypass -File .\dev.ps1            # sobe
.\dev.ps1 -Acao Status    # Logs | Down | Reset (-Sim pula a confirmação)
```

**WSL / Linux**

```bash
git clone https://github.com/Matheus-Henrique-Santos/notifica-api.git ~/notifica-api
cd ~/notifica-api
./dev.sh          # status | logs | down | reset (-y pula a confirmação)
```

O script confere o Docker, cria o `.env`, recusa a porta se estiver ocupada, sobe PostgreSQL + API, aplica as migrations, espera o healthcheck e imprime:

- API: http://localhost:8090 (só em 127.0.0.1; mude `APP_PORT` no `.env` se precisar)
- **Chave de desenvolvimento:** `nt_dev_matheus_123` (cliente "Matheus", todos os escopos)

```bash
curl -s http://localhost:8090/v1/me -H 'Authorization: Bearer nt_dev_matheus_123'
```

A chave de desenvolvimento só é criada com `DEV_SEED=true`; com `APP_ENV=production` o serviço **recusa subir** se `DEV_SEED` estiver ligado, porque essa chave é pública.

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
internal/store        # pgx + migrations goose embutidas
```

## Licença

MIT
