package gateway

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

const (
	pending        = "PENDING"
	starting       = "STARTING"
	redirectReady  = "REDIRECT_READY"
	reconciliation = "REQUIRES_RECONCILIATION"
	paid           = "PAID"
	failed         = "FAILED"
)

const paymentColumns = "order_id,id,checkout_token,client,reference,amount,description,status,COALESCE(bank_token,''),bank_code,bank_reference,return_url,callback_reason,bank_started_at,callback_received_at"

type payment struct {
	OrderID                                                            int64
	ID, CheckoutToken, Client, Reference                               string
	Amount                                                             int64
	Description, Status, BankToken, BankCode, BankReference, ReturnURL string
	CallbackReason                                                     string
	BankStartedAt, CallbackReceivedAt                                  int64
}

type createPayment struct {
	Reference   string `json:"reference"`
	Amount      int64  `json:"amount"`
	Description string `json:"description"`
	ReturnURL   string `json:"returnUrl,omitempty"`
}

type paymentView struct {
	ID                  string `json:"paymentId"`
	Reference           string `json:"reference"`
	Amount              int64  `json:"amount"`
	Currency            string `json:"currency"`
	Status              string `json:"status"`
	Outcome             string `json:"outcome,omitempty"`
	CheckoutURL         string `json:"checkoutUrl"`
	CheckoutReady       bool   `json:"checkoutReady"`
	BankReference       string `json:"bankReference,omitempty"`
	ResultCode          string `json:"providerResultCode,omitempty"`
	FailureReason       string `json:"failureReason,omitempty"`
	CancellationPending       bool `json:"cancellationPending,omitempty"`
	RetryRequiresConfirmation bool `json:"retryRequiresConfirmation,omitempty"`
}

func (p payment) view(origin string) paymentView {
	reason := ""
	if p.Status == failed {
		if p.CallbackReason == "USER_CANCELLED" {
			reason = p.CallbackReason
		} else if p.BankCode == "PAYMENT_EXPIRED" || (p.BankToken != "" && p.BankCode == "101") {
			reason = "PAYMENT_EXPIRED"
		} else if p.BankToken != "" && p.BankCode == "-1" && p.CallbackReason != "" {
			reason = "PAYMENT_FAILED"
		} else if p.BankToken != "" && p.BankCode == "-1" {
			reason = "PAYMENT_EXPIRED"
		}
	}
	outcome := ""
	switch p.Status {
	case paid:
		outcome = paid
	case failed:
		outcome = failed
		switch reason {
		case "USER_CANCELLED":
			outcome = "CANCELLED"
		case "PAYMENT_EXPIRED":
			outcome = "EXPIRED"
		}
	}
	return paymentView{
		Outcome: outcome,
		ID:      p.ID, Reference: p.Reference, Amount: p.Amount, Currency: "IRR",
		Status: p.Status, CheckoutURL: origin + "/pay/checkout/" + p.CheckoutToken,
		CheckoutReady: p.Status == pending || p.canResumeBank(),
		BankReference: p.BankReference, ResultCode: p.BankCode, FailureReason: reason,
		CancellationPending: p.cancellationPending(),
		RetryRequiresConfirmation: p.retryRequiresConfirmation(),
	}
}

// Retry is a customer action, not a financial conclusion. A negative browser
// return and Verify -1 may still be followed by a valid late settlement.
func (p payment) retryRequiresConfirmation() bool {
	if p.Status != reconciliation || p.BankToken == "" || p.BankCode != "-1" {
		return false
	}
	switch p.CallbackReason {
	case "USER_CANCELLED", "BANK_UNSUCCESSFUL", "BANK_RETURNED":
		return true
	default:
		return false
	}
}

func (p payment) cancellationPending() bool {
	return p.CallbackReason == "USER_CANCELLED" && (p.Status == redirectReady || p.Status == reconciliation)
}

func (p payment) bankDeadline() int64 {
	return p.BankStartedAt + int64(sadadPaymentWindow.Seconds())
}

func (p payment) canResumeBank() bool {
	return (p.Status == redirectReady || p.Status == reconciliation) && p.BankToken != "" &&
		p.CallbackReason == "" && p.BankCode != "VERIFY_MISMATCH" && p.BankStartedAt > 0 &&
		time.Now().Unix() < p.bankDeadline()
}

