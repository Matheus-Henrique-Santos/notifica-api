<?php

namespace NotificaApi\Laravel\Http\Middleware;

use Closure;
use Illuminate\Http\Request;
use NotificaApi\Laravel\InvalidWebhookSignature;
use NotificaApi\Laravel\WebhookSignature;
use Symfony\Component\HttpFoundation\Response;

/**
 * Recusa (401) entregas sem assinatura válida e deixa o evento conferido em
 * $request->attributes->get('notifica_event').
 *
 *     Route::post('/webhooks/notifica', NotificaWebhookController::class)->middleware('notifica.webhook');
 */
class VerifyNotificaSignature
{
    public function handle(Request $request, Closure $next): Response
    {
        try {
            $evento = WebhookSignature::verify(
                $request->getContent(),
                $request->header(WebhookSignature::HEADER),
                (string) config('notifica.webhook_secret'),
                (int) config('notifica.webhook_tolerance', 300),
            );
        } catch (InvalidWebhookSignature $e) {
            return response()->json(
                ['type' => 'about:blank', 'title' => 'Não autenticado', 'status' => 401, 'code' => 'invalid_signature', 'detail' => $e->getMessage()],
                401,
                ['Content-Type' => 'application/problem+json'],
            );
        }

        $request->attributes->set('notifica_event', $evento);

        return $next($request);
    }
}
