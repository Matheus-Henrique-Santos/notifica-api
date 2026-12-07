<?php

namespace NotificaApi\Laravel;

use Illuminate\Routing\Router;
use Illuminate\Support\ServiceProvider;
use NotificaApi\Laravel\Http\Middleware\VerifyNotificaSignature;

class NotificaServiceProvider extends ServiceProvider
{
    public function register(): void
    {
        $this->mergeConfigFrom(__DIR__.'/../config/notifica.php', 'notifica');

        $this->app->singleton(NotificaClient::class, fn ($app) => new NotificaClient(
            (string) $app['config']->get('notifica.url'),
            (string) $app['config']->get('notifica.key'),
            (int) $app['config']->get('notifica.timeout', 15),
            (int) $app['config']->get('notifica.retries', 2),
        ));
    }

    public function boot(): void
    {
        $this->publishes([__DIR__.'/../config/notifica.php' => config_path('notifica.php')], 'notifica-config');

        $this->app->make(Router::class)->aliasMiddleware('notifica.webhook', VerifyNotificaSignature::class);
    }
}
