<?php

namespace NotificaApi\Laravel\Tests;

use NotificaApi\Laravel\NotificaServiceProvider;
use Orchestra\Testbench\TestCase as Orchestra;

abstract class TestCase extends Orchestra
{
    protected function getPackageProviders($app): array
    {
        return [NotificaServiceProvider::class];
    }

    protected function defineEnvironment($app): void
    {
        $app['config']->set('notifica.url', 'http://notifica.test');
        $app['config']->set('notifica.key', 'nt_teste');
        $app['config']->set('notifica.webhook_secret', 'whsec_teste');
        $app['config']->set('notifica.retries', 1);
    }
}
