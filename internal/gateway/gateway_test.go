package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sampleAPIKey = "sample-mushroom-test-api-key-only"
const sampleWebhookKey = "sample-webhook-signature-test-key"

func testConfig(t *testing.T, mode, webhookURL string) Config {
	t.Helper()
	return Config{
		Mode: mode, Origin: "https://merchant.example", DBPath: filepath.Join(t.TempDir(), "payments.sqlite"), FirstOrderID: 42,
		MerchantID: "123", TerminalID: "45", TerminalKey: base64.StdEncoding.EncodeToString([]byte("0123456789abcdefghijklmn")),
		Clients: map[string]Client{
			"mushroom": {APIKey: sampleAPIKey, WebhookURL: webhookURL, WebhookSecret: sampleWebhookKey},
			"mana":     {APIKey: "sample-mana-test-api-key-test-only"},
		},
	}
}

func openTestGateway(t *testing.T, cfg Config) *Gateway {
	t.Helper()
	g, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	return g
}

func request(handler http.Handler, method, path, contentType, body, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func decodePayment(t *testing.T, response *httptest.ResponseRecorder, wantStatus int) paymentView {
	t.Helper()
	if response.Code != wantStatus {
		t.Fatalf("want HTTP %d, received %d: %s", wantStatus, response.Code, response.Body.String())
	}
	var view paymentView
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	return view
}

const createPath = "/pay/api/v1/payments"
const paymentJSON = `{"reference":"order-1","amount":1250000,"description":"خرید ارزیابی"}`

func TestMockCheckoutAndBackup(t *testing.T) {
	cfg := testConfig(t, "mock", "")
	g := openTestGateway(t, cfg)
	handler := g.Handler()
	if got := request(handler, "POST", createPath, "application/json", paymentJSON, ""); got.Code != 401 {
		t.Fatal(got.Code)
	}
	created := decodePayment(t, request(handler, "POST", createPath, "application/json", paymentJSON, sampleAPIKey), 201)
	got := decodePayment(t, request(handler, "POST", createPath, "application/json", paymentJSON, sampleAPIKey), 200)
	if got != created {
		t.Fatalf("idempotent response differs: %#v vs %#v", got, created)
	}
	if got := request(handler, "POST", createPath, "application/json", strings.Replace(paymentJSON, "1250000", "250", 1), sampleAPIKey); got.Code != 409 {
		t.Fatal(got.Code)
	}
	if got := request(handler, "GET", createPath+"/"+created.ID, "", "", cfg.Clients["mana"].APIKey); got.Code != 404 {
		t.Fatal(got.Code)
	}

	page := request(handler, "GET", created.CheckoutURL, "", "", "")
	if page.Code != 200 || !strings.Contains(page.Body.String(), "۱۲۵٬۰۰۰") {
		t.Fatalf("checkout page status %d", page.Code)
	}
	nonce := assertSpinnerPage(t, page)
	if !strings.Contains(page.Body.String(), `<form id="payment-form" method="post" hidden>`) {
		t.Fatal("checkout has no form for automatic submission")
	}
	if nextNonce := assertSpinnerPage(t, request(handler, "GET", created.CheckoutURL, "", "", "")); nonce == nextNonce {
		t.Fatal("checkout reused a script nonce")
	}
	start := request(handler, "POST", created.CheckoutURL, "", "", "")
	if start.Code != 303 || !strings.HasPrefix(start.Header().Get("Location"), "/pay/mock/") {
		t.Fatal(start.Code, start.Header())
	}
	mockURL := start.Header().Get("Location")
	before := decodePayment(t, request(handler, "GET", createPath+"/"+created.ID, "", "", sampleAPIKey), 200)
	if before.Status != redirectReady {
		t.Fatal(before.Status)
	}
	confirmed := request(handler, "POST", mockURL, "", "", "")
	if confirmed.Code != 303 {
		t.Fatal(confirmed.Code)
	}
	result := request(handler, "GET", confirmed.Header().Get("Location"), "", "", "")
	if result.Code != 200 || !strings.Contains(result.Body.String(), "پرداخت موفق") {
		t.Fatalf("result page status %d", result.Code)
	}
	if strings.Contains(result.Body.String(), "<script") {
		t.Fatal("result should not run automatic requests or redirects")
	}
	final := decodePayment(t, request(handler, "GET", createPath+"/"+created.ID, "", "", sampleAPIKey), 200)
	if final.Status != paid || final.BankReference != "mock-42" {
		t.Fatalf("unexpected result: %#v", final)
	}

	snapshot := filepath.Join(t.TempDir(), "backup.sqlite")
	if err := g.Backup(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	if err := g.Backup(context.Background(), snapshot); !errors.Is(err, os.ErrExist) {
		t.Fatalf("backup must not overwrite: %v", err)
	}
	cfg.DBPath = snapshot
	cfg.Mode = "live"
	if wrong, err := Open(context.Background(), cfg); err == nil {
		wrong.Close()
		t.Fatal("live config opened a mock database")
	}
	cfg.Mode = "mock"
	restored := openTestGateway(t, cfg)
	var integrity string
	if err := restored.db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatal(integrity, err)
	}
	restoredHandler := restored.Handler()
	if afterRestore := decodePayment(t, request(restoredHandler, "GET", createPath+"/"+created.ID, "", "", sampleAPIKey), 200); afterRestore != final {
		t.Fatal(afterRestore)
	}
	next := decodePayment(t, request(restoredHandler, "POST", createPath, "application/json", paymentJSON, cfg.Clients["mana"].APIKey), 201)
	if next.ID == created.ID {
		t.Fatal("two clients shared the same payment")
	}
	var orderID int64
	if err := restored.db.QueryRow("SELECT order_id FROM payments WHERE id=?", next.ID).Scan(&orderID); err != nil || orderID != 43 {
		t.Fatal(orderID, err)
	}
}

func assertSpinnerPage(t *testing.T, page *httptest.ResponseRecorder) string {
	t.Helper()
	body := page.Body.String()
	if page.Code != 200 || !strings.Contains(body, `id="loader" class="spinner"`) || strings.Contains(body, "<button") {
		t.Fatal("expected a spinner page without buttons")
	}
	_, after, found := strings.Cut(body, `<script nonce="`)
	nonce, _, closed := strings.Cut(after, `"`)
	if !found || !closed || len(nonce) != 32 || !strings.Contains(page.Header().Get("Content-Security-Policy"), "script-src 'nonce-"+nonce+"'") {
		t.Fatal("the automatic checkout script must be allowed by the page CSP")
	}
	return nonce
}

func TestLegacyPaymentReturnURL(t *testing.T) {
	cfg := testConfig(t, "mock", "")
	cfg.Clients["pilot"] = cfg.Clients["mushroom"]
	delete(cfg.Clients, "mushroom")
	ctx := context.Background()

	old := openTestGateway(t, cfg)
	handler := old.Handler()
	created := decodePayment(t, request(handler, "POST", createPath, "application/json", paymentJSON, sampleAPIKey), 201)
	checkoutURL, err := url.Parse(created.CheckoutURL)
	if err != nil {
		t.Fatal(err)
	}
	start := request(handler, "POST", created.CheckoutURL, "", "", "")
	settled := request(handler, "POST", start.Header().Get("Location"), "", "", "")
	if start.Code != 303 || settled.Code != 303 {
		t.Fatalf("could not complete payment before migration: %d / %d", start.Code, settled.Code)
	}
	// Match the table on installations that predate per-payment return URLs.
	if _, err := old.db.ExecContext(ctx, "ALTER TABLE payments DROP COLUMN return_url"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	g := openTestGateway(t, cfg)
	handler = g.Handler()
	resultPath := strings.Replace(checkoutURL.Path, "/checkout/", "/result/", 1)
	result := request(handler, "GET", resultPath, "", "", "")
	if result.Code != 200 || !strings.Contains(result.Body.String(), `id="return-url" href="`+cfg.Origin+`"`) {
		t.Fatal("a legacy result must return to the existing pilot's public origin")
	}

	destination := cfg.Origin + "/store/order-success?orderId=order-1"
	withReturn := func(target string) string {
		return strings.TrimSuffix(paymentJSON, "}") + `,"returnUrl":"` + target + `"}`
	}
	if response := request(handler, "POST", createPath, "application/json", withReturn("https://other.example/store/order-success"), sampleAPIKey); response.Code != 400 {
		t.Fatalf("legacy pilot accepted a different origin: HTTP %d", response.Code)
	}
	if response := request(handler, "POST", createPath, "application/json", withReturn(destination), cfg.Clients["mana"].APIKey); response.Code != 400 {
		t.Fatalf("unconfigured client inherited the pilot origin: HTTP %d", response.Code)
	}
	for _, body := range []string{withReturn(destination), withReturn(destination), paymentJSON} {
		got := decodePayment(t, request(handler, "POST", createPath, "application/json", body, sampleAPIKey), 200)
		if got.ID != created.ID || got.Status != paid || got.CheckoutURL != created.CheckoutURL {
			t.Fatalf("retry changed the original payment: %#v", got)
		}
	}
	result = request(handler, "GET", resultPath, "", "", "")
	if result.Code != 200 || !strings.Contains(result.Body.String(), `id="return-url" href="`+destination+`"`) {
		t.Fatal("the migrated payment did not retain the caller's validated destination")
	}
	conflict := request(handler, "POST", createPath, "application/json", withReturn(cfg.Origin+"/account/wallet"), sampleAPIKey)
	if conflict.Code != 409 {
		t.Fatalf("retry replaced a stored return destination: HTTP %d", conflict.Code)
	}
}

func TestAutomaticLiveOrderIDs(t *testing.T) {
	cfg := testConfig(t, "live", "")
	cfg.FirstOrderID = 0
	ctx := context.Background()
	start := time.Now().UnixMicro()
	g := openTestGateway(t, cfg)
	input := createPayment{Reference: "shared-reference", Amount: 10000, Description: "Test"}
	first, _, err := g.create(ctx, "mushroom", input)
	if err != nil || first.OrderID < start {
		t.Fatalf("first order ID = %d, error = %v", first.OrderID, err)
	}
	second, _, err := g.create(ctx, "mana", input)
	if err != nil || second.OrderID != first.OrderID+1 {
		t.Fatalf("second order ID = %d, error = %v", second.OrderID, err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestGateway(t, cfg)
	retry, created, err := reopened.create(ctx, "mushroom", input)
	if err != nil || created || retry.OrderID != first.OrderID {
		t.Fatalf("retry order ID = %d, created = %v, error = %v", retry.OrderID, created, err)
	}
	input.Reference = "next-reference"
	next, _, err := reopened.create(ctx, "mushroom", input)
	if err != nil || next.OrderID <= second.OrderID {
		t.Fatalf("order ID after restart = %d, error = %v", next.OrderID, err)
	}
}

func TestSadadCallbackReconciliationAndWebhook(t *testing.T) {
	var creates, verifies, deliveries atomic.Int32
	events := make(chan webhookEvent, 4)
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte(sampleWebhookKey))
		mac.Write([]byte(r.Header.Get("X-Payment-Timestamp") + "." + string(body)))
		if r.Header.Get("X-Payment-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Error("invalid webhook signature")
		}
		var event webhookEvent
		if err := json.Unmarshal(body, &event); err != nil {
			t.Error(err)
		}
		events <- event
		if deliveries.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer receiver.Close()

	bankServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/api/v0/Request/PaymentRequest":
			creates.Add(1)
			if body["SignData"] != "5lQ1MkpA7e/oPPHmaeRYbg==" || body["Amount"] != float64(1250000) ||
				body["MerchantId"] != "000123" || body["OrderId"] != float64(42) ||
				body["ReturnUrl"] != "https://merchant.example/pay/callback/sadad" {
				t.Error("unexpected Sadad PaymentRequest fields")
			}
			io.WriteString(w, `{"ResCode":0,"Token":"simulated-live-token"}`)
		case "/api/v0/Advice/Verify":
			if body["Token"] != "simulated-live-token" || body["SignData"] == nil {
				t.Error("unexpected Verify fields")
			}
			if verifies.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			io.WriteString(w, `{"ResCode":"100","OrderId":"42","Amount":1250000,"RetrivalRefNo":123456789}`)
		default:
			t.Error("unexpected bank path")
			w.WriteHeader(404)
		}
	}))
	defer bankServer.Close()

	cfg := testConfig(t, "live", receiver.URL)
	cfg.MerchantID = "000123"
	g := openTestGateway(t, cfg)
	provider := g.bank.(sadad)
	provider.baseURL, provider.client = bankServer.URL, bankServer.Client()
	g.bank, g.webhookHTTP = provider, receiver.Client()
	h := g.Handler()
	p := decodePayment(t, request(h, "POST", createPath, "application/json", paymentJSON, sampleAPIKey), 201)
	concurrentStarts := make(chan *httptest.ResponseRecorder, 8)
	for range 8 {
		go func() { concurrentStarts <- request(h, "POST", p.CheckoutURL, "", "", "") }()
	}
	for range 8 {
		response := <-concurrentStarts
		if response.Code != http.StatusSeeOther {
			t.Fatal(response.Code)
		}
	}
	for range 2 {
		started := request(h, "POST", p.CheckoutURL, "", "", "")
		if started.Code != 303 || started.Header().Get("Location") != sadadOrigin+"/VPG/Purchase?Token=simulated-live-token" {
			t.Fatal(started.Code, started.Header())
		}
	}
	if creates.Load() != 1 {
		t.Fatal("duplicate bank request")
	}
	const callback = "/pay/callback/sadad"
	const form = "application/x-www-form-urlencoded"
	if code := request(h, "POST", callback, form, "OrderId=42&token=wrong&ResCode=0", "").Code; code != 404 {
		t.Fatal(code)
	}
	if code := request(h, "POST", callback, form, "OrderId=42&Token=one&token=two&ResCode=0", "").Code; code != 400 {
		t.Fatal(code)
	}
	payload := url.Values{"OrderId": {"42"}, "token": {"simulated-live-token"}, "ResCode": {"0"}}.Encode()
	if code := request(h, "POST", callback, form, payload, "").Code; code != 303 {
		t.Fatal(code)
	}
	state := func() paymentView {
		return decodePayment(t, request(h, "GET", createPath+"/"+p.ID, "", "", sampleAPIKey), 200)
	}
	if got := state(); got.Status != reconciliation {
		t.Fatal(got.Status)
	}
	if _, err := g.db.Exec("UPDATE payments SET verify_after=1 WHERE order_id=42"); err != nil {
		t.Fatal(err)
	}
	if err := g.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := state(); got.Status != paid || got.BankReference != "123456789" {
		t.Fatal(got)
	}
	if code := request(h, "POST", callback, form, payload, "").Code; code != 303 || verifies.Load() != 2 {
		t.Fatal(code, verifies.Load())
	}

	if err := g.dispatchWebhooks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.Exec("UPDATE outbox SET next_at=1"); err != nil {
		t.Fatal(err)
	}
	if err := g.dispatchWebhooks(context.Background()); err != nil {
		t.Fatal(err)
	}
	var attempts, delivered int
	if err := g.db.QueryRow("SELECT attempts,delivered_at IS NOT NULL FROM outbox").Scan(&attempts, &delivered); err != nil || attempts != 2 || delivered != 1 {
		t.Fatal(attempts, delivered, err)
	}
	first, second := <-events, <-events
	if first != second || second.Type != "payment.paid" || second.Status != paid || second.Amount != 1250000 || second.Reference != "order-1" {
		t.Fatal(first, second)
	}
}

