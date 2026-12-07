package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/store"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/webhooks"
)

// WebhookArgs é o job "entregar o evento X ao webhook Y" (só o id da entrega).
type WebhookArgs struct {
	DeliveryID string `json:"delivery_id"`
}

// Kind identifica o tipo de job no River.
func (WebhookArgs) Kind() string { return "deliver_webhook" }

// scheduleWebhooks insere os jobs das entregas na transação do evento.
func scheduleWebhooks(c *river.Client[pgx.Tx]) store.DeliveryScheduler {
	return func(ctx context.Context, tx pgx.Tx, ids []string) error {
		params := make([]river.InsertManyParams, len(ids))
		for i, id := range ids {
			params[i] = river.InsertManyParams{
				Args:       WebhookArgs{DeliveryID: id},
				InsertOpts: &river.InsertOpts{MaxAttempts: webhooks.MaxAttempts},
			}
		}
		_, err := c.InsertManyTx(ctx, tx, params)
		return err
	}
}

type webhookWorker struct {
	river.WorkerDefaults[WebhookArgs]
	store *store.Store
	http  *http.Client
	log   *slog.Logger
}

func (w *webhookWorker) Timeout(*river.Job[WebhookArgs]) time.Duration { return 30 * time.Second }

func (w *webhookWorker) Work(ctx context.Context, job *river.Job[WebhookArgs]) error {
	d, err := w.store.WebhookDelivery(ctx, job.Args.DeliveryID)
	if errors.Is(err, webhooks.ErrNotFound) {
		return river.JobCancel(fmt.Errorf("entrega %s não existe", job.Args.DeliveryID))
	}
	if err != nil {
		return err
	}
	if d.Status != webhooks.DeliveryPending {
		return nil // já concluída (job repetido)
	}
	record := func(status string, code int, msg string) error {
		recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return w.store.RecordWebhookAttempt(recCtx, d.ID, status, code, msg, job.Attempt)
	}
	if !d.Active {
		err := errors.New("webhook removido")
		if rerr := record(webhooks.DeliveryFailed, 0, err.Error()); rerr != nil {
			return rerr
		}
		return river.JobCancel(err)
	}

	code, sendErr := w.post(ctx, d)
	if sendErr == nil {
		return record(webhooks.DeliveryDelivered, code, "")
	}
	status := webhooks.DeliveryPending
	if job.Attempt >= job.MaxAttempts {
		status = webhooks.DeliveryFailed
	}
	w.log.Warn("webhook falhou", "delivery", d.ID, "webhook", d.WebhookID, "attempt", job.Attempt, "err", sendErr)
	if err := record(status, code, sendErr.Error()); err != nil {
		return errors.Join(sendErr, err)
	}
	return sendErr
}

// post envia o evento assinado; qualquer 2xx confirma a entrega.
func (w *webhookWorker) post(ctx context.Context, d store.PendingDelivery) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(d.Payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "notifica-api-webhooks/1")
	req.Header.Set(webhooks.SignatureHeader, webhooks.Sign(d.Secret, time.Now(), d.Payload))
	req.Header.Set(webhooks.EventHeader, d.EventType)
	req.Header.Set(webhooks.DeliveryHeader, d.ID)
	resp, err := w.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("receptor respondeu %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}