type scanner interface{ Scan(...any) error }

func readPayment(row scanner) (p payment, err error) {
	err = row.Scan(&p.OrderID, &p.ID, &p.CheckoutToken, &p.Client, &p.Reference, &p.Amount,
		&p.Description, &p.Status, &p.BankToken, &p.BankCode, &p.BankReference, &p.ReturnURL, &p.CallbackReason, &p.BankStartedAt, &p.CallbackReceivedAt)
	return
}

func openStore(ctx context.Context, path, mode string, firstOrderID int64) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	databaseURL := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
	if absolute[0] != '/' {
		databaseURL.Path = "/" + databaseURL.Path
	}
	databaseURL.RawQuery = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	db, err := sql.Open("sqlite", databaseURL.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := initStore(ctx, db, mode, firstOrderID); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func initStore(ctx context.Context, db *sql.DB, mode string, firstOrderID int64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	if err := ensurePaymentColumn(ctx, tx, "return_url",
		"ALTER TABLE payments ADD COLUMN return_url TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensurePaymentColumn(ctx, tx, "callback_reason",
		"ALTER TABLE payments ADD COLUMN callback_reason TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensurePaymentColumn(ctx, tx, "callback_received_at",
		"ALTER TABLE payments ADD COLUMN callback_received_at INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_settings (id,mode,next_order_id) VALUES (1,?,?)
		ON CONFLICT (id) DO NOTHING`, mode, firstOrderID); err != nil {
		return err
	}
	var storedMode string
	if err := tx.QueryRowContext(ctx, "SELECT mode FROM gateway_settings WHERE id=1").Scan(&storedMode); err != nil {
		return err
	}
	if mode != storedMode {
		return errors.New("database mode differs from configured gateway mode")
	}
	if _, err := tx.ExecContext(ctx, "UPDATE gateway_settings SET next_order_id=max(next_order_id,?) WHERE id=1", firstOrderID); err != nil {
		return err
	}
	// Recover previously parked orders after upgrade without requiring an API read.
	if mode == "live" {
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE payments SET verify_after=?
			WHERE verify_after IS NULL AND bank_token IS NOT NULL AND bank_code!='VERIFY_MISMATCH'
			AND status IN ('REDIRECT_READY','REQUIRES_RECONCILIATION')
			AND max(bank_started_at,callback_received_at)>?`, now, now-int64(recoveryWindow.Seconds())); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func ensurePaymentColumn(ctx context.Context, tx *sql.Tx, column, migration string) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info(payments)")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			return err
		}
		if name == column {
			return rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, migration)
	return err
}

func randomID(size int) string {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

var errReferenceConflict = errors.New("reference already exists with different payment details")

func (g *Gateway) create(ctx context.Context, client string, input createPayment) (payment, bool, error) {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return payment{}, false, err
	}
	defer tx.Rollback()

	p, err := readPayment(tx.QueryRowContext(ctx, "SELECT "+paymentColumns+" FROM payments WHERE client=? AND reference=?", client, input.Reference))
	if err == nil {
		if p.Amount != input.Amount || p.Description != input.Description {
			return payment{}, false, errReferenceConflict
		}
		if input.ReturnURL == "" || p.ReturnURL == input.ReturnURL {
			return p, false, nil
		}
		if p.ReturnURL != "" {
			return payment{}, false, errReferenceConflict
		}
		// Payments created before return URLs were supported can receive their first destination on retry.
		if _, err := tx.ExecContext(ctx, "UPDATE payments SET return_url=? WHERE order_id=?", input.ReturnURL, p.OrderID); err != nil {
			return payment{}, false, err
		}
		p.ReturnURL = input.ReturnURL
		return p, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return payment{}, false, err
	}

	var orderID int64
	err = tx.QueryRowContext(ctx, "UPDATE gateway_settings SET next_order_id=next_order_id+1 WHERE id=1 RETURNING next_order_id-1").Scan(&orderID)
	if err != nil {
		return payment{}, false, err
	}
	now := time.Now().Unix()
	p, err = readPayment(tx.QueryRowContext(ctx, `INSERT INTO payments
		(order_id,id,checkout_token,client,reference,amount,description,return_url,status,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,'PENDING',?,?) RETURNING `+paymentColumns,
		orderID, randomID(16), randomID(32), client, input.Reference, input.Amount, input.Description, input.ReturnURL, now, now))
	if err != nil {
		return payment{}, false, err
	}
	return p, true, tx.Commit()
}

