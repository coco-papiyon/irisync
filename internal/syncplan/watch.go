package syncplan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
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
	retries  map[string]time.Time
}

func (c changes) due(w window) time.Time {
	first := w.first.Add(c.settings.MinDelay)
	if quiet := w.last.Add(c.settings.IdleDelay); quiet.After(first) {
		first = quiet
	}
	if limit := w.first.Add(c.settings.MaxDelay); limit.Before(first) {
		return limit
	}
	return first
}

func (c changes) add(now time.Time, event scan.Change) error {
	w, ok := c.pending[event.Path]
	if !ok {
		if len(c.pending) >= maxPendingChanges {
			return errors.Join(scan.ErrWatchRescan, scan.ErrWatchOverflow)
		}
		w.first = now
	}
	w.last = now
	w.subtree = w.subtree || event.Subtree
	c.pending[event.Path] = w
	return nil
}

func (c changes) find(path string) (window, bool) {
	for candidate := path; ; candidate = parentPath(candidate) {
		if w, ok := c.pending[candidate]; ok && (candidate == path || w.subtree) {
			return w, true
		}
		if candidate == "" {
			return window{}, false
		}
	}
}

func (c changes) discover(now time.Time, paths []string, all bool) {
	for _, path := range paths {
		if _, known := c.find(path); known {
			continue
		}
		if _, retrying := c.retries[path]; retrying {
			continue
		}
		if err := c.add(now, scan.Change{Path: path}); err != nil {
			all = true
			break
		}
	}
	if all {
		// One synthetic root window covers unseen paths without erasing any
		// more specific settling deadlines, even after a very large scan.
		if _, ok := c.pending[""]; !ok {
			c.pending[""] = window{first: now, last: now, subtree: true}
		}
	}
}

func (c changes) retryDue(path string, at time.Time) time.Time {
	if w, ok := c.find(path); ok {
		if due := c.due(w); due.After(at) {
			return due
		}
	}
	return at
}

