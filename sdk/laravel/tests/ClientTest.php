<?php

namespace NotificaApi\Laravel\Tests;

use Illuminate\Http\Client\ConnectionException;
use Illuminate\Http\Client\Request;
use Illuminate\Support\Facades\Http;
use NotificaApi\Laravel\NotificaClient;
use NotificaApi\Laravel\NotificaException;

class ClientTest extends TestCase
{
    private const MENSAGEM = [
        'id' => '11111111-1111-1111-1111-111111111111', 'channel' => 'email', 'to' => 'ana@exemplo.com', 'template' => 'lembrete',
        'templateVersion' => 1, 'status' => 'queued', 'dedupeKey' => 'os-1-lembrete', 'attempts' => 0, 'createdAt' => '2026-12-07T06:00:00Z',
    ];

    private function cliente(): NotificaClient
    {
        return $this->app->make(NotificaClient::class);
    }

    public function test_envio_manda_bearer_corpo_e_dedupe_key_como_idempotency_key(): void
    {
        Http::fake(['notifica.test/v1/messages' => Http::sequence()
            ->push(self::MENSAGEM, 202)
            ->push(self::MENSAGEM, 200, ['Idempotent-Replayed' => 'true'])]);

        $pedido = ['channel' => 'email', 'to' => 'ana@exemplo.com', 'template' => 'lembrete', 'data' => ['nome' => 'Ana'], 'dedupe_key' => 'os-1-lembrete'];
        $this->assertFalse($this->cliente()->send($pedido)['replayed']);
        $repetida = $this->cliente()->send($pedido);

        $this->assertTrue($repetida['replayed']);
        $this->assertSame('queued', $repetida['message']['status']);
        Http::assertSent(fn (Request $r) => $r->url() === 'http://notifica.test/v1/messages'
            && $r->method() === 'POST'
            && $r->hasHeader('Authorization', 'Bearer nt_teste')
            && $r->hasHeader('Idempotency-Key', 'os-1-lembrete')
            && $r['data'] === ['nome' => 'Ana']);
    }

    public function test_erro_de_template_vira_excecao_com_codigo_sem_repetir(): void
    {
        Http::fake(['*' => Http::response(['status' => 422, 'code' => 'missing_variable', 'detail' => 'falta nome'], 422, ['Content-Type' => 'application/problem+json'])]);

        try {
            $this->cliente()->send(['channel' => 'email', 'to' => 'a@b.com', 'template' => 't', 'dedupe_key' => 'k1']);
            $this->fail('deveria lançar');
        } catch (NotificaException $e) {
            $this->assertSame(422, $e->status);
            $this->assertSame('missing_variable', $e->errorCode);
            $this->assertFalse($e->isRetryable());
        }
        Http::assertSentCount(1);
    }

    public function test_queda_de_conexao_so_repete_envio_com_dedupe_key(): void
    {
        $chamadas = 0;
        Http::fake(function () use (&$chamadas) {
            $chamadas++;
            throw new ConnectionException('rede caiu');
        });

        foreach ([
            'sem chave' => [['channel' => 'email', 'to' => 'a@b.com', 'template' => 't'], 1],
            'com chave' => [['channel' => 'email', 'to' => 'a@b.com', 'template' => 't', 'dedupe_key' => 'k1'], 2],
        ] as $nome => [$pedido, $esperado]) {
            $chamadas = 0;
            try {
                $this->cliente()->send($pedido);
                $this->fail("$nome deveria falhar");
            } catch (ConnectionException) {
                $this->assertSame($esperado, $chamadas, $nome);
            }
        }
    }

    public function test_503_em_leitura_e_repetido_e_depois_sucede(): void
    {
        Http::fake(['notifica.test/v1/messages/*' => Http::sequence()
            ->push(['code' => 'unavailable'], 503)
            ->push(self::MENSAGEM, 200)]);

        $this->assertSame('ana@exemplo.com', $this->cliente()->getMessage(self::MENSAGEM['id'])['to']);
        Http::assertSentCount(2);
    }

    public function test_templates_destinatarios_preferencias_e_webhooks(): void
    {
        Http::fake([
            'notifica.test/v1/templates/*' => Http::sequence()->push(['name' => 'lembrete', 'version' => 1], 201)->push(['name' => 'lembrete', 'version' => 1], 200),
            'notifica.test/v1/recipients/cliente%2F42/preferences' => Http::response(['external_id' => 'cliente/42', 'quiet_hours' => null], 200),
            'notifica.test/v1/recipients/*' => Http::response(['external_id' => 'cliente/42'], 201),
            'notifica.test/v1/webhooks/w1/deliveries*' => Http::response(['data' => [['id' => 'd1', 'status' => 'delivered']]], 200),
            'notifica.test/v1/webhooks/w1' => Http::response(null, 204),
            'notifica.test/v1/webhooks' => Http::sequence()->push(['id' => 'w1', 'secret' => 'whsec_x'], 201)->push(['data' => [['id' => 'w1']]], 200),
        ]);
        $c = $this->cliente();

        $this->assertTrue($c->putTemplate('lembrete', ['subject' => 'Oi', 'text' => 'Olá {{.nome}}'])['created']);
        $this->assertFalse($c->putTemplate('lembrete', ['subject' => 'Oi', 'text' => 'Olá {{.nome}}'])['created']);
        $this->assertTrue($c->upsertRecipient('cliente/42', ['email' => 'bia@exemplo.com'])['created']);
        $this->assertNull($c->setPreferences('cliente/42', ['quiet_hours' => null])['quiet_hours']);
        $this->assertSame('whsec_x', $c->createWebhook('https://torque.exemplo.com/h', ['message.sent'])['secret']);
        $this->assertCount(1, $c->listWebhooks());
        $this->assertSame('delivered', $c->listDeliveries('w1', 10)[0]['status']);
        $c->deleteWebhook('w1');

        Http::assertSent(fn (Request $r) => $r->method() === 'PUT' && $r->url() === 'http://notifica.test/v1/templates/lembrete' && $r['text'] === 'Olá {{.nome}}');
        Http::assertSent(fn (Request $r) => $r->method() === 'POST' && str_ends_with($r->url(), '/preferences') && $r->body() === '{"quiet_hours":null}');
        Http::assertSent(fn (Request $r) => $r->url() === 'http://notifica.test/v1/webhooks/w1/deliveries?limit=10');
        Http::assertSent(fn (Request $r) => $r->method() === 'DELETE' && $r->url() === 'http://notifica.test/v1/webhooks/w1');
    }

    public function test_sem_chave_configurada_falha_cedo(): void
    {
        config()->set('notifica.key', '');
        $this->app->forgetInstance(NotificaClient::class);

        $this->expectException(NotificaException::class);
        $this->app->make(NotificaClient::class)->me();
    }
}
