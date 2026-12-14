package gateway

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed checkout.html
var checkoutHTML string
var pages = template.Must(template.New("payment").Parse(checkoutHTML))
var referencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
var returnParameterPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)

func validReference(s string) bool { return referencePattern.MatchString(s) }

func (g *Gateway) defaultReturnURL(client string) string {
	if configured := g.clients[client].ReturnURL; configured != "" {
		return configured
	}
	// The original live installer created a pilot client with no return URL.
	if client == "pilot" && strings.HasPrefix(g.origin, "https://") {
		return g.origin
	}
	return ""
}

func validPaymentReturnURL(raw, allowed string) bool {
	base, err := url.Parse(allowed)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil {
		return false
	}
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != base.Scheme || target.User != nil || strings.Contains(raw, "#") ||
		!strings.EqualFold(target.Host, base.Host) || target.Opaque != "" {
		return false
	}
	query, err := url.ParseQuery(target.RawQuery)
	if err != nil || len(query) > 8 {
		return false
	}
	for key, values := range query {
		if !returnParameterPattern.MatchString(key) || len(values) != 1 || len(values[0]) > 512 || strings.ContainsAny(values[0], "\r\n\x00") {
			return false
		}
	}
	return true
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", g.health)
	mux.HandleFunc("POST /pay/api/v1/payments", g.createPayment)
	mux.HandleFunc("GET /pay/api/v1/payments/{id}", g.getPayment)
	mux.HandleFunc("GET /pay/checkout/{token}", g.checkout)
	mux.HandleFunc("POST /pay/checkout/{token}", g.beginPayment)
	mux.HandleFunc("POST /pay/callback/sadad", g.callback)
	mux.HandleFunc("GET /pay/result/{token}", g.result)
	if g.mode == "mock" {
		mux.HandleFunc("GET /pay/mock/{token}", g.mockCheckout)
		mux.HandleFunc("POST /pay/mock/{token}", g.mockConfirm)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		mux.ServeHTTP(w, r)
	})
}

func (g *Gateway) health(w http.ResponseWriter, r *http.Request) {
	if err := g.db.PingContext(r.Context()); err != nil {
		unavailable(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (g *Gateway) authenticate(w http.ResponseWriter, r *http.Request) (string, bool) {
	scheme, key, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if found && strings.EqualFold(scheme, "Bearer") && validSecret(key) {
		provided := sha256.Sum256([]byte(key))
		for name, client := range g.clients {
			expected := sha256.Sum256([]byte(client.APIKey))
			if subtle.ConstantTimeCompare(provided[:], expected[:]) == 1 {
				return name, true
			}
		}
	}
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, "UNAUTHORIZED")
	return "", false
}

func (g *Gateway) createPayment(w http.ResponseWriter, r *http.Request) {
	client, ok := g.authenticate(w, r)
	if !ok {
		return
	}
	if !hasContentType(r, "application/json") {
		writeError(w, 415, "EXPECTED_JSON")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	var input createPayment
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, 400, "INVALID_PAYMENT")
		return
	}
	input.Description = strings.TrimSpace(input.Description)
	if !validReference(input.Reference) || input.Amount <= 0 || input.Amount > 1<<53-1 || input.Description == "" ||
		!utf8.ValidString(input.Description) || utf8.RuneCountInString(input.Description) > 160 {
		writeError(w, 400, "INVALID_PAYMENT")
		return
	}
	if input.ReturnURL != "" && !validPaymentReturnURL(input.ReturnURL, g.defaultReturnURL(client)) {
		writeError(w, 400, "INVALID_RETURN_URL")
		return
	}
	p, created, err := g.create(r.Context(), client, input)
	if errors.Is(err, errReferenceConflict) {
		writeError(w, 409, "REFERENCE_CONFLICT")
		return
	}
	if err != nil {
		unavailable(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, p.view(g.origin))
}

func (g *Gateway) getPayment(w http.ResponseWriter, r *http.Request) {
	client, ok := g.authenticate(w, r)
	if !ok {
		return
	}
	p, err := readPayment(g.db.QueryRowContext(r.Context(), "SELECT "+paymentColumns+" FROM payments WHERE id=? AND client=?", r.PathValue("id"), client))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, 404, "PAYMENT_NOT_FOUND")
		return
	}
	if err != nil {
		unavailable(w, err)
		return
	}
	// The worker handles active payments. This narrowly recovers older orders
	// after automatic reconciliation has ended.
	if g.mode == "live" && p.BankToken != "" && (p.Status == redirectReady || p.Status == reconciliation) &&
		p.BankStartedAt > 0 && time.Now().Unix()-p.BankStartedAt >= int64(sadadReconciliationWindow.Seconds()) {
		if err = g.verify(r.Context(), p.OrderID, false); err == nil {
			p, err = g.byCheckout(r.Context(), p.CheckoutToken)
		}
		if err != nil {
			unavailable(w, err)
			return
		}
	}
	writeJSON(w, 200, p.view(g.origin))
}

