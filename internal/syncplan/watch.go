package syncplan

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
)

const maxPendingChanges = 16384

type window struct {
	first, last time.Time
	subtree     bool
}

type changes struct {
	settings config.Sync
	pending  map[string]window
}

func (c changes) due(w window) time.Time {
	first := w.first.Add(c.settings.MinDelay)
	quiet := w.last.Add(c.settings.IdleDelay)
	if quiet.After(first) {
		first = quiet
	}
	limit := w.first.Add(c.settings.MaxDelay)
	if limit.Before(first) {
		return limit
	}
	return first
}
func (c changes) add(now time.Time, e scan.Change) error {
	w, ok := c.pending[e.Path]
	if !ok {
		if len(c.pending) >= maxPendingChanges {
			return scan.ErrWatchRescan
		}
		w.first = now
	}
	w.last = now
	w.subtree = w.subtree || e.Subtree
	c.pending[e.Path] = w
	return nil
}
func (c changes) next() time.Time {
	var next time.Time
	for _, w := range c.pending {
		due := c.due(w)
		if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	return next
}

func (c changes) take(now time.Time) func(string) bool {
	ready, waiting := make(map[string]bool), make(map[string]bool)
	for path, w := range c.pending {
		if c.due(w).After(now) {
			waiting[path] = w.subtree
			continue
		}
		ready[path] = w.subtree
		delete(c.pending, path)
	}
	return func(path string) bool {
		for candidate := path; candidate != ""; candidate = parentPath(candidate) {
			if subtree, ok := waiting[candidate]; ok && (candidate == path || subtree) {
				return false
			}
			if subtree, ok := ready[candidate]; ok && (candidate == path || subtree) {
				return true
			}
		}
		return false
	}
}

type watchResult struct {
	report RunResult
	err    error
}

// RunWatch monitors one pair and dispatches only settled changes after its
// startup inventory. Watch loss stops the pair and requires a separate rescan.
func (e Executor) RunWatch(ctx context.Context, pair config.Pair, settings config.Sync, report func(RunResult)) error {
	if settings.MinDelay <= 0 || settings.IdleDelay <= 0 || settings.MaxDelay < settings.MinDelay {
		return errors.New("invalid watch timing")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	filter, err := scan.NewFilter(pair.Exclude)
	if err != nil {
		return err
	}
	local, err := scan.WatchRoot(ctx, pair.LocalPath, filter)
	if err != nil {
		return err
	}
	r, err := newObservationRequest(pair, "watch")
	if err != nil {
		return err
	}
	r.Exclude = pair.Exclude
	agent, err := remote.Watch(ctx, pair, r)
	if err != nil {
		return err
	}
	e.localRootID, e.agentRootID = local.RootID, agent.RootID
	return runWatchLoop(ctx, local, agent, filter, settings, report, func(ctx context.Context, selected func(string) bool) (RunResult, error) {
		return e.runSelection(ctx, pair, selected)
	})
}

func runWatchLoop(ctx context.Context, local, agent scan.Watch, filter scan.Filter, settings config.Sync, report func(RunResult),
	run func(context.Context, func(string) bool) (RunResult, error)) error {
	workCtx, stopWork := context.WithCancel(ctx)
	done := make(chan watchResult, 1)
	active := false
	defer func() {
		stopWork()
		if active {
			<-done
		}
	}()
	start := func(selected func(string) bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Prefer a failure already reported by either watcher over starting
		// another write job, including the startup inventory's writes.
		select {
		case err := <-local.Errors:
			return errors.Join(scan.ErrWatchRescan, err)
		case err := <-agent.Errors:
			return errors.Join(scan.ErrWatchRescan, err)
		default:
		}
		active = true
		go func() { report, err := run(workCtx, selected); done <- watchResult{report, err} }()
		return nil
	}
	pending := changes{settings: settings, pending: make(map[string]window)}
	add := func(change scan.Change, ok bool) error {
		if !ok {
			return scan.ErrWatchRescan
		}
		if change.Path == "" || strings.HasPrefix(change.Path, "/") || scan.ValidateRelativePath(change.Path) != nil {
			return scan.ErrWatchRescan
		}
		if filter.Excludes(change.Path) {
			return nil
		}
		return pending.add(time.Now(), change)
	}
	if err := start(nil); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	if !timer.Stop() {
		<-timer.C
	}
	for {
		var tick <-chan time.Time
		if !active {
			if next := pending.next(); !next.IsZero() {
				timer.Reset(time.Until(next))
				tick = timer.C
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-local.Errors:
			if ctx.Err() != nil {
				return nil
			}
			return errors.Join(scan.ErrWatchRescan, err)
		case err := <-agent.Errors:
			if ctx.Err() != nil {
				return nil
			}
			return errors.Join(scan.ErrWatchRescan, err)
		case change, ok := <-local.Events:
			if err := add(change, ok); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		case change, ok := <-agent.Events:
			if err := add(change, ok); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		case result := <-done:
			active = false
			if report != nil {
				report(result.report)
			}
			if result.err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return result.err
			}
		case <-tick:
			tick = nil
			if err := start(pending.take(time.Now())); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
		if tick != nil && !timer.Stop() {
			<-timer.C
		}
	}
}
