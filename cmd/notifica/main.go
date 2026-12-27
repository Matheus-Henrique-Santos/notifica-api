// Comando notifica: servidor HTTP e tarefas de operação.
//
//	notifica serve                              # padrão
//	notifica migrate                            # aplica as migrations
//	notifica create-client --name Torque --scopes messages:write,messages:read
//	notifica healthcheck                        # usado pelo HEALTHCHECK da imagem (sem shell)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/config"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/httpapi"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/mailer"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/metrics"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/optout"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/queue"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/store"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/tracing"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/whatsapp"
)

func main() {
	// trace_id e span_id entram em toda linha escrita com o contexto da requisição ou do envio.
	log := slog.New(tracing.NewLogHandler(slog.NewJSONHandler(os.Stdout, nil)))
	cmd, args := "serve", os.Args[1:]
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(log)
	case "migrate":
		err = migrate(log)
	case "create-client":
		err = createClient(args)
	case "healthcheck":
		err = healthcheck()
	default:
		fmt.Fprintf(os.Stderr, "uso: notifica [serve|migrate|create-client|healthcheck]\n")
		os.Exit(2)
	}
	if err != nil {
		log.Error(cmd+" falhou", "err", err)
		os.Exit(1)
	}
}

func openStore(ctx context.Context) (config.Config, *store.Store, error) {
	cfg, err := config.FromEnv()
	if err != nil {
		return cfg, nil, err
	}
	s, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return cfg, nil, err
	}
	if err := s.WaitReady(ctx, 30*time.Second); err != nil {
		s.Close()
		return cfg, nil, err
	}
	return cfg, s, nil
}