type failingBank struct {
	requests int
	mismatch bool
}

func (b *failingBank) request(_ context.Context, _ payment) (bankReply, error) {
	b.requests++
	if b.mismatch {
		return bankReply{Code: "0", Token: "fake-token"}, nil
	}
	return bankReply{}, errors.New("lost bank response")
}

func (*failingBank) verify(_ context.Context, _ string) (bankReply, error) {
	return bankReply{Code: "0", OrderID: 42, Amount: 1}, nil
}

func (*failingBank) purchaseURL(payment) string { return "https://bank.example/checkout" }

func TestAmbiguousBankRequestAndProofMismatch(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		mismatch bool
	}{
		{"request timeout", false}, {"verify amount mismatch", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			g := openTestGateway(t, testConfig(t, "live", ""))
			b := &failingBank{mismatch: scenario.mismatch}
			g.bank = b
			h := g.Handler()
			p := decodePayment(t, request(h, "POST", createPath, "application/json", paymentJSON, sampleAPIKey), 201)
			for range 2 {
				request(h, "POST", p.CheckoutURL, "", "", "")
			}
			if scenario.mismatch {
				request(h, "POST", "/pay/callback/sadad", "application/x-www-form-urlencoded", "OrderId=42&token=fake-token&ResCode=0", "")
			}
			updated := decodePayment(t, request(h, "GET", createPath+"/"+p.ID, "", "", sampleAPIKey), 200)
			if updated.Status != reconciliation || b.requests != 1 {
				t.Fatal(updated.Status, b.requests)
			}
			var count int
			if err := g.db.QueryRow("SELECT count(*) FROM outbox").Scan(&count); err != nil || count != 0 {
				t.Fatal(err, count)
			}
		})
	}
}

