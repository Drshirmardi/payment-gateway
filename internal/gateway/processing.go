package gateway

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

const bankLease = 30 * time.Second
const sadadPaymentWindow = 15 * time.Minute
const recoveryWindow = 24 * time.Hour
const sadadVerifyInterval = 2 * time.Minute
const pendingCheckoutWindow = 15 * time.Minute

var callbackVerifyOffsets = [...]time.Duration{3 * time.Second, 10 * time.Second, 30 * time.Second}

func (g *Gateway) start(ctx context.Context, token string) (payment, error) {
	now := time.Now().Unix()
	due := now + int64(bankLease.Seconds())
	p, err := readPayment(g.db.QueryRowContext(ctx, `UPDATE payments
		SET status='STARTING',verify_after=?,updated_at=?,bank_started_at=?
		WHERE checkout_token=? AND status='PENDING' AND created_at>? RETURNING `+paymentColumns,
		due, now, now, token, now-int64(pendingCheckoutWindow.Seconds())))
	if errors.Is(err, sql.ErrNoRows) {
		if expireErr := g.expirePendingToken(ctx, token, now-int64(pendingCheckoutWindow.Seconds())); expireErr != nil {
			return payment{}, expireErr
		}
		return g.byCheckout(ctx, token)
	}
	if err != nil {
		return payment{}, err
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	reply, requestErr := g.bank.request(ctx, p)
	switch {
	case requestErr != nil || (reply.Code == "0" && reply.Token == "") || reply.Code == "1011":
		_, err = g.db.ExecContext(ctx, `UPDATE payments SET status='REQUIRES_RECONCILIATION',bank_code=?,verify_after=NULL,updated_at=?
			WHERE order_id=? AND status='STARTING' AND verify_after=?`, reply.Code, time.Now().Unix(), p.OrderID, due)
		slog.Warn("Sadad request needs reconciliation", "order", p.OrderID, "code", reply.Code)
	case reply.Code != "0":
		err = g.settle(ctx, p.OrderID, failed, reply.Code, "", due)
	default:
		var verifyAt any
		if g.mode == "live" {
			verifyAt = time.Now().Add(sadadVerifyInterval).Unix()
		}
		_, err = g.db.ExecContext(ctx, `UPDATE payments SET status='REDIRECT_READY',bank_token=?,bank_code=?,verify_after=?,updated_at=?
			WHERE order_id=? AND status='STARTING' AND verify_after=?`, reply.Token, reply.Code, verifyAt, time.Now().Unix(), p.OrderID, due)
	}
	if err != nil {
		return payment{}, err
	}
	return g.byCheckout(ctx, token)
}

func (g *Gateway) byCheckout(ctx context.Context, token string) (payment, error) {
	return readPayment(g.db.QueryRowContext(ctx, "SELECT "+paymentColumns+" FROM payments WHERE checkout_token=?", token))
}

func (g *Gateway) verify(ctx context.Context, orderID int64, force bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	now := time.Now().Unix()
	lease := now + int64(bankLease.Seconds())
	p, err := readPayment(g.db.QueryRowContext(ctx, `UPDATE payments SET verify_lease_until=?,updated_at=?
		WHERE order_id=? AND bank_token IS NOT NULL AND status IN ('REDIRECT_READY','REQUIRES_RECONCILIATION')
		AND (verify_lease_until IS NULL OR verify_lease_until<=?)
		AND bank_code!='VERIFY_MISMATCH'
		AND (verify_after<=? OR (? AND status='REDIRECT_READY'))
		RETURNING `+paymentColumns, lease, now, orderID, now, now, force))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	// Reserve time to persist the retry even when the network deadline expires.
	bankCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	attemptAt := time.Now().Unix()
	reply, verifyErr := g.bank.verify(bankCtx, p.BankToken)
	stop()
	if verifyErr == nil {
		if p.CallbackReason != "" {
			slog.Info("Sadad verify after browser return", "order", p.OrderID, "code", reply.Code)
		}
		switch reply.Code {
		case "0", "100":
			if reply.OrderID == p.OrderID && reply.Amount == p.Amount {
				return g.settle(ctx, p.OrderID, paid, reply.Code, reply.Reference, lease)
			}
			_, err := g.db.ExecContext(ctx, `UPDATE payments SET status='REQUIRES_RECONCILIATION',bank_code='VERIFY_MISMATCH',verify_after=NULL,verify_lease_until=NULL,updated_at=?
				WHERE order_id=? AND verify_lease_until=?`, time.Now().Unix(), p.OrderID, lease)
			slog.Error("Sadad verification mismatch", "order", p.OrderID)
			return err
		case "101":
			return g.settle(ctx, p.OrderID, failed, reply.Code, "", lease)
		}
	}
	now = time.Now().Unix()
	if verifyErr != nil {
		slog.Warn("Sadad verify unavailable", "order", p.OrderID)
	}
	// A browser return and Verify -1 do not prove cancellation. Separate
	// negative replies from transport failures, and never retry on a GET.
	next := nextVerificationAt(p, now)
	start := max(p.BankStartedAt, p.CallbackReceivedAt)
	if verifyErr == nil && reply.Code == "-1" && p.CallbackReason != "" && p.CallbackReason != "BANK_SUCCESS" {
		// Avoid a rapid retry loop when Sadad has no matching transaction.
		// Recheck after propagation, then space probes out within the payment window.
		if p.CallbackReceivedAt > 0 && now < p.CallbackReceivedAt+30 {
			next = p.CallbackReceivedAt + 30
		} else {
			next = min(now+int64(sadadVerifyInterval.Seconds())*2, start+int64(sadadPaymentWindow.Seconds()))
		}
	}
	var due any = next
	switch {
	case now >= start+int64(recoveryWindow.Seconds()):
		due = nil
		slog.Warn("Sadad merchant reconciliation required", "order", p.OrderID)
	case now >= start+int64(sadadPaymentWindow.Seconds()):
		// Sparse recovery probes after the interactive window, including
		// one final attempt at the recovery deadline.
		due = min(now+(now-start), start+int64(recoveryWindow.Seconds()))
	}
	// An attempt started before expiry cannot substitute for the final check.
	// Returning from the browser never extends the original checkout deadline.
	if deadline := p.bankDeadline(); p.BankStartedAt > 0 && attemptAt < deadline {
		due = min(next, deadline)
	}
	// A callback may have arrived while this worker held the lease.
	// Preserve its immediate verification if this attempt was inconclusive.
	_, err = g.db.ExecContext(ctx, `UPDATE payments
		SET status=CASE WHEN callback_reason!='' OR bank_started_at<=? THEN 'REQUIRES_RECONCILIATION' ELSE status END,
		bank_code=CASE WHEN callback_reason!=? THEN '' ELSE ? END,verify_after=CASE WHEN callback_reason!=? THEN ? ELSE ? END,
		verify_lease_until=NULL,updated_at=? WHERE order_id=? AND verify_lease_until=?`,
		now-int64(sadadPaymentWindow.Seconds()), p.CallbackReason, reply.Code, p.CallbackReason, now, due, now, p.OrderID, lease)
	return err
}

func (g *Gateway) reconcile(ctx context.Context) error {
	now := time.Now().Unix()
	if err := g.expireUnstarted(ctx, now-int64(pendingCheckoutWindow.Seconds())); err != nil {
		return err
	}
	// A crash or timeout after sending PaymentRequest cannot safely issue it again.
	if _, err := g.db.ExecContext(ctx, `UPDATE payments SET status='REQUIRES_RECONCILIATION',verify_after=NULL,updated_at=?
		WHERE status='STARTING' AND verify_after<=?`, now, now); err != nil {
		return err
	}

	// Claim the transition only once, including old schedules that skipped
	// the boundary. The normal verification lease protects the bank call.
	if g.mode == "live" {
		if _, err := g.db.ExecContext(ctx, `UPDATE payments
			SET status='REQUIRES_RECONCILIATION', verify_after=min(COALESCE(verify_after,?),?), updated_at=?
			WHERE status='REDIRECT_READY' AND bank_token IS NOT NULL AND bank_started_at>0
			AND bank_started_at<=? AND bank_code!='VERIFY_MISMATCH'`,
			now, now, now, now-int64(sadadPaymentWindow.Seconds())); err != nil {
			return err
		}
	}
	for range 8 {
		var orderID int64
		err := g.db.QueryRowContext(ctx, `SELECT order_id FROM payments
			WHERE bank_token IS NOT NULL AND status IN ('REDIRECT_READY','REQUIRES_RECONCILIATION')
			AND verify_after<=? AND (verify_lease_until IS NULL OR verify_lease_until<=?) ORDER BY verify_after LIMIT 1`, now, now).Scan(&orderID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := g.verify(ctx, orderID, false); err != nil {
			return err
		}
	}
	return nil
}

func nextVerificationAt(p payment, now int64) int64 {
	if p.CallbackReceivedAt > 0 && p.CallbackReason != "" {
		elapsed := time.Duration(now-p.CallbackReceivedAt) * time.Second
		for _, offset := range callbackVerifyOffsets {
			if elapsed < offset {
				return p.CallbackReceivedAt + int64(offset.Seconds())
			}
		}
	}
	return now + int64(sadadVerifyInterval.Seconds())
}
