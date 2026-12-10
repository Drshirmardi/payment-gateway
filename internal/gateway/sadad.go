package gateway

import (
	"bytes"
	"context"
	"crypto/des"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

const sadadOrigin = "https://sadad.shaparak.ir"

type bank interface {
	request(context.Context, payment) (bankReply, error)
	verify(context.Context, string) (bankReply, error)
	purchaseURL(payment) string
}

type bankReply struct {
	Code, Token, Reference string
	OrderID, Amount        int64
}

type sadad struct {
	client                            *http.Client
	baseURL                           string
	merchantID, terminalID, returnURL string
	key                               []byte
	location                          *time.Location
}

func (s sadad) request(ctx context.Context, p payment) (bankReply, error) {
	signature, err := sadadSign(s.key, fmt.Sprintf("%s;%d;%d", s.terminalID, p.OrderID, p.Amount))
	if err != nil {
		return bankReply{}, err
	}
	return s.post(ctx, "/api/v0/Request/PaymentRequest", map[string]any{
		"MerchantId": s.merchantID, "TerminalId": s.terminalID, "Amount": p.Amount, "OrderId": p.OrderID,
		"SignData": signature, "ReturnUrl": s.returnURL,
		"LocalDateTime": time.Now().In(s.location).Format("01/02/2006 3:04:05 PM"),
	})
}

func (s sadad) verify(ctx context.Context, token string) (bankReply, error) {
	signature, err := sadadSign(s.key, token)
	if err != nil {
		return bankReply{}, err
	}
	return s.post(ctx, "/api/v0/Advice/Verify", map[string]any{"Token": token, "SignData": signature})
}

func (s sadad) purchaseURL(p payment) string {
	return sadadOrigin + "/VPG/Purchase?" + url.Values{"Token": {p.BankToken}}.Encode()
}

func sadadSign(key []byte, message string) (string, error) {
	block, err := des.NewTripleDESCipher(key)
	if err != nil {
		return "", err
	}
	// Sadad's protocol requires Triple DES in ECB mode with PKCS#7 padding.
	padding := block.BlockSize() - len(message)%block.BlockSize()
	data := append([]byte(message), bytes.Repeat([]byte{byte(padding)}, padding)...)
	for offset := 0; offset < len(data); offset += block.BlockSize() {
		block.Encrypt(data[offset:], data[offset:])
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

type bankScalar string

func (s *bankScalar) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, (*string)(s))
	}
	var number json.Number
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	*s = bankScalar(number)
	return nil
}

func (s sadad) post(ctx context.Context, path string, fields map[string]any) (bankReply, error) {
	body, err := json.Marshal(fields)
	if err != nil {
		return bankReply{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return bankReply{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := s.client.Do(request)
	if err != nil {
		return bankReply{}, errors.New("Sadad transport failed")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return bankReply{}, fmt.Errorf("Sadad HTTP status %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	if err != nil || len(data) > 65536 {
		return bankReply{}, errors.New("invalid Sadad response size")
	}
	var output struct {
		Code      bankScalar `json:"ResCode"`
		Token     string     `json:"Token"`
		Reference bankScalar `json:"RetrivalRefNo"`
		OrderID   bankScalar `json:"OrderId"`
		Amount    bankScalar `json:"Amount"`
	}
	if err := json.Unmarshal(data, &output); err != nil {
		return bankReply{}, errors.New("malformed Sadad response")
	}
	code, err := strconv.ParseInt(string(output.Code), 10, 32)
	if err != nil {
		return bankReply{}, errors.New("invalid Sadad result code")
	}
	orderID, _ := strconv.ParseInt(string(output.OrderID), 10, 64)
	amount, _ := strconv.ParseInt(string(output.Amount), 10, 64)
	if len(output.Token) > 1024 || len(output.Reference) > 256 {
		return bankReply{}, errors.New("invalid Sadad response field length")
	}
	return bankReply{Code: strconv.FormatInt(code, 10), Token: output.Token, Reference: string(output.Reference), OrderID: orderID, Amount: amount}, nil
}

type mockBank struct{}

func (mockBank) request(_ context.Context, p payment) (bankReply, error) {
	return bankReply{Code: "0", Token: fmt.Sprintf("%d:%d", p.OrderID, p.Amount)}, nil
}

func (mockBank) verify(_ context.Context, token string) (bankReply, error) {
	order, amount, ok := strings.Cut(token, ":")
	if !ok {
		return bankReply{}, errors.New("invalid simulated bank token")
	}
	orderID, err := strconv.ParseInt(order, 10, 64)
	if err != nil {
		return bankReply{}, err
	}
	value, err := strconv.ParseInt(amount, 10, 64)
	return bankReply{Code: "0", OrderID: orderID, Amount: value, Reference: "mock-" + order}, err
}

func (mockBank) purchaseURL(p payment) string {
	return "/pay/mock/" + p.CheckoutToken
}
