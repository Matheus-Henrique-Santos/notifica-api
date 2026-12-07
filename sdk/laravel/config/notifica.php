<?php

return [
    // Endereço da notifica-api (no PC: ./dev.sh up sobe em http://localhost:8090).
    'url' => env('NOTIFICA_API_URL', 'http://localhost:8090'),

    // Chave nt_… do cliente (no ambiente local: nt_dev_matheus_123).
    'key' => env('NOTIFICA_API_KEY'),

    // Segredo whsec_… devolvido ao criar o webhook (só aparece uma vez).
    'webhook_secret' => env('NOTIFICA_API_WEBHOOK_SECRET'),

    // Janela aceita para o timestamp da assinatura, em segundos.
    'webhook_tolerance' => (int) env('NOTIFICA_API_WEBHOOK_TOLERANCE', 300),

    // Tempo máximo de cada requisição, em segundos.
    'timeout' => (int) env('NOTIFICA_API_TIMEOUT', 15),

    // Novas tentativas em 502/503/504 e em queda de conexão (envio só com dedupe_key).
    'retries' => (int) env('NOTIFICA_API_RETRIES', 2),
];