func (c changes) next() time.Time {
	var next time.Time
	add := func(due time.Time) {
		if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	for _, w := range c.pending {
		add(c.due(w))
	}
	for path, at := range c.retries {
		add(c.retryDue(path, at))
	}
	return next
}

func (c changes) take(now time.Time) func(string) bool {
	selected, _, _ := c.selectBatch(now)
	return selected
}

func (c changes) selectBatch(now time.Time) (func(string) bool, map[string]window, map[string]time.Time) {
	ready, waiting := make(map[string]window), make(map[string]window)
	retries := make(map[string]time.Time)
	for path, at := range c.retries {
		if !c.retryDue(path, at).After(now) {
			retries[path] = at
			delete(c.retries, path)
		}
	}
	for path, w := range c.pending {
		if c.due(w).After(now) {
			waiting[path] = w
			continue
		}
		ready[path] = w
		delete(c.pending, path)
	}
	selected := func(path string) bool {
		if _, ok := retries[path]; ok {
			return true
		}
		for candidate := path; ; candidate = parentPath(candidate) {
			if w, ok := waiting[candidate]; ok && (candidate == path || w.subtree) {
				return false
			}
			if w, ok := ready[candidate]; ok && (candidate == path || w.subtree) {
				return true
			}
			if candidate == "" {
				return false
			}
		}
	}
	return selected, ready, retries
}

func (c changes) restore(windows map[string]window, retries map[string]time.Time) {
	for path, old := range windows {
		if current, ok := c.pending[path]; ok {
			old.first = minTime(old.first, current.first)
			if current.last.After(old.last) {
				old.last = current.last
			}
			old.subtree = old.subtree || current.subtree
		}
		c.pending[path] = old
	}
	c.saveRetries(retries)
}

func (c changes) saveRetries(retries map[string]time.Time) {
	for path, at := range retries {
		if _, ok := c.retries[path]; !ok && len(c.retries) >= maxPendingChanges {
			c.discover(time.Now(), nil, true)
			continue
		}
		c.retries[path] = at
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// RunWatch preserves the single-pair API. The controller uses RunWatchPairs
// when several explicit pairs share a work limit.
func (e Executor) RunWatch(ctx context.Context, pair config.Pair, settings config.Sync, report func(RunResult)) error {
	settings = watchDefaults(settings)
	return e.runWatchPair(ctx, pair, settings, 1, make(chan struct{}, 1), report)
}

func watchDefaults(settings config.Sync) config.Sync {
	if settings.FullScanInterval == 0 {
		settings.FullScanInterval = 30 * time.Minute
	}
	if settings.RetryInterval == 0 {
		settings.RetryInterval = 5 * time.Second
	}
	return settings
}

func (e Executor) RunWatchPairs(ctx context.Context, pairs []config.Pair, settings config.Sync, performance config.Performance, report func(string, RunResult), stopped func(string, error)) error {
	if len(pairs) == 0 || performance.MaxConcurrentPairs < 1 || performance.MaxTransfersPerPair < 1 {
		return errors.New("invalid watch parallelism")
	}
	seen := make(map[string]bool, len(pairs))
	for _, pair := range pairs {
		if pair.ID == "" || seen[pair.ID] {
			return errors.New("watch pair IDs must be nonempty and unique")
		}
		seen[pair.ID] = true
	}
	slots := make(chan struct{}, min(performance.MaxConcurrentPairs, len(pairs)))
	settings = watchDefaults(settings)
	results := make(chan error, len(pairs))
	var callback sync.Mutex
	for _, pair := range pairs {
		go func(pair config.Pair) {
			err := e.runWatchPair(ctx, pair, settings, performance.MaxTransfersPerPair, slots, func(result RunResult) {
				if report != nil {
					callback.Lock()
					defer callback.Unlock()
					report(pair.ID, result)
				}
			})
			if err != nil && stopped != nil {
				callback.Lock()
				stopped(pair.ID, err)
				callback.Unlock()
			}
			if err != nil {
				err = fmt.Errorf("pair %q: %w", pair.ID, err)
			}
			results <- err
		}(pair)
	}
	var failures error
	for range pairs {
		failures = errors.Join(failures, <-results)
	}
	return failures
}

func (e Executor) runWatchPair(ctx context.Context, pair config.Pair, settings config.Sync, workers int, slots chan struct{}, report func(RunResult)) error {
	if settings.MinDelay <= 0 || settings.IdleDelay <= 0 || settings.MaxDelay < settings.MinDelay ||
		settings.FullScanInterval <= 0 || settings.RetryInterval <= 0 {
		return errors.New("invalid watch timing")
	}
	filter, err := scan.NewFilter(pair.Exclude)
	if err != nil {
		return err
	}
	pending := changes{settings: settings, pending: make(map[string]window), retries: make(map[string]time.Time)}
	return superviseWatch(ctx, pending, filter, report,
		func(ctx context.Context) (scan.Watch, scan.Watch, error) {
			local, err := scan.WatchRoot(ctx, pair.LocalPath, filter)
			if err != nil {
				return scan.Watch{}, scan.Watch{}, err
			}
			r, err := newObservationRequest(pair, "watch")
			if err != nil {
				return scan.Watch{}, scan.Watch{}, err
			}
			r.Exclude = pair.Exclude
			agent, err := remote.Watch(ctx, pair, r)
			return local, agent, err
		},
		func(ctx context.Context, local, agent string, job watchJob) watchResult {
			return withPairSlot(ctx, slots, func() watchResult {
				executor := e
				executor.localRootID, executor.agentRootID = local, agent
				if job.mode == watchRestore {
					if err := e.Store.ResetWatchClaims(ctx, pair.ID); err != nil {
						return watchResult{err: err}
					}
				}
				return executor.watchJob(ctx, pair, filter, job, settings, workers)
			})
		})
}

func withPairSlot(ctx context.Context, slots chan struct{}, job func() watchResult) watchResult {
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
		if err := ctx.Err(); err != nil {
			return watchResult{err: err}
		}
		return job()
	case <-ctx.Done():
		return watchResult{err: ctx.Err()}
	}
}

func superviseWatch(ctx context.Context, pending changes, filter scan.Filter, report func(RunResult),
	open func(context.Context) (scan.Watch, scan.Watch, error),
	run func(context.Context, string, string, watchJob) watchResult) error {
	var localID, agentID string
	initial := watchInitial
	for {
		watchCtx, stop := context.WithCancel(ctx)
		local, agent, err := open(watchCtx)
		if err == nil {
			if local.RootID == "" || agent.RootID == "" || localID != "" && (local.RootID != localID || agent.RootID != agentID) {
				err = errors.New("synchronization root changed after watch loss")
			} else {
				localID, agentID = local.RootID, agent.RootID
				err = runWatchLoop(watchCtx, local, agent, filter, pending, initial, report, func(ctx context.Context, job watchJob) watchResult {
					return run(ctx, localID, agentID, job)
				})
			}
		}
		stop()
		if ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, scan.ErrWatchOverflow) {
			return err
		}
		if localID == "" {
			return err
		}
		initial = watchRestore
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pending.settings.RetryInterval):
		}
	}
}