func (g *Gateway) settle(ctx context.Context, orderID int64, status, code, reference string, expectedDue int64) error {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	p, err := readPayment(tx.QueryRowContext(ctx, `UPDATE payments
		SET status=?,bank_code=?,bank_reference=?,verify_after=NULL,verify_lease_until=NULL,updated_at=?
		WHERE order_id=? AND status IN ('STARTING','REDIRECT_READY','REQUIRES_RECONCILIATION') AND (CASE WHEN status='STARTING' THEN verify_after ELSE verify_lease_until END)=?
		RETURNING `+paymentColumns, status, code, reference, now, orderID, expectedDue))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if g.clients[p.Client].WebhookURL != "" {
		event := webhookEvent{ID: p.ID + "." + status, Type: "payment." + map[string]string{paid: "paid", failed: "failed"}[status], Client: p.Client,
			PaymentID: p.ID, Reference: p.Reference, Amount: p.Amount, Currency: "IRR", Status: status, BankReference: reference}
		view := p.view("")
		event.Outcome, event.FailureReason = view.Outcome, view.FailureReason
		payload, err := json.Marshal(event)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO outbox (payment_id,payload,next_at) VALUES (?,?,?)", p.ID, string(payload), now); err != nil {
			return fmt.Errorf("queue payment notification: %w", err)
		}
	}
	return tx.Commit()
}

func (g *Gateway) expireUnstarted(ctx context.Context, cutoff int64) error {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT order_id FROM payments WHERE status='PENDING' AND created_at<=? ORDER BY created_at LIMIT 100`, cutoff)
	if err != nil {
		return err
	}
	var orderIDs []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		orderIDs = append(orderIDs, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, orderID := range orderIDs {
		p, updateErr := readPayment(tx.QueryRowContext(ctx, `UPDATE payments SET status='FAILED',bank_code='PAYMENT_EXPIRED',updated_at=?
			WHERE order_id=? AND status='PENDING' AND created_at<=? RETURNING `+paymentColumns, time.Now().Unix(), orderID, cutoff))
		if errors.Is(updateErr, sql.ErrNoRows) {
			continue
		}
		if updateErr != nil {
			return updateErr
		}
		if g.clients[p.Client].WebhookURL != "" {
			event := webhookEvent{ID: p.ID + "." + failed, Type: "payment.failed", Client: p.Client, PaymentID: p.ID, Reference: p.Reference, Amount: p.Amount, Currency: "IRR", Status: failed}
			event.Outcome, event.FailureReason = "EXPIRED", "PAYMENT_EXPIRED"
			payload, marshalErr := json.Marshal(event)
			if marshalErr != nil {
				return marshalErr
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO outbox (payment_id,payload,next_at) VALUES (?,?,?)", p.ID, string(payload), time.Now().Unix()); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (g *Gateway) expirePendingToken(ctx context.Context, token string, cutoff int64) error {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := readPayment(tx.QueryRowContext(ctx, `UPDATE payments
		SET status='FAILED',bank_code='PAYMENT_EXPIRED',updated_at=?
		WHERE checkout_token=? AND status='PENDING' AND created_at<=? RETURNING `+paymentColumns,
		time.Now().Unix(), token, cutoff))
	if errors.Is(err, sql.ErrNoRows) {
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if g.clients[p.Client].WebhookURL != "" {
		event := webhookEvent{ID: p.ID + "." + failed, Type: "payment.failed", Client: p.Client,
			PaymentID: p.ID, Reference: p.Reference, Amount: p.Amount, Currency: "IRR", Status: failed}
		event.Outcome, event.FailureReason = "EXPIRED", "PAYMENT_EXPIRED"
		payload, err := json.Marshal(event)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO outbox (payment_id,payload,next_at) VALUES (?,?,?)", p.ID, string(payload), time.Now().Unix()); err != nil {
			return fmt.Errorf("queue expired payment notification: %w", err)
		}
	}
	return tx.Commit()
}