func TestStalePendingCheckoutExpiresWithoutContactingSadad(t *testing.T) {
	g := openTestGateway(t, testConfig(t, "live", ""))
	bank := &failingBank{}
	g.bank = bank
	p, _, err := g.create(context.Background(), "mushroom", createPayment{
		Reference: "stale-checkout", Amount: 1250000, Description: "Test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.Exec(`UPDATE payments SET created_at=? WHERE order_id=?`,
		time.Now().Add(-pendingCheckoutWindow-time.Second).Unix(), p.OrderID); err != nil {
		t.Fatal(err)
	}

	got, err := g.start(context.Background(), p.CheckoutToken)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != failed || got.BankCode != "PAYMENT_EXPIRED" || bank.requests != 0 {
		t.Fatalf("stale checkout started at Sadad: status=%s code=%s requests=%d", got.Status, got.BankCode, bank.requests)
	}
}

type lateSuccessBank struct{ verifies int }

func (*lateSuccessBank) request(context.Context, payment) (bankReply, error) {
	return bankReply{Code: "0", Token: "late-success-token"}, nil
}

func (b *lateSuccessBank) verify(context.Context, string) (bankReply, error) {
	b.verifies++
	if b.verifies == 1 {
		return bankReply{Code: "-1"}, nil
	}
	return bankReply{Code: "100", OrderID: 42, Amount: 1250000, Reference: "late-ref"}, nil
}

func (*lateSuccessBank) purchaseURL(payment) string { return "https://bank.example/checkout" }

func TestInconclusiveCancellationCanStillSettleLateSuccess(t *testing.T) {
	g := openTestGateway(t, testConfig(t, "live", ""))
	bank := &lateSuccessBank{}
	g.bank = bank
	h := g.Handler()
	p := decodePayment(t, request(h, "POST", createPath, "application/json", paymentJSON, sampleAPIKey), 201)
	request(h, "POST", p.CheckoutURL, "", "", "")

	callback := request(h, "POST", "/pay/callback/sadad", "application/x-www-form-urlencoded",
		"OrderId=42&Token=late-success-token&ResCode=17", "")
	if callback.Code != http.StatusSeeOther {
		t.Fatalf("callback status = %d", callback.Code)
	}
	first := decodePayment(t, request(h, "GET", createPath+"/"+p.ID, "", "", sampleAPIKey), 200)
	if first.Status != reconciliation || first.CancellationPending != true || !first.RetryRequiresConfirmation {
		t.Fatalf("inconclusive cancellation was finalized: %#v", first)
	}

	if _, err := g.db.Exec(`UPDATE payments SET callback_received_at=?,verify_after=? WHERE order_id=?`,
		time.Now().Add(-31*time.Second).Unix(), time.Now().Add(-time.Second).Unix(), 42); err != nil {
		t.Fatal(err)
	}
	if err := g.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	final := decodePayment(t, request(h, "GET", createPath+"/"+p.ID, "", "", sampleAPIKey), 200)
	if final.Status != paid || final.BankReference != "late-ref" || bank.verifies != 2 || final.RetryRequiresConfirmation {
		t.Fatalf("late successful verification was not retained: %#v (verify calls=%d)", final, bank.verifies)
	}
}

type deadlineBank struct {
	lateSuccessBank
	code string
}

func (b *deadlineBank) verify(context.Context, string) (bankReply, error) {
	b.verifies++
	if b.code == "" {
		return bankReply{}, context.DeadlineExceeded
	}
	return bankReply{Code: b.code, OrderID: 42, Amount: 1250000}, nil
}

func TestCheckoutDeadlineWithoutBrowserReturn(t *testing.T) {
	for _, tc := range []struct{ code, status, outcome string }{
		{"101", failed, "EXPIRED"}, {"100", paid, paid}, {"-1", reconciliation, ""}, {"", reconciliation, ""},
	} {
		t.Run("verify-"+tc.code, func(t *testing.T) {
			ctx := context.Background()
			g := openTestGateway(t, testConfig(t, "live", ""))
			b := &deadlineBank{code: "-1"}
			g.bank = b
			p, _, err := g.create(ctx, "mana", createPayment{Reference: "exit", Amount: 1250000})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = g.start(ctx, p.CheckoutToken); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Unix() + 45
			if _, err = g.db.Exec("UPDATE payments SET bank_started_at=?,verify_after=1", deadline-int64(sadadPaymentWindow.Seconds())); err != nil {
				t.Fatal(err)
			}
			if err = g.reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			var due int64
			if err = g.db.QueryRow("SELECT verify_after FROM payments").Scan(&due); err != nil || due != deadline {
				t.Fatalf("next verification %d, want deadline %d: %v", due, deadline, err)
			}
			before, err := g.byCheckout(ctx, p.CheckoutToken)
			if err != nil || !before.canResumeBank() {
				t.Fatal("cannot resume before expiry", err)
			}
			// Simulate a restart with an old next attempt scheduled after expiry.
			if _, err = g.db.Exec("UPDATE payments SET bank_started_at=bank_started_at-60"); err != nil {
				t.Fatal(err)
			}
			b.code = tc.code
			for range 2 {
				if err = g.reconcile(ctx); err != nil {
					t.Fatal(err)
				}
			}
			after, err := g.byCheckout(ctx, p.CheckoutToken)
			if err != nil {
				t.Fatal(err)
			}
			v := after.view("")
			if v.Status != tc.status || v.Outcome != tc.outcome || v.CheckoutReady || b.verifies != 2 {
				t.Fatalf("status=%s outcome=%s ready=%t attempts=%d", v.Status, v.Outcome, v.CheckoutReady, b.verifies)
			}
			if v.Status == reconciliation {
				b.code = "0"
				if _, err = g.db.Exec("UPDATE payments SET verify_after=1"); err != nil {
					t.Fatal(err)
				}
				if err = g.reconcile(ctx); err != nil {
					t.Fatal(err)
				}
				late, err := g.byCheckout(ctx, p.CheckoutToken)
				if err != nil || late.Status != paid {
					t.Fatal("lost late settlement", err)
				}
			}
		})
	}
}

func TestSadadCancellationAndExpiredPaymentRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name, callback, verifyCode, wantStatus, reason string
		wantCancellationPending                        bool
	}{
		{"negative return with zero switch code", "rescode=-1&SwitchResCode=0", "-1", reconciliation, "", false},
		{"late success after negative return", "rescode=-1", "100", paid, "", false},
		{"cancelled", "rescode=-1&SwitchResCode=17", "101", failed, "USER_CANCELLED", false},
		{"cancellation in primary code", "rescode=17", "101", failed, "USER_CANCELLED", false},
		{"cancel reported but verify is still inconclusive", "rescode=17", "-1", reconciliation, "", true},
		{"ordinary failure", "rescode=-1&SwitchResCode=51", "101", failed, "PAYMENT_EXPIRED", false},
		{"ordinary failure with inconclusive verify", "rescode=-1&SwitchResCode=51", "-1", reconciliation, "", false},
		{"paid despite browser cancellation", "rescode=-1&SwitchResCode=17", "100", paid, "", false},
		{"abandoned legacy order stays reconcilable", "", "-1", reconciliation, "", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var creates, verifies atomic.Int32
			bankServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/PaymentRequest") {
					creates.Add(1)
					io.WriteString(w, `{"ResCode":0,"Token":"test-token"}`)
					return
				}
				verifies.Add(1)
				io.WriteString(w, `{"ResCode":"`+scenario.verifyCode+`","OrderId":42,"Amount":1250000}`)
			}))
			defer bankServer.Close()
			cfg := testConfig(t, "live", "")
			client := cfg.Clients["mushroom"]
			client.ReturnURL = "https://mushroom.example/payment/result"
			cfg.Clients["mushroom"] = client
			g := openTestGateway(t, cfg)
			provider := g.bank.(sadad)
			provider.baseURL, provider.client = bankServer.URL, bankServer.Client()
			g.bank = provider
			h := g.Handler()
			p := decodePayment(t, request(h, "POST", createPath, "application/json", paymentJSON, sampleAPIKey), 201)
			start := func() *httptest.ResponseRecorder { return request(h, "POST", p.CheckoutURL, "", "", "") }
			if first, second := start(), start(); first.Code != 303 || first.Header().Get("Location") != second.Header().Get("Location") {
				t.Fatal("checkout did not resume the same bank token")
			}
			if scenario.callback != "" {
				body := "orderid=42&TOKEN=test-token&" + scenario.callback
				res := request(h, "POST", "/pay/callback/sadad", "application/x-www-form-urlencoded", body, "")
				if res.Code != 303 {
					t.Fatal(res.Code)
				}
				resultPath := res.Header().Get("Location")
				for range 4 {
					result := request(h, "GET", resultPath, "", "", "")
					if strings.Contains(result.Body.String(), "<script") || !strings.Contains(result.Body.String(), "id=\"return-url\"") {
						t.Fatal("result should provide a return link without polling")
					}
					if scenario.wantCancellationPending && !strings.Contains(result.Body.String(), "انصراف ثبت شد") {
						t.Fatal("pending cancellation is missing from the result")
					}
					request(h, "POST", "/pay/callback/sadad", "application/x-www-form-urlencoded", body, "")
				}
				if got := start(); got.Code != 303 || got.Header().Get("Location") != resultPath {
					t.Fatal("a returned bank token must not reopen Sadad")
				}
			} else {
				_, err := g.db.Exec(`UPDATE payments SET status='REQUIRES_RECONCILIATION', bank_code='-1',
					bank_started_at=?,updated_at=?,verify_after=NULL WHERE order_id=42`,
					time.Now().Add(-40*time.Minute).Unix(), time.Now().Add(-39*time.Minute).Unix())
				if err != nil {
					t.Fatal(err)
				}
			}
			for range 4 {
				got := decodePayment(t, request(h, "GET", createPath+"/"+p.ID, "", "", sampleAPIKey), 200)
				if got.Status != scenario.wantStatus || got.FailureReason != scenario.reason ||
					got.CheckoutReady || got.CancellationPending != scenario.wantCancellationPending {
					t.Fatal(got)
				}
			}
			if scenario.callback == "" {
				if verifies.Load() != 0 {
					t.Fatal("reading status contacted Sadad")
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				g = openTestGateway(t, cfg)
				g.bank = provider
				if err := g.reconcile(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if creates.Load() != 1 || verifies.Load() != 1 {
				t.Fatalf("bank received %d creates and %d verifies, expected one each", creates.Load(), verifies.Load())
			}
		})
	}
}