func watchFailure(w scan.Watch) error {
	select {
	case err := <-w.Errors:
		return errors.Join(scan.ErrWatchRescan, err)
	default:
		return nil
	}
}

func runWatchLoop(ctx context.Context, local, agent scan.Watch, filter scan.Filter, pending changes, initial watchJobMode,
	report func(RunResult), run func(context.Context, watchJob) watchResult) error {
	workCtx, stopWork := context.WithCancel(ctx)
	done := make(chan watchResult, 1)
	var active bool
	var running watchJobMode
	var flight map[string]window
	var flightRetries map[string]time.Time
	defer func() {
		stopWork()
		if active {
			result := <-done
			pending.restore(flight, flightRetries)
			pending.saveRetries(result.retries)
		}
	}()
	watchFault := func() error {
		if err := watchFailure(local); err != nil {
			return err
		}
		return watchFailure(agent)
	}
	start := func(job watchJob) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := watchFault(); err != nil {
			return err
		}
		running = job.mode
		active = true
		go func() { done <- run(workCtx, job) }()
		return nil
	}
	add := func(w scan.Watch, event scan.Change, ok bool) error {
		if !ok {
			return errors.Join(scan.ErrWatchRescan, watchFailure(w))
		}
		if strings.HasPrefix(event.Path, "/") || scan.ValidateRelativePath(event.Path) != nil {
			return scan.ErrWatchRescan
		}
		if filter.Excludes(event.Path) {
			return nil
		}
		return pending.add(time.Now(), event)
	}
	if err := start(watchJob{mode: initial}); err != nil {
		return err
	}
	nextFull := time.Now().Add(pending.settings.FullScanInterval)
	lastWasScan := true
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	if !timer.Stop() {
		<-timer.C
	}
	for {
		var tick <-chan time.Time
		if !active {
			next := nextFull
			if change := pending.next(); !change.IsZero() {
				next = minTime(next, change)
			}
			timer.Reset(time.Until(next))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-local.Errors:
			return errors.Join(scan.ErrWatchRescan, err)
		case err := <-agent.Errors:
			return errors.Join(scan.ErrWatchRescan, err)
		case event, ok := <-local.Events:
			if err := add(local, event, ok); err != nil {
				return err
			}
		case event, ok := <-agent.Events:
			if err := add(agent, event, ok); err != nil {
				return err
			}
		case result := <-done:
			active = false
			// A fault may already be buffered when the worker returns.
			if err := watchFault(); err != nil {
				pending.restore(flight, flightRetries)
				pending.saveRetries(result.retries)
				return err
			}
			if result.err != nil {
				pending.restore(flight, flightRetries)
				return result.err
			}
			flight, flightRetries = nil, nil
			if report != nil {
				report(result.report)
			}
			pending.saveRetries(result.retries)
			if running != watchApply {
				nextFull = time.Now().Add(pending.settings.FullScanInterval)
			}
			pending.discover(time.Now(), result.discovered, result.allDiscovered)
		case <-tick:
			tick = nil
			now := time.Now()
			ready := pending.next()
			canApply := !ready.IsZero() && !ready.After(now)
			job := watchJob{mode: watchDiscover}
			if canApply && (lastWasScan || nextFull.After(now)) {
				job.mode = watchApply
				job.selected, flight, flightRetries = pending.selectBatch(now)
			}
			lastWasScan = job.mode != watchApply
			if err := start(job); err != nil {
				pending.restore(flight, flightRetries)
				return err
			}
		}
		if tick != nil && !timer.Stop() {
			<-timer.C
		}
	}
}
