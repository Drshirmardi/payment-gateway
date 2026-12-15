package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type webhookEvent struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	Client        string `json:"client"`
	PaymentID     string `json:"paymentId"`
	Reference     string `json:"reference"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	Status        string `json:"status"`
	BankReference string `json:"bankReference,omitempty"`
	Outcome       string `json:"outcome,omitempty"`
	FailureReason string `json:"failureReason,omitempty"`
}

func (g *Gateway) RunWorkers(ctx context.Context) {
	var workers sync.WaitGroup
	for name, run := range map[string]func(context.Context) error{"reconciliation": g.reconcile, "webhooks": g.dispatchWebhooks} {
		workers.Go(func() {
			interval := 5 * time.Second
			if name == "reconciliation" {
				interval = time.Second
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				if ctx.Err() != nil {
					return
				}
				if err := run(ctx); err != nil && ctx.Err() == nil {
					slog.Error("worker operation failed", "worker", name, "type", errorType(err))
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	workers.Wait()
}

func (g *Gateway) dispatchWebhooks(ctx context.Context) error {
	for range 8 {
		now := time.Now().Unix()
		var paymentID, clientName, payload string
		var attempt int
		lease := now + 30
		err := g.db.QueryRowContext(ctx, `UPDATE outbox SET attempts=attempts+1,next_at=?
			WHERE payment_id=(SELECT payment_id FROM outbox WHERE delivered_at IS NULL AND next_at<=? ORDER BY next_at LIMIT 1)
			RETURNING payment_id,(SELECT client FROM payments WHERE id=outbox.payment_id),payload,attempts`,
			lease, now).Scan(&paymentID, &clientName, &payload, &attempt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		client := g.clients[clientName]
		if client.WebhookURL != "" && g.deliver(ctx, client, payload) {
			_, err = g.db.ExecContext(ctx, "UPDATE outbox SET delivered_at=? WHERE payment_id=? AND next_at=?", time.Now().Unix(), paymentID, lease)
		} else {
			delay := min(3600, 15*(1<<min(attempt-1, 8)))
			_, err = g.db.ExecContext(ctx, "UPDATE outbox SET next_at=? WHERE payment_id=? AND next_at=?", time.Now().Unix()+int64(delay), paymentID, lease)
			slog.Warn("payment webhook will retry", "payment", paymentID, "attempt", attempt)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (g *Gateway) deliver(ctx context.Context, client Client, payload string) bool {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, client.WebhookURL, strings.NewReader(payload))
	if err != nil {
		return false
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature := hmac.New(sha256.New, []byte(client.WebhookSecret))
	_, _ = signature.Write([]byte(timestamp + "." + payload))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Payment-Timestamp", timestamp)
	r.Header.Set("X-Payment-Signature", "sha256="+hex.EncodeToString(signature.Sum(nil)))
	response, err := g.webhookHTTP.Do(r)
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode >= 200 && response.StatusCode < 300
}
