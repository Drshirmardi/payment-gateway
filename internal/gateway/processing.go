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
const sadadReconciliationWindow = 30 * time.Minute
const sadadVerifyInterval = 2 * time.Minute
const pendingCheckoutWindow = 15 * time.Minute

var callbackVerifyOffsets = [...]time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second}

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
		AND (verify_after<=? OR (? AND (status='REDIRECT_READY' OR (verify_after IS NULL AND updated_at<=?)))
		     OR (verify_after IS NULL AND bank_started_at>0 AND bank_started_at<=? AND updated_at<=?))
		RETURNING `+paymentColumns, lease, now, orderID, now, now, force, now-60, now-int64(sadadPaymentWindow.Seconds()), now-60))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	reply, verifyErr := g.bank.verify(ctx, p.BankToken)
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
		case "-1":
			// An inconclusive response must not be converted into a final failure.
			// Keep reconciling for the bounded recovery window; a later success wins.
		}
	}
	now = time.Now().Unix()
	if verifyErr != nil {
		slog.Warn("Sadad verify unavailable", "order", p.OrderID)
	}
	if p.BankStartedAt > 0 && now-p.BankStartedAt >= int64(sadadReconciliationWindow.Seconds()) {
		_, err = g.db.ExecContext(ctx, `UPDATE payments
			SET status='REQUIRES_RECONCILIATION',bank_code=?,verify_after=NULL,verify_lease_until=NULL,updated_at=?
			WHERE order_id=? AND verify_lease_until=?`, reply.Code, now, p.OrderID, lease)
		return err
	}
	reconciliationCutoff := now - int64(sadadReconciliationWindow.Seconds())
	nextVerify := min(nextVerificationAt(p, now), p.BankStartedAt+int64(sadadReconciliationWindow.Seconds()))
	_, err = g.db.ExecContext(ctx, `UPDATE payments
		SET status=CASE WHEN NOT ? AND bank_started_at>? THEN status ELSE 'REQUIRES_RECONCILIATION' END,
		bank_code=?,verify_after=CASE WHEN bank_started_at>? THEN ? END,verify_lease_until=NULL,updated_at=?
		WHERE order_id=? AND verify_lease_until=?`, force, reconciliationCutoff, reply.Code, reconciliationCutoff, nextVerify, now, p.OrderID, lease)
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
