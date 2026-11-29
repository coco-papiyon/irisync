package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/coco-papiyon/irisync/internal/state"
)

func isHistoryCommand(action string) bool {
	return action == "history" || action == "metrics" || action == "conflicts"
}

func runHistoryCommand(action string, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("state-db", "", "existing controller state database")
	pair := flags.String("pair", "", "limit results to one pair")
	before := flags.Int64("before", 0, "return entries older than this ID")
	limit := flags.Int("limit", 100, "maximum number of history entries")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *path == "" || flags.NArg() != 0 {
		fmt.Fprintln(stderr, "history queries require --state-db")
		return 2
	}
	ctx := context.Background()
	store, err := state.OpenHistory(ctx, *path)
	if err != nil {
		fmt.Fprintln(stderr, withoutPath(err))
		return 1
	}
	defer store.Close()
	result, err := queryHistory(ctx, store, pairCommand{Action: action, Pair: *pair, Before: *before, Limit: *limit})
	if err == nil {
		err = json.NewEncoder(stdout).Encode(result)
	}
	if err != nil {
		fmt.Fprintln(stderr, withoutPath(err))
		return 1
	}
	return 0
}

func queryHistory(ctx context.Context, store *state.Store, command pairCommand) (any, error) {
	limit := command.Limit
	if limit == 0 {
		limit = 100
	}
	switch command.Action {
	case "history":
		return store.History(ctx, command.Pair, command.Before, limit)
	case "conflicts":
		return store.Conflicts(ctx, command.Pair, command.Before, limit)
	case "metrics":
		return store.Metrics(ctx, command.Pair)
	default:
		return nil, errors.New("unknown history operation")
	}
}

func pruneHistory(ctx context.Context, store *state.Store, now time.Time, days int, failed func()) {
	if days > 0 {
		if err := store.PruneEvents(ctx, now.UTC().AddDate(0, 0, -days)); err != nil && ctx.Err() == nil {
			failed()
		}
	}
}

func maintainHistory(ctx context.Context, store *state.Store, days int, failed func()) (func(int), func()) {
	ctx, cancel := context.WithCancel(ctx)
	type policyChange struct {
		days int
		done chan struct{}
	}
	updates := make(chan policyChange)
	done := make(chan struct{})
	pruneHistory(ctx, store, time.Now(), days, failed)
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case change := <-updates:
				days = change.days
				pruneHistory(ctx, store, time.Now(), days, failed)
				close(change.done)
			case now := <-ticker.C:
				pruneHistory(ctx, store, now, days, failed)
			}
		}
	}()
	return func(days int) {
			change := policyChange{days: days, done: make(chan struct{})}
			select {
			case updates <- change:
				<-change.done
			case <-ctx.Done():
			}
		}, func() {
			cancel()
			<-done
		}
}
