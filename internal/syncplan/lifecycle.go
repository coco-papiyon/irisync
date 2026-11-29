package syncplan

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

type PairStatus struct {
	ID         string         `json:"id"`
	Desired    state.Desired  `json:"desired_state"`
	Actual     string         `json:"actual_state"`
	Phase      string         `json:"phase"`
	Connection string         `json:"connection_state"`
	Startup    config.Startup `json:"startup_mode"`
}

type PairManager struct {
	ctx      context.Context
	cancel   context.CancelFunc
	executor Executor
	slots    *workLimit
	report   func(string, RunResult)
	failure  func(string, error)

	operations sync.Mutex
	runtimeMu  sync.RWMutex
	mu         sync.Mutex
	pairs      map[string]*managedPair
	order      []string
	changed    chan struct{}
	callbacks  int
	reloading  bool
}

type managedPair struct {
	config    config.Pair
	status    PairStatus
	run       *pairRun
	roots     state.PairRoots
	known     state.PairRoots
	expected  state.PairRoots
	reloading bool
	options   *watchOptions
	files     *workLimit
	pending   changes
	err       error
}

type watchOptions struct {
	pair    config.Pair
	sync    config.Sync
	changed chan struct{}
}

type pairRun struct {
	ctx         context.Context
	cancel      context.CancelFunc
	draining    context.Context
	drain       context.CancelFunc
	gate        sync.Mutex
	update      func(actual, phase, connection string)
	reserve     func(state.PairRoots) error
	loadOptions func() *watchOptions
	files       *workLimit
	record      func(state.Event, state.Counters)
	manual      chan chan error
	manualOpen  bool // Protected by gate.
}

// admit serializes the start of a job with the accepted stop request.
func (r *pairRun) admit() bool {
	if r == nil {
		return true
	}
	r.gate.Lock()
	defer r.gate.Unlock()
	return r.draining.Err() == nil && r.ctx.Err() == nil
}

func (r *pairRun) watchOptions() *watchOptions {
	if r == nil || r.loadOptions == nil {
		return nil
	}
	return r.loadOptions()
}

func NewPairManager(ctx context.Context, executor Executor, pairs []config.Pair, settings config.Sync, performance config.Performance,
	report func(string, RunResult), failure func(string, error)) (*PairManager, error) {
	settings = watchDefaults(settings)
	if err := validateWatchSettings(settings, performance); err != nil {
		return nil, err
	}
	m := &PairManager{executor: executor,
		slots: newWorkLimit(performance.MaxConcurrentPairs), report: report, failure: failure,
		pairs: make(map[string]*managedPair, len(pairs)), changed: make(chan struct{})}
	for _, pair := range pairs {
		if pair.ID == "" || m.pairs[pair.ID] != nil {
			return nil, errors.New("watch pair IDs must be nonempty and unique")
		}
		saved, err := executor.Store.Pair(ctx, pair.ID)
		if err != nil {
			return nil, err
		}
		desired := saved.Desired
		if desired == "" {
			desired = state.Stopped
		}
		roots, err := executor.Store.PairRoots(ctx, pair.ID)
		if err != nil {
			return nil, err
		}
		m.pairs[pair.ID] = newManagedPair(pair, desired, roots, settings, performance.MaxTransfersPerPair)
		m.order = append(m.order, pair.ID)
	}
	m.ctx, m.cancel = context.WithCancel(ctx)
	return m, nil
}

func validateWatchSettings(settings config.Sync, performance config.Performance) error {
	if performance.MaxConcurrentPairs < 1 || performance.MaxTransfersPerPair < 1 || settings.MinDelay <= 0 ||
		settings.IdleDelay <= 0 || settings.MaxDelay < settings.MinDelay || settings.FullScanInterval <= 0 || settings.RetryInterval <= 0 {
		return errors.New("invalid watch configuration")
	}
	return nil
}

func newManagedPair(pair config.Pair, desired state.Desired, roots state.PairRoots, settings config.Sync, workers int) *managedPair {
	p := &managedPair{config: pair, known: roots, status: PairStatus{pair.ID, desired, "stopped", "none", "disconnected", pair.Startup},
		files: newWorkLimit(workers), pending: newChanges(settings)}
	p.setWatchOptions(pair, settings)
	return p
}

func (p *managedPair) setWatchOptions(pair config.Pair, settings config.Sync) {
	old := p.options
	p.options = &watchOptions{pair: pair, sync: settings, changed: make(chan struct{})}
	if old != nil {
		close(old.changed)
	}
}

func (m *PairManager) Start(id string) error { return m.request(id, state.Running, false) }

func (m *PairManager) Stop(id string, immediate bool) error {
	return m.request(id, state.Stopped, immediate)
}

