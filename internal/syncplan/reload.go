package syncplan

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

type pairReload struct {
	config   config.Pair
	current  *managedPair
	previous config.Pair
	known    state.PairRoots
	roots    state.PairRoots
	desired  state.Desired
	verify   bool
	probe    bool
	archive  bool
	rebuild  bool
	active   bool
}

type reloadPlan struct {
	pairs        []pairReload
	drain        []*managedPair
	refreshRoots bool
}

func (m *PairManager) Reload(pairs []config.Pair, settings config.Sync, performance config.Performance) error {
	m.operations.Lock()
	defer m.operations.Unlock()
	settings = watchDefaults(settings)
	if err := validateWatchSettings(settings, performance); err != nil {
		return err
	}
	for _, pair := range pairs {
		if _, err := scan.NewFilter(pair.Exclude); err != nil {
			return fmt.Errorf("validate exclusions for pair %q: %w", pair.ID, err)
		}
		request, err := pairWatchRequest(pair)
		if err != nil {
			return err
		}
		if err := remote.ValidateWatchRequest(request); err != nil {
			return fmt.Errorf("validate watch request for pair %q: %w", pair.ID, err)
		}
	}
	plan, err := m.planReload(pairs)
	if err != nil {
		return err
	}
	if err := m.checkReloadRoots(&plan); err != nil {
		return err
	}

	m.mu.Lock()
	m.reloading = true
	for _, pair := range plan.drain {
		pair.reloading = true
		if run := pair.run; run != nil {
			run.gate.Lock()
			pair.status.Actual = "stopping"
			run.drain()
			run.gate.Unlock()
		}
	}
	m.notify()
	m.mu.Unlock()

	if err := m.finishReload(plan, settings, performance); err != nil {
		m.mu.Lock()
		for _, pair := range plan.drain {
			pair.reloading = false
			if pair.run == nil && pair.err == nil && pair.status.Desired == state.Running && m.ctx.Err() == nil {
				m.launch(pair)
			}
		}
		m.reloading = false
		m.notify()
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *PairManager) planReload(pairs []config.Pair) (reloadPlan, error) {
	var plan reloadPlan
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return plan, err
	}
	seen := make(map[string]bool, len(pairs))
	for _, pair := range pairs {
		if pair.ID == "" || seen[pair.ID] {
			return plan, errors.New("watch pair IDs must be nonempty and unique")
		}
		seen[pair.ID] = true
		item := pairReload{config: pair, current: m.pairs[pair.ID]}
		if old := item.current; old != nil {
			item.previous, item.known, item.desired = old.config, old.known, old.status.Desired
			item.active = old.run != nil && old.status.Connection == "connected"
			item.verify = !sameEndpoints(old.config, pair) || errors.Is(old.err, errPairRootsChanged)
			item.rebuild = item.verify || !slices.Equal(old.config.Exclude, pair.Exclude)
			if item.rebuild {
				plan.drain = append(plan.drain, old)
			}
		} else {
			saved, err := m.executor.Store.Pair(m.ctx, pair.ID)
			if err != nil {
				return plan, err
			}
			item.known, err = m.executor.Store.PairRoots(m.ctx, pair.ID)
			if err != nil {
				return plan, err
			}
			item.desired, item.verify = RequestedState(pair.Startup, saved.Desired), true
		}
		item.roots = item.known
		item.probe = item.verify || (item.rebuild && item.active)
		plan.refreshRoots = plan.refreshRoots || item.verify
		plan.pairs = append(plan.pairs, item)
	}
	for _, id := range m.order {
		if !seen[id] {
			plan.drain = append(plan.drain, m.pairs[id])
		}
	}
	return plan, nil
}

func RequestedState(policy config.Startup, saved state.Desired) state.Desired {
	if policy == config.Start || (policy == config.Restore && saved == state.Running) {
		return state.Running
	}
	return state.Stopped
}

func sameEndpoints(a, b config.Pair) bool {
	return a.LocalPath == b.LocalPath && a.RemotePath == b.RemotePath && a.SSH == b.SSH
}

func inspectPairRoots(ctx context.Context, pair config.Pair) (state.PairRoots, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	filter, err := scan.NewFilter(pair.Exclude)
	if err != nil {
		return state.PairRoots{}, err
	}
	local, agent, err := openPairWatches(ctx, pair, filter)
	if err != nil {
		return state.PairRoots{}, err
	}
	roots := state.PairRoots{local.Identity, agent.Identity}
	if !roots.Valid() {
		return state.PairRoots{}, errors.New("missing synchronization root identity")
	}
	if err := errors.Join(watchFailure(local), watchFailure(agent)); err != nil {
		return state.PairRoots{}, err
	}
	return roots, nil
}

