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

func (s watchConfigSource) reload(manager *syncplan.PairManager) (int, error) {
	cfg, err := config.Load(s.configPath)
	if err != nil {
		return 0, err
	}
	if _, err := databasePath(s.database, cfg.Pairs); err != nil {
		return 0, err
	}
	if _, err := databasePath(filepath.Join(s.ledger, ".irisync-ledger-root"), cfg.Pairs); err != nil {
		return 0, err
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
				return 0, errors.New("reloaded configuration is missing an explicitly selected pair")
			}
			pairs = append(pairs, pair)
		}
	}
	return cfg.HistoryRetentionDays, manager.Reload(pairs, cfg.Sync, cfg.Performance)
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
	if startup {
		status, err := manager.Status("")
		if err != nil {
			return err
		}
		for i, pair := range pairs {
			request := startupRequest(pair.Startup, status[i].Desired)
			if request == state.Running {
				err = manager.Start(pair.ID)
			} else {
				err = manager.Stop(pair.ID, false)
			}
			if err != nil {
				return err
			}
		}
	} else {
		for _, pair := range pairs {
			if err := manager.Start(pair.ID); err != nil {
				return err
			}
		}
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
