<?php

namespace NotificaApi\Laravel\Tests;

use Illuminate\Support\Facades\Route;
use NotificaApi\Laravel\InvalidWebhookSignature;
use NotificaApi\Laravel\WebhookSignature;

class WebhookTest extends TestCase
{
    private const CORPO = '{"id":"evt_9","type":"message.sent","createdAt":"2026-12-07T12:00:00Z","data":{"id":"m1","channel":"email","to":"ana@exemplo.com","status":"sent","dedupeKey":"os-1-lembrete"}}';

    public function test_assinatura_igual_ao_vetor_do_servidor(): void
    {
        // Mesmo vetor travado no servidor Go (internal/webhooks TestSignVetorConhecido).
        $this->assertSame(
            't=1700000000,v1=31990b21db6e691e9d06119b035ae03281fc33a6ed6d5da88dd09b6b93d6859e',
            WebhookSignature::sign('whsec_teste', '{"id":"evt_1"}', 1700000000),
        );
    }

    public function test_verify_aceita_valida_rotacao_e_recusa_alterada_antiga_e_malformada(): void
    {
        $agora = 1765000000;
        $cabecalho = WebhookSignature::sign('whsec_teste', self::CORPO, $agora);

        $this->assertSame('os-1-lembrete', WebhookSignature::verify(self::CORPO, $cabecalho, 'whsec_teste', 300, $agora + 60)['data']['dedupeKey']);
        $rotacao = str_replace('v1=', 'v1=00ff,v1=', $cabecalho);
        $this->assertSame('evt_9', WebhookSignature::verify(self::CORPO, $rotacao, 'whsec_teste', 300, $agora)['id']);

        $casos = [
            'alterado' => [str_replace('os-1', 'os-2', self::CORPO), $cabecalho, 'whsec_teste', $agora, 'não confere'],
            'outro segredo' => [self::CORPO, $cabecalho, 'whsec_x', $agora, 'não confere'],
            'antiga' => [self::CORPO, $cabecalho, 'whsec_teste', $agora + 301, 'janela'],
            'ausente' => [self::CORPO, null, 'whsec_teste', $agora, 'ausente'],
            'malformada' => [self::CORPO, 'v1=abc', 'whsec_teste', $agora, 'malformado'],
            'sem segredo' => [self::CORPO, $cabecalho, '', $agora, 'NOTIFICA_API_WEBHOOK_SECRET'],
        ];
        foreach ($casos as $nome => [$corpo, $cab, $segredo, $momento, $mensagem]) {
            try {
                WebhookSignature::verify($corpo, $cab, $segredo, 300, $momento);
                $this->fail("$nome deveria ser recusado");
            } catch (InvalidWebhookSignature $e) {
                $this->assertStringContainsString($mensagem, $e->getMessage(), $nome);
            }
        }
    }

    public function test_middleware_libera_assinada_e_recusa_401_sem_assinatura(): void
    {
        Route::post('/webhooks/notifica', fn () => response()->json(['status' => request()->attributes->get('notifica_event')['data']['status']]))
            ->middleware('notifica.webhook');

        $cabecalho = WebhookSignature::sign('whsec_teste', self::CORPO, time());
        $this->call('POST', '/webhooks/notifica', [], [], [], ['HTTP_NOTIFICA_SIGNATURE' => $cabecalho, 'CONTENT_TYPE' => 'application/json'], self::CORPO)
            ->assertOk()
            ->assertJson(['status' => 'sent']);

        $this->call('POST', '/webhooks/notifica', [], [], [], ['CONTENT_TYPE' => 'application/json'], self::CORPO)
            ->assertStatus(401)
            ->assertJson(['code' => 'invalid_signature']);
    }
}