var ErrUnknownPair = errors.New("unknown pair")
var ErrPairNotReady = errors.New("pair is not ready for a manual scan")

func (m *PairManager) CheckManualScan(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	run, err := m.manualPair(id)
	if err != nil {
		return err
	}
	run.gate.Lock()
	defer run.gate.Unlock()
	if !run.manualOpen {
		return ErrPairNotReady
	}
	return nil
}

func (m *PairManager) manualPair(id string) (*pairRun, error) {
	pair := m.pairs[id]
	if pair == nil {
		return nil, ErrUnknownPair
	}
	if pair.run == nil || pair.status.Actual != "running" || pair.status.Desired != state.Running ||
		pair.status.Connection != "connected" || pair.run.draining.Err() != nil {
		return nil, ErrPairNotReady
	}
	return pair.run, nil
}

// RequestScan queues a full discovery scan in the same scheduler as periodic work.
func (m *PairManager) RequestScan(id string) (func(context.Context) error, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run, err := m.manualPair(id)
	if err != nil {
		return nil, err
	}
	run.gate.Lock()
	defer run.gate.Unlock()
	if !run.manualOpen || run.draining.Err() != nil {
		return nil, ErrPairNotReady
	}
	result := make(chan error, 1)
	select {
	case run.manual <- result:
	default:
		return nil, ErrPairNotReady
	}
	return func(ctx context.Context) error {
		select {
		case err := <-result:
			return err
		case <-run.draining.Done():
			select {
			case err := <-result:
				return err
			default:
				return ErrPairNotReady
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}, nil
}

func (r *pairRun) closeManualScans() {
	r.gate.Lock()
	defer r.gate.Unlock()
	r.manualOpen = false
	for {
		select {
		case result := <-r.manual:
			result <- ErrPairNotReady
		default:
			return
		}
	}
}

// SetStartup changes policy for a future startup without requesting a start or stop.
func (m *PairManager) SetStartup(id string, base, override config.Startup) error {
	m.operations.Lock()
	defer m.operations.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	pair := m.pairs[id]
	if pair == nil {
		return ErrUnknownPair
	}
	if err := m.executor.Store.SetStartupPolicy(m.ctx, id, string(override)); err != nil {
		return err
	}
	if override != "" {
		base = override
	}
	pair.config.Startup, pair.status.Startup = base, base
	return nil
}

func (m *PairManager) request(id string, desired state.Desired, immediate bool) error {
	m.operations.Lock()
	defer m.operations.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	pair := m.pairs[id]
	if pair == nil {
		return ErrUnknownPair
	}
	if pair.run != nil {
		pair.run.gate.Lock()
		defer pair.run.gate.Unlock()
	}
	if err := m.executor.Store.SetDesired(m.ctx, id, desired); err != nil {
		return err
	}
	pair.status.Desired, pair.err = desired, nil
	if desired == state.Running && pair.run == nil {
		m.launch(pair)
	}
	if desired == state.Stopped {
		if run := pair.run; run != nil {
			pair.status.Actual = "stopping"
			run.drain()
			if immediate {
				run.cancel()
			}
		} else {
			pair.status.Actual = "stopped"
		}
	}
	m.notify()
	return nil
}

func (m *PairManager) launch(pair *managedPair) {
	ctx, cancel := context.WithCancel(m.ctx)
	draining, drain := context.WithCancel(ctx)
	r := &pairRun{ctx: ctx, cancel: cancel, draining: draining, drain: drain, files: pair.files, manual: make(chan chan error, 1)}
	r.loadOptions = func() *watchOptions {
		m.runtimeMu.RLock()
		defer m.runtimeMu.RUnlock()
		return pair.options
	}
	pair.run = r
	pair.status.Actual, pair.status.Phase, pair.status.Connection = "starting", "none", "connecting"
	r.update = func(actual, phase, connection string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if pair.status.Actual != "stopping" {
			pair.status.Actual, pair.status.Phase, pair.status.Connection = actual, phase, connection
		}
	}
	r.reserve = func(roots state.PairRoots) error { return m.reserve(pair, roots) }
	configuration, pending := pair.config, pair.pending
	r.record = func(event state.Event, delta state.Counters) {
		event.Pair = configuration.ID
		m.executor.record(ctx, event, delta)
	}
	go func() {
		defer cancel()
		id := configuration.ID
		r.record(state.Event{Kind: "pair", Outcome: "started"}, state.Counters{})
		err := m.executor.runPair(r, configuration, pending, m.slots, func(result RunResult) {
			if m.report != nil {
				m.report(id, result)
			}
		})
		event, delta := state.Event{Kind: "pair", Outcome: "stopped", ErrorCode: errorCode(err)}, state.Counters{}
		if err != nil && !errors.Is(err, context.Canceled) {
			event.Outcome, delta.Errors = "failed", 1
		}
		r.record(event, delta)
		m.mu.Lock()
		stopped := pair.status.Actual == "stopping"
		pair.status.Actual, pair.status.Phase, pair.status.Connection = "stopped", "none", "disconnected"
		if err != nil && !stopped && m.ctx.Err() == nil {
			pair.status.Actual = "error"
			pair.err = err
		}
		pair.run, pair.roots = nil, state.PairRoots{}
		if stopped && !pair.reloading && pair.status.Desired == state.Running && m.ctx.Err() == nil {
			m.launch(pair)
		}
		notifyFailure := err != nil && !stopped && m.ctx.Err() == nil && m.failure != nil
		if notifyFailure {
			m.callbacks++
		}
		m.notify()
		m.mu.Unlock()
		if notifyFailure {
			m.failure(id, err)
			m.mu.Lock()
			m.callbacks--
			m.notify()
			m.mu.Unlock()
		}
	}()
}

func (m *PairManager) notify() {
	close(m.changed)
	m.changed = make(chan struct{})
}

func (m *PairManager) Status(id string) ([]PairStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id != "" {
		if p := m.pairs[id]; p != nil {
			return []PairStatus{p.status}, nil
		}
		return nil, ErrUnknownPair
	}
	all := make([]PairStatus, 0, len(m.order))
	for _, id := range m.order {
		all = append(all, m.pairs[id].status)
	}
	return all, nil
}

func (m *PairManager) Wait() error {
	for {
		m.mu.Lock()
		active := m.callbacks != 0 || m.reloading
		var result error
		for _, id := range m.order {
			p := m.pairs[id]
			active = active || p.run != nil
			if p.err != nil {
				result = errors.Join(result, fmt.Errorf("pair %q: %w", id, p.err))
			}
		}
		changed := m.changed
		m.mu.Unlock()
		if !active {
			return result
		}
		<-changed
	}
}

func (m *PairManager) Close() {
	m.cancel()
	_ = m.Wait()
}

func (m *PairManager) reserve(pair *managedPair, roots state.PairRoots) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pair.status.Actual == "stopping" || m.ctx.Err() != nil {
		return context.Canceled
	}
	if !roots.Valid() {
		return errors.New("missing synchronization root identity")
	}
	if pair.roots[0].Host != "" {
		if !sameRootLocations(pair.roots, roots) {
			return errPairRootsChanged
		}
		return nil
	}
	if pair.expected.Valid() && !sameRootLocations(pair.expected, roots) {
		return errPairRootsChanged
	}
	if pair.known.Valid() && !pair.known.SameDirectories(roots) {
		return errPairRootsChanged
	}
	if rootsOverlap(roots[0], roots[1]) {
		return errors.New("the pair's synchronization roots overlap")
	}
	for _, id := range m.order {
		other := m.pairs[id]
		if other == pair || other.roots[0].Host == "" {
			continue
		}
		for _, a := range roots {
			for _, b := range other.roots {
				if rootsOverlap(a, b) {
					return fmt.Errorf("synchronization root overlaps pair %q", id)
				}
			}
		}
	}
	if !sameRootLocations(pair.known, roots) && m.executor.Store != nil {
		if err := m.executor.Store.ApplyPairConfig(m.ctx, []state.PairConfigChange{{ID: pair.config.ID, Roots: roots}}); err != nil {
			return err
		}
	}
	pair.roots, pair.known, pair.expected = roots, roots, state.PairRoots{}
	return nil
}

func sameRootLocations(a, b state.PairRoots) bool {
	for i, root := range a {
		if root.Host != b[i].Host || !slices.Equal(root.IDs, b[i].IDs) {
			return false
		}
	}
	return true
}

var errPairRootsChanged = errors.New("synchronization root changed; reload is required")

func rootsOverlap(a, b scan.RootIdentity) bool {
	return a.Host == b.Host && (slices.Contains(a.IDs, b.IDs[0]) || slices.Contains(b.IDs, a.IDs[0]))
}

func sshInterrupted(err error) bool {
	if errors.Is(err, remote.ErrProtocol) || errors.Is(err, remote.ErrIncompatible) || errors.Is(err, remote.ErrWatchUnavailable) {
		return false
	}
	return errors.Is(err, remote.ErrDisconnected) || errors.Is(err, remote.ErrConnection) || errors.Is(err, context.DeadlineExceeded)
}

func nextReconnectDelay(delay, limit time.Duration) time.Duration {
	return delay + min(delay, limit-delay)
}
