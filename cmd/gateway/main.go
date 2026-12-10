package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Drshirmradi/payment-gateway/internal/gateway"
)

func main() {
	if err := run(); err != nil {
		slog.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mode := os.Getenv("GATEWAY_MODE")
	first := os.Getenv("GATEWAY_FIRST_ORDER_ID")
	if mode == "mock" && first == "" {
		first = "1"
	}
	firstOrderID, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return errors.New("set GATEWAY_FIRST_ORDER_ID to a positive integer")
	}

	data, err := os.ReadFile(os.Getenv("GATEWAY_CLIENTS_FILE"))
	if err != nil {
		return fmt.Errorf("read clients file: %w", err)
	}
	var clients map[string]gateway.Client
	if err := json.Unmarshal(data, &clients); err != nil {
		return errors.New("invalid clients file JSON")
	}

	config := gateway.Config{
		Mode: mode, Origin: os.Getenv("GATEWAY_PUBLIC_ORIGIN"), DBPath: os.Getenv("GATEWAY_DB_PATH"),
		FirstOrderID: firstOrderID, Clients: clients,
	}
	if mode == "live" {
		path := os.Getenv("GATEWAY_SADAD_CREDENTIALS_FILE")
		if path == "" {
			return errors.New("set GATEWAY_SADAD_CREDENTIALS_FILE in live mode")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read Sadad credentials file: %w", err)
		}
		var credentials struct {
			MerchantID  string `json:"merchantId"`
			TerminalID  string `json:"terminalId"`
			TerminalKey string `json:"terminalKey"`
		}
		if err := json.Unmarshal(data, &credentials); err != nil {
			return errors.New("invalid Sadad credentials file JSON")
		}
		config.MerchantID = credentials.MerchantID
		config.TerminalID = credentials.TerminalID
		config.TerminalKey = credentials.TerminalKey
	}
	g, err := gateway.Open(ctx, config)
	if err != nil {
		return err
	}
	defer g.Close()

	if len(os.Args) > 1 {
		if len(os.Args) == 3 && os.Args[1] == "backup" {
			return g.Backup(ctx, os.Args[2])
		}
		return errors.New("usage: gateway [backup <new SQLite file>]")
	}

	addr := os.Getenv("GATEWAY_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	server := &http.Server{Addr: addr, Handler: g.Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	workersDone := make(chan struct{})
	go func() { g.RunWorkers(ctx); close(workersDone) }()
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.ListenAndServe() }()
	slog.Info("payment gateway listening", "addr", addr, "mode", mode)
	select {
	case err := <-serveErr:
		stop()
		<-workersDone
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err := server.Shutdown(shutdown)
		<-workersDone
		return err
	}
}