func TestRetryRequiresNegativeCallbackAndInconclusiveBankReply(t *testing.T) {
	for _, tc := range []struct {
		name, status, callback, code, token string
		want bool
	}{
		{"cancelled", reconciliation, "USER_CANCELLED", "-1", "token", true},
		{"unsuccessful", reconciliation, "BANK_UNSUCCESSFUL", "-1", "token", true},
		{"other negative return", reconciliation, "BANK_RETURNED", "-1", "token", true},
		{"no callback", reconciliation, "", "-1", "token", false},
		{"success hint", reconciliation, "BANK_SUCCESS", "-1", "token", false},
		{"verify not completed", reconciliation, "USER_CANCELLED", "", "token", false},
		{"proof mismatch", reconciliation, "USER_CANCELLED", "VERIFY_MISMATCH", "token", false},
		{"missing token", reconciliation, "USER_CANCELLED", "-1", "", false},
		{"confirmed paid", paid, "USER_CANCELLED", "100", "token", false},
		{"confirmed failed", failed, "USER_CANCELLED", "101", "token", false},
		{"checkout still resumable", redirectReady, "", "-1", "token", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := payment{Status: tc.status, CallbackReason: tc.callback, BankCode: tc.code, BankToken: tc.token}
			v := p.view("")
			if v.RetryRequiresConfirmation != tc.want {
				t.Fatalf("retry confirmation = %t, want %t", v.RetryRequiresConfirmation, tc.want)
			}
			if tc.want && (v.Status != reconciliation || v.Outcome != "" || v.CheckoutReady) {
				t.Fatalf("retry must not finalize or reopen old checkout: %#v", v)
			}
		})
	}
}