func serve(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, s, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer s.Close()

	if cfg.AutoMigrate {
		n, err := s.Migrate(ctx)
		if err != nil {
			return err
		}
		log.Info("migrations aplicadas", "novas", n)
		// Índice da rodada de envelhecimento em segundo plano: a criação
		// (CONCURRENTLY) espera transações antigas do banco e não deve segurar a subida.
		go func() {
			if criou, err := s.EnsureAgingIndex(ctx); err != nil {
				log.Warn("índice do envelhecimento não criado; a rodada segue sem ele", "erro", err)
			} else if criou {
				log.Info("índice do envelhecimento criado")
			}
		}()
	}
	if cfg.DevSeed {
		criou, err := s.EnsureDevClient(ctx, config.DevKey)
		if err != nil {
			return err
		}
		log.Info("cliente de desenvolvimento pronto", "nome", "Matheus", "chave", config.DevKey, "criado_agora", criou)
	}

	var sealer *whatsapp.Sealer
	if cfg.WhatsAppTokenKey != "" {
		if sealer, err = whatsapp.NewSealer(cfg.WhatsAppTokenKey); err != nil {
			return err
		}
	}
	var wa queue.WhatsAppSender = queue.FakeWhatsApp{Accounts: s}
	if cfg.WhatsAppDriver == "cloud" {
		cloud, err := whatsapp.NewCloud(cfg.WhatsAppGraphURL, cfg.WhatsAppGraphVersion)
		if err != nil {
			return err
		}
		wa = queue.CloudWhatsApp{Accounts: s, Sealer: sealer, Cloud: cloud}
	}
	log.Info("canal WhatsApp", "driver", cfg.WhatsAppDriver, "credenciais", sealer != nil,
		"callback_de_status", cfg.WhatsAppAppSecret != "")
	log.Info("webhooks", "rede_interna_permitida", cfg.WebhookAllowPrivate)

	reg := metrics.New(s, log)
	q, err := queue.New(s, mailer.SMTP{
		Host: cfg.SMTPHost, Port: cfg.SMTPPort,
		Username: cfg.SMTPUsername, Password: cfg.SMTPPassword,
		Timeout: 10 * time.Second,
	}, cfg.MailFrom, log, queue.Options{
		WhatsApp:         wa,
		WebhookHTTP:      webhooks.NewHTTPClient(cfg.WebhookAllowPrivate, 10*time.Second),
		Workers:          cfg.QueueWorkers,
		ClientMaxRunning: clientMaxRunning(cfg.QueueClientMaxRunning),
		SweepInterval:    cfg.QueueSweepInterval,
		Aging:            queueAging(cfg.QueueAging),
		Metrics:          reg,
	})
	if err != nil {
		return err
	}
	// A fila usa o próprio ctx: o sinal de parada só para de buscar jobs novos
	// depois que o HTTP encerrar (Stop abaixo espera os envios em andamento).
	if err := q.Start(context.WithoutCancel(ctx)); err != nil {
		return err
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), queue.StopTimeout)
		defer cancel()
		if err := q.Stop(stopCtx); err != nil {
			log.Warn("fila: parada forçada", "err", err)
		}
	}()

	srv := &http.Server{
		Addr: fmt.Sprintf(":%d", cfg.Port),
		Handler: httpapi.New(httpapi.Deps{
			Store:   s,
			Queue:   q,
			DB:      s,
			Log:     log,
			OptOut:  optout.NewSigner(cfg.UnsubscribeSecret),
			BaseURL: cfg.PublicBaseURL,
			// A chave de desenvolvimento é pública: em production nunca autentica,
			// mesmo que um banco de dev tenha sido restaurado ali.
			BlockedKeys: blockedKeys(cfg),
			WhatsApp: httpapi.WhatsAppDeps{
				Store: s, Sealer: sealer,
				DevOutbox: cfg.WhatsAppDriver == "fake" && cfg.AppEnv != "production",
			},
			Webhooks: httpapi.WebhookDeps{
				Store: s, AllowPrivate: cfg.WebhookAllowPrivate,
				Meta: s, AppSecret: cfg.WhatsAppAppSecret, VerifyToken: cfg.WhatsAppVerifyToken,
			},
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	erros := make(chan error, 2)
	go func() {
		log.Info("notifica-api ouvindo", "porta", cfg.Port, "ambiente", cfg.AppEnv)
		erros <- srv.ListenAndServe()
	}()
	// /metrics num listener separado: a porta da API pode ser pública, a das
	// métricas fica só na rede interna (o compose não a publica).
	var metricsSrv *http.Server
	if cfg.MetricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", reg.Handler())
		metricsSrv = &http.Server{Addr: cfg.MetricsAddr, Handler: mux,
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second,
			IdleTimeout: 60 * time.Second, MaxHeaderBytes: 8 << 10}
		go func() {
			log.Info("métricas ouvindo", "endereco", cfg.MetricsAddr)
			if err := metricsSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				erros <- fmt.Errorf("métricas: %w", err)
			}
		}()
		defer func() { _ = metricsSrv.Close() }()
	}

	select {
	case err := <-erros:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		log.Info("encerrando (aguarda requisições em andamento)")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func migrate(log *slog.Logger) error {
	ctx := context.Background()
	_, s, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	n, err := s.Migrate(ctx)
	if err != nil {
		return err
	}
	log.Info("migrations aplicadas", "novas", n)
	criou, err := s.EnsureAgingIndex(ctx)
	if err != nil {
		return err
	}
	if ok, err := s.AgingIndexReady(ctx); err != nil {
		return err
	} else if !ok {
		log.Warn("índice do envelhecimento ainda não está pronto (outra réplica criando); a fila tenta de novo sozinha")
	} else {
		log.Info("índice do envelhecimento pronto", "criado_agora", criou)
	}
	return nil
}

func createClient(args []string) error {
	fs := flag.NewFlagSet("create-client", flag.ContinueOnError)
	name := fs.String("name", "", "nome do sistema cliente (ex.: Torque)")
	scopes := fs.String("scopes", "messages:write,messages:read", "escopos separados por vírgula (messages:write, messages:read, admin)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx := context.Background()
	_, s, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	var lista []string
	for _, sc := range strings.Split(*scopes, ",") {
		if sc = strings.TrimSpace(sc); sc != "" {
			lista = append(lista, sc)
		}
	}
	c, key, err := s.CreateClient(ctx, *name, lista)
	if err != nil {
		return err
	}
	fmt.Printf("Cliente %q criado (id %s, escopos %s).\n", c.Name, c.ID, strings.Join(c.Scopes, ","))
	fmt.Printf("Chave de API (guarde agora; ela não é mostrada de novo):\n%s\n", key)
	return nil
}

func healthcheck() error {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8090"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health respondeu %d", resp.StatusCode)
	}
	return nil
}

// blockedKeys lista as chaves recusadas no ambiente (a de desenvolvimento, em production).
func blockedKeys(cfg config.Config) []string {
	if cfg.AppEnv == "production" {
		return []string{config.DevKey}
	}
	return nil
}

// queueAging traduz QUEUE_AGING (0 = desligado) para a fila, onde 0 é "use o
// padrão" e negativo desliga.
func queueAging(d time.Duration) time.Duration {
	if d == 0 {
		return -1
	}
	return d
}

// clientMaxRunning traduz QUEUE_CLIENT_MAX_RUNNING (0 = sem teto) para a fila,
// onde 0 é "use o padrão" e negativo desliga o teto.
func clientMaxRunning(n int) int {
	if n == 0 {
		return -1
	}
	return n
}
