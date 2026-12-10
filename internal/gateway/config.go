package gateway

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	APIKey        string `json:"apiKey"`
	ReturnURL     string `json:"returnUrl"`
	WebhookURL    string `json:"webhookUrl"`
	WebhookSecret string `json:"webhookSecret"`
}

type Config struct {
	Mode, Origin, DBPath                string
	FirstOrderID                        int64
	Clients                             map[string]Client
	MerchantID, TerminalID, TerminalKey string
}

type Gateway struct {
	db           *sql.DB
	bank         bank
	origin, mode string
	clients      map[string]Client
	webhookHTTP  *http.Client
}

func Open(ctx context.Context, cfg Config) (*Gateway, error) {
	if cfg.Mode != "live" && cfg.Mode != "mock" {
		return nil, errors.New("set GATEWAY_MODE to mock or live")
	}
	origin := strings.TrimSuffix(cfg.Origin, "/")
	public, err := url.Parse(origin)
	if err != nil || public.Hostname() == "" || public.User != nil || public.Path != "" || public.ForceQuery ||
		public.RawQuery != "" || public.Fragment != "" || strings.ContainsAny(origin, "?#") ||
		(public.Scheme != "https" && !(cfg.Mode == "mock" && public.Scheme == "http" && isLoopback(public.Hostname()))) {
		return nil, errors.New("set GATEWAY_PUBLIC_ORIGIN to an HTTPS origin or loopback HTTP in mock mode")
	}
	if cfg.DBPath == "" {
		return nil, errors.New("a SQLite path is required")
	}
	firstOrderID := cfg.FirstOrderID
	if firstOrderID == 0 {
		firstOrderID = 1
		if cfg.Mode == "live" {
			// Start outside the low sequential IDs used by the legacy service.
			// The SQLite counter remains authoritative if it is already higher.
			firstOrderID = time.Now().UnixMicro()
		}
	}
	if firstOrderID < 1 || firstOrderID == math.MaxInt64 {
		return nil, errors.New("initial order ID must be positive and leave room for the next order")
	}
	if len(cfg.Clients) == 0 {
		return nil, errors.New("at least one payment client is required")
	}

	keys := make(map[string]bool)
	for name, client := range cfg.Clients {
		if !validReference(name) || !validSecret(client.APIKey) || keys[client.APIKey] {
			return nil, errors.New("clients require valid names and distinct API keys of at least 32 characters")
		}
		keys[client.APIKey] = true
		if client.ReturnURL != "" && !httpsDestination(client.ReturnURL) {
			return nil, fmt.Errorf("client %s needs an absolute HTTPS return URL", name)
		}
		if client.WebhookURL != "" && (!httpsDestination(client.WebhookURL) || !validSecret(client.WebhookSecret) ||
			keys[client.WebhookSecret]) {
			return nil, fmt.Errorf("client %s needs an HTTPS webhook URL and a distinct signing secret", name)
		}
		if client.WebhookURL != "" {
			keys[client.WebhookSecret] = true
		}
	}
	var provider bank = mockBank{}
	if cfg.Mode == "live" {
		key, err := base64.StdEncoding.DecodeString(cfg.TerminalKey)
		if err != nil || len(key) != 24 || !positiveDigits(cfg.TerminalID) || !positiveDigits(cfg.MerchantID) {
			return nil, errors.New("live mode requires a merchant ID, terminal ID and 24-byte Base64 terminal key")
		}
		location, err := time.LoadLocation("Asia/Tehran")
		if err != nil {
			return nil, err
		}
		provider = sadad{client: outboundHTTP(), baseURL: sadadOrigin, merchantID: cfg.MerchantID, terminalID: cfg.TerminalID,
			returnURL: origin + "/pay/callback/sadad", key: key, location: location}
	}
	db, err := openStore(ctx, cfg.DBPath, cfg.Mode, firstOrderID)
	if err != nil {
		return nil, err
	}
	return &Gateway{db: db, bank: provider, origin: origin, mode: cfg.Mode, clients: cfg.Clients, webhookHTTP: outboundHTTP()}, nil
}

func (g *Gateway) Close() error { return g.db.Close() }

func outboundHTTP() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func httpsDestination(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func validSecret(s string) bool {
	return len(s) >= 32 && len(s) <= 256 && !strings.ContainsAny(s, " \r\n\t")
}

func positiveDigits(s string) bool {
	return s != "" && len(s) <= 32 && strings.TrimLeft(s, "0") != "" && strings.Trim(s, "0123456789") == ""
}
