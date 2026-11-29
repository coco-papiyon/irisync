package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
	"github.com/coco-papiyon/irisync/internal/syncplan"
)

func runSyncOnce(args []string, stdout, stderr io.Writer) int {
	return runSync("sync-once", args, stdout, stderr)
}

func runSync(mode string, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(mode, flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "pair configuration path")
	var pairIDs []string
	flags.Func("pair", "pair ID (repeatable for sync-watch)", func(id string) error {
		pairIDs = append(pairIDs, id)
		return nil
	})
	dbPath := flags.String("state-db", "", "override the SQLite state database path")
	ledger := flags.String("ledger", "", "trusted local transfer ledger directory")
	backup := flags.String("backup-token", "", "expected local backup identity marker")
	cooperative := flags.Bool("cooperative-writers", false, "require writer.lock coordination on Linux")
	var recoverID string
	var startup, controlStdin bool
	if mode == "sync-once" {
		flags.StringVar(&recoverID, "recover", "", "reconcile a specific interrupted transfer")
	} else {
		flags.BoolVar(&startup, "startup", false, "apply startup policies to all configured pairs")
		flags.BoolVar(&controlStdin, "control-stdin", false, "read JSON pair commands from standard input")
	}
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *configPath == "" || *ledger == "" || (!startup && len(pairIDs) == 0) || (startup && len(pairIDs) != 0) {
		if mode == "sync-watch" {
			fmt.Fprintln(stderr, "sync-watch requires --config, --ledger and either --pair or --startup")
		} else {
			fmt.Fprintln(stderr, "sync-once requires --config, --pair and --ledger")
		}
		return 2
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(stderr, withoutPath(err))
		return 1
	}
	if mode == "sync-once" && len(pairIDs) != 1 {
		fmt.Fprintln(stderr, "sync-once accepts exactly one --pair")
		return 2
	}
	byID := make(map[string]config.Pair, len(cfg.Pairs))
	for _, p := range cfg.Pairs {
		byID[p.ID] = p
	}
	pairs := make([]config.Pair, 0, len(pairIDs))
	seen := make(map[string]bool)
	for _, id := range pairIDs {
		pair, ok := byID[id]
		if !ok || seen[id] {
			fmt.Fprintln(stderr, "unknown or repeated pair")
			return 2
		}
		seen[id] = true
		pairs = append(pairs, pair)
	}
	if startup {
		pairs = cfg.Pairs
	}
	if *dbPath == "" {
		*dbPath = *configPath + ".state.sqlite3"
	}
	path, err := databasePath(*dbPath, cfg.Pairs)
	if err != nil {
		fmt.Fprintln(stderr, withoutPath(err))
		return 1
	}
	ledgerRoot := *ledger
	checkLedger := ledgerRoot
	if mode == "sync-watch" {
		checkLedger = filepath.Join(ledgerRoot, ".irisync-ledger-root")
	}
	ledgerPath, err := databasePath(checkLedger, cfg.Pairs)
	if err != nil {
		fmt.Fprintln(stderr, withoutPath(err))
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	store, err := state.Open(ctx, path)
	if err != nil {
		fmt.Fprintln(stderr, withoutPath(err))
		return 1
	}
	defer store.Close()
	if mode == "sync-watch" {
		ledgerRoot = filepath.Dir(ledgerPath)
	}
	engine := syncplan.Executor{Store: store, LocalLedger: ledgerRoot,
		LocalBackup: scan.BackupPolicy{Token: *backup, Cooperative: *cooperative}}
	if mode == "sync-watch" {
		source := watchConfigSource{configPath: *configPath, database: path, ledger: ledgerRoot, pairIDs: pairIDs, startup: startup}
		effective, err := effectiveStartups(ctx, store, pairs)
		if err != nil {
			fmt.Fprintln(stderr, withoutPath(err))
			return 1
		}
		reload := func(manager *syncplan.PairManager) (int, error) {
			next, err := source.load()
			if err != nil {
				return 0, err
			}
			pairs, err := effectiveStartups(ctx, store, next.Pairs)
			if err != nil {
				return 0, err
			}
			return next.HistoryRetentionDays, manager.Reload(pairs, next.Sync, next.Performance)
		}
		err = runManagedWatch(ctx, engine, effective, cfg, startup, controlStdin, reload, os.Stdin, stdout, stderr)
		if err != nil {
			fmt.Fprintln(stderr, withoutPath(err))
			return 1
		}
		return 0
	}
	pair := pairs[0]
	engine.TelemetryError = func() { fmt.Fprintln(stderr, "could not persist synchronization history") }
	pruneHistory(ctx, store, time.Now(), cfg.HistoryRetentionDays, engine.TelemetryError)
	if recoverID != "" {
		outcome, err := engine.Recover(ctx, pair, recoverID)
		fmt.Fprintln(stdout, outcome)
		if err != nil {
			fmt.Fprintln(stderr, withoutPath(err))
			return 1
		}
		return 0
	}
	report, err := engine.RunOnce(ctx, pair)
	fmt.Fprintf(stdout, "applied=%d unresolved=%d\n", report.Applied, report.Unresolved)
	if report.Unresolved > 0 && ctx.Err() == nil {
		pending, pendingErr := store.PendingTransfers(ctx, pair.ID)
		if pendingErr != nil {
			fmt.Fprintln(stderr, withoutPath(pendingErr))
			return 1
		}
		for _, transfer := range pending {
			fmt.Fprintf(stdout, "recover=%s\n", transfer.ID)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, withoutPath(err))
		return 1
	}
	if report.Unresolved > 0 {
		return 1
	}
	return 0
}