func (g *Gateway) checkout(w http.ResponseWriter, r *http.Request) {
	p, ok := g.checkoutPayment(w, r)
	if !ok {
		return
	}
	if p.Status != pending && !p.canResumeBank() {
		http.Redirect(w, r, "/pay/result/"+p.CheckoutToken, http.StatusSeeOther)
		return
	}
	g.render(w, p, "checkout", "پرداخت سفارش", "")
}

func (g *Gateway) beginPayment(w http.ResponseWriter, r *http.Request) {
	if !g.sameOrigin(r) {
		writeError(w, 403, "INVALID_ORIGIN")
		return
	}
	p, ok := g.checkoutPayment(w, r)
	if !ok {
		return
	}
	if p.Status == pending {
		updated, err := g.start(r.Context(), p.CheckoutToken)
		if err != nil {
			unavailable(w, err)
			return
		}
		p = updated
	}
	if p.canResumeBank() {
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		http.Redirect(w, r, g.bank.purchaseURL(p), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/pay/result/"+p.CheckoutToken, http.StatusSeeOther)
}

func (g *Gateway) callback(w http.ResponseWriter, r *http.Request) {
	if g.mode != "live" {
		http.NotFound(w, r)
		return
	}
	if !hasContentType(r, "application/x-www-form-urlencoded") {
		writeError(w, 415, "EXPECTED_FORM")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	if err := r.ParseForm(); err != nil {
		writeError(w, 400, "INVALID_CALLBACK")
		return
	}
	fields := make(map[string]string, 4)
	for key, values := range r.PostForm {
		field := strings.ToLower(key)
		switch field {
		case "orderid", "token", "rescode", "switchrescode":
			if _, duplicate := fields[field]; duplicate || len(values) != 1 {
				writeError(w, 400, "INVALID_CALLBACK")
				return
			}
			fields[field] = values[0]
		}
	}
	orderID, orderErr := strconv.ParseInt(fields["orderid"], 10, 64)
	code, codeErr := strconv.ParseInt(fields["rescode"], 10, 32)
	bankToken := fields["token"]
	if orderErr != nil || orderID <= 0 || codeErr != nil || bankToken == "" || len(bankToken) > 1024 {
		writeError(w, 400, "INVALID_CALLBACK")
		return
	}
	p, err := readPayment(g.db.QueryRowContext(r.Context(), "SELECT "+paymentColumns+" FROM payments WHERE order_id=?", orderID))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (p.BankToken == "" || subtle.ConstantTimeCompare([]byte(p.BankToken), []byte(bankToken)) != 1)) {
		writeError(w, 404, "PAYMENT_NOT_FOUND")
		return
	}
	if err != nil {
		unavailable(w, err)
		return
	}
	switchCode, _ := strconv.ParseInt(fields["switchrescode"], 10, 32)
	if code != 0 {
		slog.Info("Sadad returned a non-success result", "order", p.OrderID, "code", code, "switch_code", switchCode)
	}
	verifyNow := code == 0
	if code == 0 {
		if _, err := g.db.ExecContext(r.Context(), `UPDATE payments SET callback_reason=CASE WHEN callback_reason='' THEN 'BANK_SUCCESS' ELSE callback_reason END,
			callback_received_at=CASE WHEN callback_received_at=0 THEN ? ELSE callback_received_at END WHERE order_id=?`, time.Now().Unix(), p.OrderID); err != nil {
			unavailable(w, err)
			return
		}
	}
	if code != 0 {
		reason := "BANK_RETURNED"
		if code == 17 || switchCode == 17 {
			reason = "USER_CANCELLED"
		}
		// Keep the returned token out of checkout. Only Verify can settle the payment.
		result, err := g.db.ExecContext(r.Context(), `UPDATE payments SET callback_reason=?,callback_received_at=CASE WHEN callback_received_at=0 THEN ? ELSE callback_received_at END
			WHERE order_id=? AND status IN ('REDIRECT_READY','REQUIRES_RECONCILIATION')
			AND (callback_reason='' OR (callback_reason='BANK_RETURNED' AND ?='USER_CANCELLED'))`, reason, time.Now().Unix(), p.OrderID, reason)
		if err != nil {
			unavailable(w, err)
			return
		}
		changed, err := result.RowsAffected()
		if err != nil {
			unavailable(w, err)
			return
		}
		verifyNow = changed > 0
	}
	if verifyNow {
		if err := g.verify(r.Context(), p.OrderID, true); err != nil {
			unavailable(w, err)
			return
		}
	}
	http.Redirect(w, r, "/pay/result/"+p.CheckoutToken, http.StatusSeeOther)
}

func (g *Gateway) result(w http.ResponseWriter, r *http.Request) {
	p, ok := g.checkoutPayment(w, r)
	if !ok {
		return
	}
	title := "پرداخت در انتظار تأیید"
	message := "برای مشاهدهٔ وضعیت به برنامه برگردید."
	if p.cancellationPending() {
		title, message = "انصراف ثبت شد", "نتیجهٔ نهایی در حال بررسی است. وضعیت را در برنامه ببینید."
	} else if p.Status != paid && p.Status != failed && p.CallbackReason == "BANK_RETURNED" {
		message = "پرداخت در صفحهٔ سداد تکمیل نشد. وضعیت نهایی را در برنامه بررسی کنید."
	}
	if p.Status == paid {
		title, message = "پرداخت موفق", "پرداخت شما تأیید شد."
	}
	if p.Status == failed {
		title, message = "پرداخت ناموفق", "این تراکنش نهایی نشد."
		if p.CallbackReason == "USER_CANCELLED" {
			title, message = "پرداخت لغو شد", "برای تلاش دوباره به برنامه برگردید."
		}
	}
	g.render(w, p, "result", title, message)
}

func (g *Gateway) mockCheckout(w http.ResponseWriter, r *http.Request) {
	p, ok := g.checkoutPayment(w, r)
	if !ok {
		return
	}
	if p.Status != redirectReady {
		http.Redirect(w, r, "/pay/result/"+p.CheckoutToken, http.StatusSeeOther)
		return
	}
	g.render(w, p, "mock", "پرداخت آزمایشی", "")
}

func (g *Gateway) mockConfirm(w http.ResponseWriter, r *http.Request) {
	if !g.sameOrigin(r) {
		writeError(w, 403, "INVALID_ORIGIN")
		return
	}
	p, ok := g.checkoutPayment(w, r)
	if !ok {
		return
	}
	if err := g.verify(r.Context(), p.OrderID, true); err != nil {
		unavailable(w, err)
		return
	}
	http.Redirect(w, r, "/pay/result/"+p.CheckoutToken, http.StatusSeeOther)
}

func (g *Gateway) checkoutPayment(w http.ResponseWriter, r *http.Request) (payment, bool) {
	token := r.PathValue("token")
	if len(token) != 64 {
		http.NotFound(w, r)
		return payment{}, false
	}
	if _, err := hex.DecodeString(token); err != nil {
		http.NotFound(w, r)
		return payment{}, false
	}
	p, err := g.byCheckout(r.Context(), token)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return payment{}, false
	}
	if err != nil {
		unavailable(w, err)
		return payment{}, false
	}
	return p, true
}

func (g *Gateway) sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return r.Header.Get("Sec-Fetch-Site") != "cross-site" && (origin == "" || origin == g.origin)
}