func (m *PairManager) checkReloadRoots(plan *reloadPlan) error {
	for i := range plan.pairs {
		item := &plan.pairs[i]
		if item.probe || (plan.refreshRoots && !item.roots.Valid()) {
			roots, err := inspectPairRoots(m.ctx, item.config)
			if err != nil {
				return fmt.Errorf("validate roots for pair %q: %w", item.config.ID, err)
			}
			if !item.verify && item.known.Valid() && !sameRootLocations(item.known, roots) {
				return fmt.Errorf("pair %q: %w", item.config.ID, errPairRootsChanged)
			}
			item.roots = roots
		}
		if !item.verify {
			continue
		}
		known := item.known
		if !known.Valid() && item.current != nil {
			// A database from before root binding may still have a baseline.
			// Only carry it to a changed endpoint when both endpoints match.
			if sameEndpoints(item.previous, item.config) {
				known = item.roots
			} else if previous, err := inspectPairRoots(m.ctx, item.previous); err == nil {
				known = previous
			}
		}
		if !known.SameDirectories(item.roots) {
			hasHistory, err := m.executor.Store.PairHasHistory(m.ctx, item.config.ID)
			if err != nil {
				return err
			}
			item.archive = hasHistory || known.Valid()
			if item.archive {
				if err := m.executor.Store.CheckPairCanArchive(m.ctx, item.config.ID, item.active); err != nil {
					return fmt.Errorf("pair %q: %w", item.config.ID, err)
				}
			}
		}
	}
	if !plan.refreshRoots {
		return nil
	}
	return validateReloadTopology(plan.pairs)
}

func validateReloadTopology(pairs []pairReload) error {
	for i, pair := range pairs {
		if rootsOverlap(pair.roots[0], pair.roots[1]) {
			return fmt.Errorf("synchronization roots overlap within pair %q", pair.config.ID)
		}
		for _, other := range pairs[:i] {
			for _, root := range pair.roots {
				for _, alternate := range other.roots {
					if rootsOverlap(root, alternate) {
						return fmt.Errorf("synchronization roots overlap between pairs %q and %q", pair.config.ID, other.config.ID)
					}
				}
			}
		}
	}
	return nil
}

func (m *PairManager) finishReload(plan reloadPlan, settings config.Sync, performance config.Performance) error {
	if err := m.waitForReloadDrain(plan.drain); err != nil {
		return err
	}
	for _, item := range plan.pairs {
		if !item.probe {
			continue
		}
		roots, err := inspectPairRoots(m.ctx, item.config)
		if err != nil {
			return fmt.Errorf("recheck roots for pair %q: %w", item.config.ID, err)
		}
		if !sameRootLocations(item.roots, roots) {
			return fmt.Errorf("pair %q: %w", item.config.ID, errPairRootsChanged)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	if plan.refreshRoots {
		for i := range plan.pairs {
			item := &plan.pairs[i]
			if !item.verify && item.current != nil && item.current.known.Valid() {
				item.roots = item.current.known
			}
			if item.verify && item.current != nil && item.current.known.Valid() {
				item.archive = !item.current.known.SameDirectories(item.roots)
			}
		}
		if err := validateReloadTopology(plan.pairs); err != nil {
			return err
		}
	}
	changes := make([]state.PairConfigChange, 0, len(plan.pairs))
	for _, item := range plan.pairs {
		if item.verify {
			changes = append(changes, state.PairConfigChange{ID: item.config.ID, Roots: item.roots, Desired: item.desired, Archive: item.archive})
		}
	}
	if err := m.executor.Store.ApplyPairConfig(m.ctx, changes); err != nil {
		return err
	}
	m.applyReload(plan, settings, performance)
	return nil
}

func (m *PairManager) waitForReloadDrain(pairs []*managedPair) error {
	for {
		m.mu.Lock()
		drained := true
		for _, pair := range pairs {
			drained = drained && pair.run == nil
		}
		changed := m.changed
		m.mu.Unlock()
		if drained {
			return nil
		}
		select {
		case <-m.ctx.Done():
			return m.ctx.Err()
		case <-changed:
		}
	}
}

func (m *PairManager) applyReload(plan reloadPlan, settings config.Sync, performance config.Performance) {
	next := make(map[string]*managedPair, len(plan.pairs))
	order := make([]string, 0, len(plan.pairs))
	m.runtimeMu.Lock()
	m.slots.set(performance.MaxConcurrentPairs)
	for _, item := range plan.pairs {
		pair := item.current
		if pair == nil {
			pair = newManagedPair(item.config, item.desired, item.roots, settings, performance.MaxTransfersPerPair)
		} else {
			pair.config = item.config
			pair.status.Startup = item.config.Startup
			pair.files.set(performance.MaxTransfersPerPair)
			pair.setWatchOptions(item.config, settings)
		}
		if item.archive {
			pair.pending = newChanges(settings)
		}
		if item.verify {
			pair.known = item.roots
		}
		if item.probe {
			pair.expected = item.roots
		}
		pair.reloading = false
		next[item.config.ID] = pair
		order = append(order, item.config.ID)
	}
	m.runtimeMu.Unlock()
	m.pairs, m.order = next, order
	for _, item := range plan.pairs {
		pair := next[item.config.ID]
		if (item.current == nil || item.rebuild) && item.desired == state.Running {
			pair.err = nil
			m.launch(pair)
		}
	}
	m.reloading = false
	m.notify()
}
