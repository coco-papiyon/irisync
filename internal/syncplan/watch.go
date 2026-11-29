package syncplan

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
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

func newChanges(settings config.Sync) changes {
	return changes{settings: settings, pending: make(map[string]window), retries: make(map[string]time.Time)}
}

func sameWaitTiming(a, b config.Sync) bool {
	return a.MinDelay == b.MinDelay && a.IdleDelay == b.IdleDelay && a.MaxDelay == b.MaxDelay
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

func (e Executor) RunWatch(ctx context.Context, pair config.Pair, settings config.Sync, report func(RunResult)) error {
	return e.RunWatchPairs(ctx, []config.Pair{pair}, settings, config.Performance{MaxConcurrentPairs: 1, MaxTransfersPerPair: 1},
		func(_ string, result RunResult) {
			if report != nil {
				report(result)
			}
		}, nil)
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
	var callback sync.Mutex
	manager, err := NewPairManager(ctx, e, pairs, settings, performance, func(id string, result RunResult) {
		if report != nil {
			callback.Lock()
			defer callback.Unlock()
			report(id, result)
		}
	}, func(id string, err error) {
		if stopped != nil {
			callback.Lock()
			defer callback.Unlock()
			stopped(id, err)
		}
	})
	if err != nil {
		return err
	}
	defer manager.Close()
	for _, pair := range pairs {
		if ctx.Err() != nil {
			return nil
		}
		if err := manager.Start(pair.ID); err != nil {
			return err
		}
	}
	return manager.Wait()
}

func (e Executor) runPair(control *pairRun, pair config.Pair, pending changes, slots *workLimit, report func(RunResult)) error {
	ctx := control.ctx
	filter, err := scan.NewFilter(pair.Exclude)
	if err != nil {
		return err
	}
	initial := watchInitial
	saved, err := e.Store.Pair(ctx, pair.ID)
	if err != nil {
		return err
	}
	_, exists, err := e.Store.Progress(ctx, pair.ID)
	if err != nil {
		return err
	}
	initialComplete := saved.InitialSyncCompletedAt != nil
	if exists || initialComplete {
		initial = watchRestore
	} else {
		queue, err := e.Store.Queue(ctx, pair.ID)
		if err != nil {
			return err
		}
		transfers, err := e.Store.PendingTransfers(ctx, pair.ID)
		if err != nil {
			return err
		}
		if len(queue) != 0 || len(transfers) != 0 {
			initial = watchRestore
		}
	}
	return supervisePairWatch(ctx, control, initial, pending, filter, report,
		func(ctx context.Context) (scan.Watch, scan.Watch, error) {
			return openPairWatches(ctx, pair, filter)
		},
		func(ctx context.Context, local, agent string, job watchJob) watchResult {
			return withPairSlot(job.scanCtx, slots, func() watchResult {
				options := control.watchOptions()
				if job.mode == watchApply && !sameWaitTiming(job.timing, options.sync) {
					return watchResult{reschedule: true}
				}
				executor := e
				executor.localRootID, executor.agentRootID = local, agent
				phase := "scanning"
				if job.mode == watchApply {
					phase = "syncing"
				} else if !initialComplete {
					phase = "initial_scanning"
				}
				actual := "starting"
				if initialComplete || job.mode == watchApply {
					actual = "running"
				}
				control.update(actual, phase, "connected")
				kind := "sync_watch"
				if job.mode == watchDiscover || job.mode == watchRestore {
					kind = "scan_watch"
				}
				finish := executor.startJob(ctx, pair.ID, kind)
				result := executor.watchJob(ctx, options.pair, filter, job, options.sync, control.files)
				if result.err == nil && !initialComplete {
					saved, err := e.Store.Pair(job.scanCtx, pair.ID)
					if err != nil {
						result.err = err
					} else {
						initialComplete = saved.InitialSyncCompletedAt != nil
						result.recheck = result.recheck || (!initialComplete && job.mode == watchApply && result.report.Applied > 0 && result.report.Unresolved == 0)
					}
				}
				finish(result.report, result.err)
				return result
			})
		})
}

func openPairWatches(ctx context.Context, pair config.Pair, filter scan.Filter) (scan.Watch, scan.Watch, error) {
	local, err := scan.WatchRoot(ctx, pair.LocalPath, filter)
	if err != nil {
		return scan.Watch{}, scan.Watch{}, err
	}
	r, err := pairWatchRequest(pair)
	if err != nil {
		return scan.Watch{}, scan.Watch{}, err
	}
	local.Identity, err = scan.IdentifyRoot(pair.LocalPath, local.RootID)
	if err != nil {
		return scan.Watch{}, scan.Watch{}, err
	}
	agent, err := remote.WatchWithIdentity(ctx, pair, r)
	return local, agent, err
}

func pairWatchRequest(pair config.Pair) (remote.TransferRequest, error) {
	request, err := newObservationRequest(pair, "watch")
	request.Exclude = pair.Exclude
	return request, err
}

func withPairSlot(ctx context.Context, slots *workLimit, job func() watchResult) watchResult {
	release, err := slots.acquire(ctx)
	if err != nil {
		return watchResult{err: err}
	}
	defer release()
	return job()
}

func superviseWatch(ctx context.Context, pending changes, filter scan.Filter, report func(RunResult),
	open func(context.Context) (scan.Watch, scan.Watch, error),
	run func(context.Context, string, string, watchJob) watchResult) error {
	return supervisePairWatch(ctx, nil, watchInitial, pending, filter, report, open, run)
}

func supervisePairWatch(ctx context.Context, control *pairRun, initial watchJobMode, pending changes, filter scan.Filter, report func(RunResult),
	open func(context.Context) (scan.Watch, scan.Watch, error),
	run func(context.Context, string, string, watchJob) watchResult) error {
	var localID, agentID string
	var failed int
	var outage string
	waitCtx := ctx
	if control != nil {
		waitCtx = control.draining
	}
	for {
		watchCtx, stop := context.WithCancel(ctx)
		stopOpening := context.AfterFunc(waitCtx, stop)
		local, agent, err := open(watchCtx)
		stopOpening()
		if err == nil {
			if local.RootID == "" || agent.RootID == "" || localID != "" && (local.RootID != localID || agent.RootID != agentID) {
				err = errPairRootsChanged
			} else {
				localID, agentID = local.RootID, agent.RootID
				if control != nil {
					err = control.reserve(state.PairRoots{local.Identity, agent.Identity})
				}
				if err == nil {
					err = runPairWatchLoop(watchCtx, control, local, agent, filter, pending, initial, func(result RunResult) {
						failed = 0
						if outage != "" {
							if control.record != nil {
								outcome, counters := "connected", state.Counters{}
								if outage == "disconnected" {
									outcome, counters.Reconnects = "reconnected", 1
								}
								control.record(state.Event{Kind: "ssh", Outcome: outcome}, counters)
							}
							outage = ""
						}
						if control != nil {
							control.update("running", "watching", "connected")
						}
						if report != nil {
							report(result)
						}
					}, func(ctx context.Context, job watchJob) watchResult { return run(ctx, localID, agentID, job) })
				}
			}
		}
		stop()
		if waitCtx.Err() != nil {
			return nil
		}
		overflow := errors.Is(err, scan.ErrWatchOverflow) && localID != ""
		if !overflow && (control == nil || !sshInterrupted(err)) {
			return err
		}
		if localID != "" {
			initial = watchRestore
		}
		wait := pending.settings.RetryInterval
		if options := control.watchOptions(); options != nil {
			wait = options.sync.RetryInterval
		}
		if !overflow {
			control.update("starting", "none", "reconnecting")
			if outage == "" {
				outage = "connect_failed"
				if localID != "" {
					outage = "disconnected"
				}
				if control.record != nil {
					control.record(state.Event{Kind: "ssh", Outcome: outage, ErrorCode: errorCode(err)}, state.Counters{Errors: 1})
				}
			}
			limit := max(wait, time.Minute)
			for i := 0; i < failed && wait < limit; i++ {
				wait = nextReconnectDelay(wait, limit)
			}
			failed = min(failed+1, 63)
		}
		timer := time.NewTimer(wait)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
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
	return runPairWatchLoop(ctx, nil, local, agent, filter, pending, initial, report, run)
}

func runPairWatchLoop(ctx context.Context, control *pairRun, local, agent scan.Watch, filter scan.Filter, pending changes, initial watchJobMode,
	report func(RunResult), run func(context.Context, watchJob) watchResult) error {
	workCtx, stopWork := context.WithCancel(ctx)
	var drain <-chan struct{}
	var graceful bool
	if control != nil {
		drain = control.draining.Done()
	}
	var optionsChanged <-chan struct{}
	var priorOptions *watchOptions
	lastFull := time.Now()
	fullNow := false
	refreshOptions := func() {
		if options := control.watchOptions(); options != nil {
			if priorOptions != nil && !sameFilePolicy(priorOptions.pair, options.pair) {
				fullNow = true
			}
			priorOptions = options
			pending.settings = options.sync
			optionsChanged = options.changed
		}
	}
	refreshOptions()
	done := make(chan watchResult, 1)
	var active bool
	var running watchJobMode
	var flight map[string]window
	var flightRetries map[string]time.Time
	var manualNext, manualCurrent chan error
	if control != nil {
		control.gate.Lock()
		control.manualOpen = true
		control.gate.Unlock()
	}
	defer func() {
		if control != nil {
			control.closeManualScans()
		}
		if manualNext != nil {
			manualNext <- ErrPairNotReady
		}
		if manualCurrent != nil {
			manualCurrent <- ErrPairNotReady
		}
		if !graceful {
			stopWork()
		}
		if active {
			result := <-done
			pending.restore(flight, flightRetries)
			pending.saveRetries(result.retries)
		}
		stopWork()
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
		job.timing = pending.settings
		active = true
		go func() {
			if control != nil {
				job.control = control
				scanCtx, stopScan := context.WithCancel(workCtx)
				stopDraining := context.AfterFunc(control.draining, stopScan)
				defer stopDraining()
				defer stopScan()
				job.scanCtx = scanCtx
			}
			done <- run(workCtx, job)
		}()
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
	lastWasScan := true
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	if !timer.Stop() {
		<-timer.C
	}
	for {
		nextFull := lastFull.Add(pending.settings.FullScanInterval)
		if fullNow || manualNext != nil {
			nextFull = time.Now()
		}
		var manual <-chan chan error
		if control != nil && manualNext == nil {
			manual = control.manual
		}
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
		case <-drain:
			graceful = true
			return nil
		case <-optionsChanged:
			refreshOptions()
		case manualNext = <-manual:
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
			if manualCurrent != nil {
				manualCurrent <- result.err
				manualCurrent = nil
			}
			if result.err != nil {
				pending.restore(flight, flightRetries)
				return result.err
			}
			if result.reschedule {
				pending.restore(flight, flightRetries)
			}
			flight, flightRetries = nil, nil
			if report != nil {
				report(result.report)
			}
			pending.saveRetries(result.retries)
			if running != watchApply {
				lastFull = time.Now()
			}
			if result.recheck {
				fullNow = true
			}
			pending.discover(time.Now(), result.discovered, result.allDiscovered)
		case <-tick:
			tick = nil
			refreshOptions()
			now := time.Now()
			nextFull = lastFull.Add(pending.settings.FullScanInterval)
			if fullNow || manualNext != nil {
				nextFull = now
			}
			ready := pending.next()
			canApply := !ready.IsZero() && !ready.After(now)
			if !canApply && nextFull.After(now) {
				continue
			}
			job := watchJob{mode: watchDiscover}
			if manualNext != nil && (!canApply || !lastWasScan) {
				manualCurrent, manualNext = manualNext, nil
				fullNow = false
			} else if canApply && (lastWasScan || nextFull.After(now)) {
				job.mode = watchApply
				job.selected, flight, flightRetries = pending.selectBatch(now)
			} else {
				fullNow = false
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