func (g *Gateway) render(w http.ResponseWriter, p payment, page, title, message string) {
	amount, unit := p.Amount, "ریال"
	if amount%10 == 0 {
		amount, unit = amount/10, "تومان"
	}
	returnURL := p.ReturnURL
	if returnURL == "" {
		returnURL = g.defaultReturnURL(p.Client)
	}
	nonce := randomID(16)
	data := struct {
		Payment                                              payment
		Page, Title, Message, Amount, Unit, ReturnURL, Nonce string
	}{
		Payment: p, Page: page, Title: title, Message: message, Amount: formatAmount(amount),
		Unit: unit, ReturnURL: returnURL, Nonce: nonce,
	}
	var html bytes.Buffer
	if err := pages.Execute(&html, data); err != nil {
		unavailable(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self' https://sadad.shaparak.ir")
	_, _ = w.Write(html.Bytes())
}

func formatAmount(amount int64) string {
	digits := strconv.FormatInt(amount, 10)
	var output strings.Builder
	for i, digit := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			output.WriteRune('٬')
		}
		output.WriteRune('۰' + digit - '0')
	}
	return output.String()
}

func hasContentType(r *http.Request, want string) bool {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && contentType == want
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func unavailable(w http.ResponseWriter, err error) {
	slog.Error("gateway operation failed", "type", errorType(err))
	writeError(w, http.StatusServiceUnavailable, "TEMPORARILY_UNAVAILABLE")
}

func errorType(err error) string { return fmt.Sprintf("%T", err) }
