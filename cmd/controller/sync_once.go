package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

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
	if mode == "sync-once" {
		flags.StringVar(&recoverID, "recover", "", "reconcile a specific interrupted transfer")
	}
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *configPath == "" || len(pairIDs) == 0 || *ledger == "" {
		fmt.Fprintf(stderr, "%s requires --config, --pair and --ledger\n", mode)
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
	pair := pairs[0]
	if *dbPath == "" {
		*dbPath = *configPath + ".state.sqlite3"
	}
	path, err := databasePath(*dbPath, cfg.Pairs)
	if err != nil {
		fmt.Fprintln(stderr, withoutPath(err))
		return 1
	}
	if _, err := databasePath(*ledger, cfg.Pairs); err != nil {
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
	engine := syncplan.Executor{Store: store, LocalLedger: *ledger,
		LocalBackup: scan.BackupPolicy{Token: *backup, Cooperative: *cooperative}}
	if mode == "sync-watch" {
		err := engine.RunWatchPairs(ctx, pairs, cfg.Sync, cfg.Performance, func(id string, result syncplan.RunResult) {
			if len(pairs) == 1 {
				fmt.Fprintf(stdout, "applied=%d unresolved=%d\n", result.Applied, result.Unresolved)
			} else {
				fmt.Fprintf(stdout, "pair=%q applied=%d unresolved=%d\n", id, result.Applied, result.Unresolved)
			}
		}, func(id string, err error) {
			fmt.Fprintf(stderr, "pair %q stopped: %s\n", id, withoutPath(err))
		})
		if err != nil {
			fmt.Fprintln(stderr, withoutPath(err))
			return 1
		}
		return 0
	}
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
