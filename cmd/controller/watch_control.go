package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/state"
	"github.com/coco-papiyon/irisync/internal/syncplan"
)

type pairCommand struct {
	Action string `json:"action"`
	Pair   string `json:"pair"`
	Before int64  `json:"before"`
	Limit  int    `json:"limit"`
}

type pairReply struct {
	Accepted bool                  `json:"accepted"`
	Status   []syncplan.PairStatus `json:"status,omitempty"`
	Error    string                `json:"error,omitempty"`
	Data     any                   `json:"data,omitempty"`
}

type watchConfigSource struct {
	configPath string
	database   string
	ledger     string
	pairIDs    []string
	startup    bool
}

func (s watchConfigSource) load() (*config.Config, error) {
	cfg, err := config.Load(s.configPath)
	if err != nil {
		return nil, err
	}
	if _, err := databasePath(s.database, cfg.Pairs); err != nil {
		return nil, err
	}
	if _, err := databasePath(filepath.Join(s.ledger, ".irisync-ledger-root"), cfg.Pairs); err != nil {
		return nil, err
	}
	pairs := cfg.Pairs
	if !s.startup {
		byID := make(map[string]config.Pair, len(pairs))
		for _, pair := range pairs {
			byID[pair.ID] = pair
		}
		pairs = make([]config.Pair, 0, len(s.pairIDs))
		for _, id := range s.pairIDs {
			pair, exists := byID[id]
			if !exists {
				return nil, errors.New("reloaded configuration is missing an explicitly selected pair")
			}
			pairs = append(pairs, pair)
		}
	}
	cfg.Pairs = pairs
	return cfg, nil
}

func effectiveStartups(ctx context.Context, store *state.Store, pairs []config.Pair) ([]config.Pair, error) {
	policies, err := store.StartupPolicies(ctx)
	if err != nil {
		return nil, err
	}
	effective := append([]config.Pair(nil), pairs...)
	for i, pair := range effective {
		if mode := policies[pair.ID]; mode != "" {
			effective[i].Startup = config.Startup(mode)
		}
	}
	return effective, nil
}

func applyStartupRequests(manager *syncplan.PairManager, pairs []config.Pair, startup bool) error {
	status, err := manager.Status("")
	if err != nil {
		return err
	}
	for i, pair := range pairs {
		if !startup || startupRequest(pair.Startup, status[i].Desired) == state.Running {
			err = manager.Start(pair.ID)
		} else {
			err = manager.Stop(pair.ID, false)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func runManagedWatch(ctx context.Context, engine syncplan.Executor, pairs []config.Pair, cfg *config.Config,
	startup, interactive bool, reload func(*syncplan.PairManager) (int, error), input io.Reader, stdout, stderr io.Writer) error {
	var output sync.Mutex
	engine.TelemetryError = func() {
		output.Lock()
		defer output.Unlock()
		fmt.Fprintln(stderr, "could not persist synchronization history")
	}
	updateHistory, stopHistory := maintainHistory(ctx, engine.Store, cfg.HistoryRetentionDays, engine.TelemetryError)
	defer stopHistory()
	reportTo := stdout
	if interactive {
		reportTo = stderr
	}
	manager, err := syncplan.NewPairManager(ctx, engine, pairs, cfg.Sync, cfg.Performance, func(id string, result syncplan.RunResult) {
		output.Lock()
		defer output.Unlock()
		if len(pairs) == 1 && !interactive {
			fmt.Fprintf(reportTo, "applied=%d unresolved=%d\n", result.Applied, result.Unresolved)
		} else {
			fmt.Fprintf(reportTo, "pair=%q applied=%d unresolved=%d\n", id, result.Applied, result.Unresolved)
		}
	}, func(id string, err error) {
		output.Lock()
		defer output.Unlock()
		fmt.Fprintf(stderr, "pair %q stopped: %s\n", id, withoutPath(err))
	})
	if err != nil {
		return err
	}
	defer manager.Close()
	if err := applyStartupRequests(manager, pairs, startup); err != nil {
		return err
	}
	if interactive {
		return controlWatch(ctx, manager, engine.Store, func() error {
			days, err := reload(manager)
			if err != nil {
				output.Lock()
				fmt.Fprintln(stderr, "reload:", withoutPath(err))
				output.Unlock()
			} else {
				updateHistory(days)
			}
			return err
		}, input, stdout)
	}
	return manager.Wait()
}

func startupRequest(policy config.Startup, saved state.Desired) state.Desired {
	return syncplan.RequestedState(policy, saved)
}

func controlWatch(ctx context.Context, manager *syncplan.PairManager, store *state.Store, reload func() error, input io.Reader, output io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type lineResult struct {
		line string
		err  error
	}
	lines := make(chan lineResult)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(input)
		for scanner.Scan() {
			select {
			case lines <- lineResult{line: scanner.Text()}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case lines <- lineResult{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	encoder := json.NewEncoder(output)
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}
			if msg.err != nil {
				return msg.err
			}
			var command pairCommand
			var reply pairReply
			if err := json.Unmarshal([]byte(msg.line), &command); err != nil {
				reply.Error = "invalid JSON command"
			} else if isHistoryCommand(command.Action) {
				data, err := queryHistory(ctx, store, command)
				if err != nil {
					reply.Error = withoutPath(err).Error()
				} else {
					reply.Accepted, reply.Data = true, data
				}
			} else {
				status, err := handlePairCommand(manager, reload, command)
				if err != nil {
					reply.Error = withoutPath(err).Error()
				} else {
					reply.Accepted, reply.Status = true, status
				}
			}
			if err := encoder.Encode(reply); err != nil {
				return err
			}
		}
	}
}

func handlePairCommand(manager *syncplan.PairManager, reload func() error, command pairCommand) ([]syncplan.PairStatus, error) {
	var err error
	switch command.Action {
	case "start":
		err = manager.Start(command.Pair)
	case "stop", "stop-now":
		err = manager.Stop(command.Pair, command.Action == "stop-now")
	case "status":
	case "reload":
		if command.Pair != "" {
			return nil, errors.New("reload does not take a pair ID")
		}
		err = reload()
	default:
		err = errors.New("unknown pair operation")
	}
	if err != nil {
		return nil, err
	}
	return manager.Status(command.Pair)
}
