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
	var firstOrderID int64
	if first := os.Getenv("GATEWAY_FIRST_ORDER_ID"); first != "" {
		value, err := strconv.ParseInt(first, 10, 64)
		if err != nil || value < 1 {
			return errors.New("GATEWAY_FIRST_ORDER_ID must be a positive integer when set")
		}
		firstOrderID = value
	}

	clientConfig := os.Getenv("GATEWAY_CLIENTS_JSON")
	if clientConfig == "" {
		path := os.Getenv("GATEWAY_CLIENTS_FILE")
		if path == "" {
			return errors.New("set GATEWAY_CLIENTS_JSON or GATEWAY_CLIENTS_FILE")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read clients file: %w", err)
		}
		clientConfig = string(data)
	}
	var clients map[string]gateway.Client
	if err := json.Unmarshal([]byte(clientConfig), &clients); err != nil {
		return errors.New("invalid GATEWAY_CLIENTS_JSON")
	}

	config := gateway.Config{
		Mode: mode, Origin: os.Getenv("GATEWAY_PUBLIC_ORIGIN"), DBPath: os.Getenv("GATEWAY_DB_PATH"),
		FirstOrderID: firstOrderID, Clients: clients,
	}
	if mode == "live" {
		config.MerchantID = os.Getenv("GATEWAY_SADAD_MERCHANT_ID")
		config.TerminalID = os.Getenv("GATEWAY_SADAD_TERMINAL_ID")
		config.TerminalKey = os.Getenv("GATEWAY_SADAD_TERMINAL_KEY")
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
