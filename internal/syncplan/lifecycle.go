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
	ID         string        `json:"id"`
	Desired    state.Desired `json:"desired_state"`
	Actual     string        `json:"actual_state"`
	Phase      string        `json:"phase"`
	Connection string        `json:"connection_state"`
}

type PairManager struct {
	ctx      context.Context
	cancel   context.CancelFunc
	executor Executor
	settings config.Sync
	workers  int
	slots    chan struct{}
	report   func(string, RunResult)
	failure  func(string, error)

	mu        sync.Mutex
	pairs     map[string]*managedPair
	order     []string
	changed   chan struct{}
	callbacks int
}

type managedPair struct {
	config config.Pair
	status PairStatus
	run    *pairRun
	roots  [2]scan.RootIdentity
	err    error
}

type pairRun struct {
	ctx      context.Context
	cancel   context.CancelFunc
	draining context.Context
	drain    context.CancelFunc
	gate     sync.Mutex
	update   func(actual, phase, connection string)
	reserve  func([2]scan.RootIdentity) error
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

func NewPairManager(ctx context.Context, executor Executor, pairs []config.Pair, settings config.Sync, performance config.Performance,
	report func(string, RunResult), failure func(string, error)) (*PairManager, error) {
	settings = watchDefaults(settings)
	if len(pairs) == 0 || performance.MaxConcurrentPairs < 1 || performance.MaxTransfersPerPair < 1 ||
		settings.MinDelay <= 0 || settings.IdleDelay <= 0 || settings.MaxDelay < settings.MinDelay ||
		settings.FullScanInterval <= 0 || settings.RetryInterval <= 0 {
		return nil, errors.New("invalid watch configuration")
	}
	m := &PairManager{executor: executor, settings: settings, workers: performance.MaxTransfersPerPair,
		slots: make(chan struct{}, min(len(pairs), performance.MaxConcurrentPairs)), report: report, failure: failure,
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
		m.pairs[pair.ID] = &managedPair{config: pair, status: PairStatus{pair.ID, desired, "stopped", "none", "disconnected"}}
		m.order = append(m.order, pair.ID)
	}
	m.ctx, m.cancel = context.WithCancel(ctx)
	return m, nil
}

func (m *PairManager) Start(id string) error { return m.request(id, state.Running, false) }

func (m *PairManager) Stop(id string, immediate bool) error {
	return m.request(id, state.Stopped, immediate)
}

func (m *PairManager) request(id string, desired state.Desired, immediate bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	pair := m.pairs[id]
	if pair == nil {
		return errors.New("unknown pair")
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
	r := &pairRun{ctx: ctx, cancel: cancel, draining: draining, drain: drain}
	pair.run = r
	pair.status.Actual, pair.status.Phase, pair.status.Connection = "starting", "none", "connecting"
	r.update = func(actual, phase, connection string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if pair.status.Actual != "stopping" {
			pair.status.Actual, pair.status.Phase, pair.status.Connection = actual, phase, connection
		}
	}
	r.reserve = func(roots [2]scan.RootIdentity) error { return m.reserve(pair, roots) }
	go func() {
		defer cancel()
		id := pair.config.ID
		err := m.executor.runPair(r, pair.config, m.settings, m.workers, m.slots, func(result RunResult) {
			if m.report != nil {
				m.report(id, result)
			}
		})
		m.mu.Lock()
		stopped := pair.status.Actual == "stopping"
		pair.status.Actual, pair.status.Phase, pair.status.Connection = "stopped", "none", "disconnected"
		if err != nil && !stopped && m.ctx.Err() == nil {
			pair.status.Actual = "error"
			pair.err = err
		}
		pair.run, pair.roots = nil, [2]scan.RootIdentity{}
		if stopped && pair.status.Desired == state.Running && m.ctx.Err() == nil {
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
		return nil, errors.New("unknown pair")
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
		active := m.callbacks != 0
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

func (m *PairManager) reserve(pair *managedPair, roots [2]scan.RootIdentity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pair.status.Actual == "stopping" || m.ctx.Err() != nil {
		return context.Canceled
	}
	for _, root := range roots {
		if len(root.IDs) == 0 || !root.Valid(root.IDs[0]) {
			return errors.New("missing synchronization root identity")
		}
	}
	if pair.roots[0].Host != "" {
		for i, a := range pair.roots {
			if a.Host != roots[i].Host || !slices.Equal(a.IDs, roots[i].IDs) {
				return errors.New("synchronization root changed after watch loss")
			}
		}
		return nil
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
	pair.roots = roots
	return nil
}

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
