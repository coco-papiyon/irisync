package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/httpapi"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
	"github.com/coco-papiyon/irisync/internal/syncplan"
)

func runServe(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "pair configuration path")
	dbPath := flags.String("state-db", "", "override the SQLite state database path")
	ledger := flags.String("ledger", "", "trusted local transfer ledger directory")
	backup := flags.String("backup-token", "", "expected local backup identity marker")
	cooperative := flags.Bool("cooperative-writers", false, "require writer.lock coordination on Linux")
	cert := flags.String("tls-cert", "", "HTTP TLS certificate PEM file")
	key := flags.String("tls-key", "", "HTTP TLS private key PEM file")
	token := flags.String("http-token-file", "", "HTTP bearer token file")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *configPath == "" || *ledger == "" {
		fmt.Fprintln(stderr, "serve requires --config and --ledger")
		return 2
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(stderr, "could not load HTTP controller configuration")
		return 1
	}
	endpoint, err := httpapi.NewEndpoint(cfg.HTTPListen, *cert, *key, *token)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *dbPath == "" {
		*dbPath = *configPath + ".state.sqlite3"
	}
	database, err := databasePath(*dbPath, cfg.Pairs)
	if err != nil {
		fmt.Fprintln(stderr, "invalid HTTP controller state database placement")
		return 1
	}
	ledgerPath, err := databasePath(filepath.Join(*ledger, ".irisync-ledger-root"), cfg.Pairs)
	if err != nil {
		fmt.Fprintln(stderr, "invalid HTTP controller ledger placement")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	store, err := state.Open(ctx, database)
	if err != nil {
		fmt.Fprintln(stderr, "could not open HTTP controller state database")
		return 1
	}
	defer store.Close()
	engine := syncplan.Executor{Store: store, LocalLedger: filepath.Dir(ledgerPath),
		LocalBackup: scan.BackupPolicy{Token: *backup, Cooperative: *cooperative}}
	source := watchConfigSource{configPath: *configPath, database: database, ledger: engine.LocalLedger, startup: true}
	if err := serveHTTP(ctx, endpoint, cfg, source, engine, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func serveHTTP(ctx context.Context, endpoint httpapi.Endpoint, cfg *config.Config, source watchConfigSource,
	engine syncplan.Executor, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	listener, err := net.Listen("tcp", endpoint.Address)
	if err != nil {
		return errors.New("could not bind HTTP listener")
	}
	defer listener.Close()
	var diagnostics sync.Mutex
	diagnose := func(message string) {
		diagnostics.Lock()
		defer diagnostics.Unlock()
		fmt.Fprintln(stderr, message)
	}
	engine.TelemetryError = func() { diagnose("could not persist synchronization history") }
	updateHistory, stopHistory := maintainHistory(ctx, engine.Store, cfg.HistoryRetentionDays, engine.TelemetryError)
	defer stopHistory()
	effective, err := effectiveStartups(ctx, engine.Store, cfg.Pairs)
	if err != nil {
		return errors.New("could not load configured startup policies")
	}
	manager, err := syncplan.NewPairManager(ctx, engine, effective, cfg.Sync, cfg.Performance, nil,
		func(string, error) { diagnose("a synchronization pair stopped with an error") })
	if err != nil {
		return errors.New("could not initialize HTTP controller pairs")
	}
	defer manager.Close()
	if err := applyStartupRequests(manager, effective, true); err != nil {
		return errors.New("could not apply configured startup policies")
	}
	listen := listener.Addr().String()
	var configView atomic.Pointer[httpapi.Configuration]
	publish := func(active *config.Config, pairs []config.Pair) {
		view := &httpapi.Configuration{Listen: listen, MinDelay: active.Sync.MinDelay.String(),
			IdleDelay: active.Sync.IdleDelay.String(), MaxDelay: active.Sync.MaxDelay.String(),
			FullScanInterval: active.Sync.FullScanInterval.String(), RetryInterval: active.Sync.RetryInterval.String(),
			MaxFileSize: active.Sync.MaxFileSize, MaxConcurrentPairs: active.Performance.MaxConcurrentPairs,
			MaxTransfersPerPair: active.Performance.MaxTransfersPerPair, HistoryRetentionDays: active.HistoryRetentionDays,
			Pairs: make([]httpapi.StartupView, 0, len(pairs))}
		for _, pair := range pairs {
			view.Pairs = append(view.Pairs, httpapi.StartupView{ID: pair.ID, Mode: pair.Startup,
				MaxFileSize: pair.MaxFileSize, ExcludeCount: len(pair.Exclude)})
		}
		configView.Store(view)
	}
	active := cfg
	publish(active, effective)
	backend := httpapi.Backend{
		Manager: manager, Store: engine.Store, Config: func() httpapi.Configuration { return *configView.Load() },
		HistoryError: engine.TelemetryError,
		// The HTTP operation worker serializes configuration mutations.
		Reload: func() error {
			next, err := source.load()
			if err != nil || next.HTTPListen != cfg.HTTPListen {
				return httpapi.ErrInvalidConfig
			}
			pairs, err := effectiveStartups(ctx, engine.Store, next.Pairs)
			if err != nil {
				return err
			}
			if err := manager.Reload(pairs, next.Sync, next.Performance); err != nil {
				return httpapi.ErrInvalidConfig
			}
			active, effective = next, pairs
			publish(active, effective)
			updateHistory(active.HistoryRetentionDays)
			return nil
		},
		Startup: func(id string, override config.Startup) error {
			for i, pair := range active.Pairs {
				if pair.ID != id {
					continue
				}
				if err := manager.SetStartup(id, pair.Startup, override); err != nil {
					return err
				}
				effective[i].Startup = pair.Startup
				if override != "" {
					effective[i].Startup = override
				}
				publish(active, effective)
				return nil
			}
			return syncplan.ErrUnknownPair
		},
	}
	api, err := httpapi.New(ctx, endpoint, backend)
	if err != nil {
		return err
	}
	defer api.Close()
	server := &http.Server{
		Handler: api, TLSConfig: endpoint.TLS, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute,
		MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() {
		if endpoint.TLS != nil {
			done <- server.ServeTLS(listener, "", "")
		} else {
			done <- server.Serve(listener)
		}
	}()
	fmt.Fprintln(stdout, "HTTP listening on", listen)
	select {
	case err := <-done:
		cancel()
		_ = server.Close()
		if !errors.Is(err, http.ErrServerClosed) {
			return errors.New("HTTP server stopped unexpectedly")
		}
	case <-ctx.Done():
		cancel()
		stopCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if server.Shutdown(stopCtx) != nil {
			_ = server.Close()
		}
		<-done
	}
	return nil
}
