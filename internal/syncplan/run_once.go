package syncplan

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

type RunResult struct {
	Applied    int
	Unresolved int
	excluded   int64
}

// RunOnce scans and processes a single pair. A failed or partial inventory
// never establishes absence for an unverified path.
func (e Executor) RunOnce(ctx context.Context, pair config.Pair) (RunResult, error) {
	return e.runSelection(ctx, pair, nil)
}

func (e Executor) runSelection(ctx context.Context, pair config.Pair, selected func(string) bool) (report RunResult, runResultErr error) {
	finish := e.startJob(ctx, pair.ID, "sync_once")
	defer func() { finish(report, runResultErr) }()
	filter, err := scan.NewFilter(pair.Exclude)
	if err != nil {
		return report, err
	}
	local, err := scan.ScanFiltered(ctx, pair.LocalPath, filter)
	if err != nil {
		return report, err
	}
	remoteInventory, err := inventoryAgent(ctx, pair)
	if err != nil {
		return report, err
	}
	if (e.localRootID != "" && e.localRootID != local.RootID) || (e.agentRootID != "" && e.agentRootID != remoteInventory.RootID) {
		return report, scan.ErrWatchRescan
	}
	e.localRootID, e.agentRootID = local.RootID, remoteInventory.RootID
	plan, err := Plan(ctx, e.Store, pair, local, remoteInventory)
	if err != nil {
		return report, err
	}
	var generation int64
	if selected == nil {
		generation, err = e.Store.StartScan(ctx, pair.ID)
		if err != nil {
			return report, err
		}
		observed := int64(len(local.Files) + len(remoteInventory.Files))
		if err := e.Store.SaveScanProgress(ctx, pair.ID, generation, observed, &observed, nil); err != nil {
			return report, err
		}
	}
	for _, inventory := range []scan.Inventory{local, remoteInventory} {
		report.excluded += inventory.ExcludedObservations
		for _, issue := range inventory.Issues {
			if issue.Kind != scan.ReservedName && !filter.Excludes(issue.Path) && (selected == nil || issue.Path == "" || selected(issue.Path)) {
				report.Unresolved++
			}
		}
	}
	queue, err := e.Store.Queue(ctx, pair.ID)
	if err != nil {
		return report, err
	}
	byPath := make(map[string]state.QueueItem)
	for _, q := range queue {
		if _, exists := byPath[q.Path]; !exists {
			byPath[q.Path] = q
		}
	}
	var runErr error
	for _, d := range plan {
		if selected != nil && !selected(d.Path) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return report, errors.Join(runErr, err)
		}
		existing, queued := byPath[d.Path]
		if d.Action == NoChange && !queued {
			continue
		}
		if d.Action == Reobserve || d.Action == Conflict && !resolvable(d.Reason) {
			e.recordConflict(ctx, pair.ID, d)
			report.Unresolved++
			continue
		}
		var prior *state.File
		baseline, found, err := e.Store.Baseline(ctx, pair.ID, d.Path)
		if err != nil {
			return report, err
		}
		if found {
			prior = &baseline
		}
		id := existing.ID
		if !queued {
			id, err = e.Store.Enqueue(ctx, pair.ID, d.Path)
			if err != nil {
				return report, err
			}
		}
		attempt, err := e.Store.Claim(ctx, id, time.Now())
		if err != nil {
			e.recordFile(ctx, pair.ID, d.Path, id, "", err)
			report.Unresolved++
			runErr = errors.Join(runErr, err)
			continue
		}
		outcome := TransferReobserve
		switch d.Action {
		case RefreshBaseline, RecordDeletion, NoChange:
			err = e.applyObservation(ctx, pair, d, prior, id, attempt)
			if err == nil {
				outcome = TransferApplied
			}
		default:
			outcome, err = e.Execute(ctx, pair, d, prior, id, attempt)
		}
		e.recordFile(ctx, pair.ID, d.Path, id, outcome, err)
		if outcome == TransferApplied && err == nil {
			report.Applied++
			continue
		}
		report.Unresolved++
		runErr = errors.Join(runErr, err)
		if outcome == TransferReobserve || outcome == TransferExisting || outcome == "" {
			runErr = errors.Join(runErr, e.Store.RetryIfRunning(ctx, id, attempt))
		}
	}
	pending, err := e.Store.Queue(ctx, pair.ID)
	if err != nil {
		return report, errors.Join(runErr, err)
	}
	active := 0
	for _, item := range pending {
		if !filter.Excludes(item.Path) && (selected == nil || selected(item.Path)) {
			active++
		}
	}
	if active > report.Unresolved {
		report.Unresolved = active
	}
	transfers, err := e.Store.PendingTransfers(ctx, pair.ID)
	if err != nil {
		return report, errors.Join(runErr, err)
	}
	active = 0
	for _, transfer := range transfers {
		if !filter.Excludes(transfer.Path) && (selected == nil || selected(transfer.Path)) {
			active++
		}
	}
	if active > report.Unresolved {
		report.Unresolved = active
	}
	// The database requires an empty queue. Do not complete initialization
	// while preserved excluded queue entries still exist.
	if selected == nil && report.Unresolved == 0 && len(pending) == 0 {
		runErr = errors.Join(runErr, e.Store.CompleteInitialSync(ctx, pair.ID, generation, time.Now()))
	}
	return report, runErr
}

func resolvable(reason ConflictReason) bool {
	switch reason {
	case InitialDifference, BothUpdated, DeleteAndUpdate:
		return true
	}
	return false
}

func inventoryAgent(ctx context.Context, pair config.Pair) (scan.Inventory, error) {
	r, err := newObservationRequest(pair, "inventory")
	if err != nil {
		return scan.Inventory{}, err
	}
	r.Exclude = pair.Exclude
	s, err := remote.OpenTransferSession(ctx, pair.SSH)
	if err != nil {
		return scan.Inventory{}, err
	}
	defer s.Close()
	return s.Inventory(ctx, r)
}

func newObservationRequest(pair config.Pair, path string) (remote.TransferRequest, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return remote.TransferRequest{}, err
	}
	return remote.TransferRequest{Pair: pair.ID, Root: pair.RemotePath, Path: path, ID: hex.EncodeToString(nonce[:]), Direction: remote.Upload}, nil
}

func (e Executor) applyObservation(ctx context.Context, pair config.Pair, d Decision, prior *state.File, id, attempt int64) error {
	r, err := newObservationRequest(pair, d.Path)
	if err != nil {
		return err
	}
	local, err := scan.Observe(ctx, pair.LocalPath, d.Path)
	if err != nil {
		return err
	}
	agent, err := observeAgent(ctx, pair, r)
	if err != nil {
		return err
	}
	if err := e.checkInventoryRoots(local, agent); err != nil {
		return err
	}
	if !matches(local, d.Local) || !matches(agent, d.Remote) {
		return errors.New("path changed after inventory")
	}
	if err := e.baseline(ctx, pair.ID, d.Path, prior); err != nil {
		return err
	}
	var result state.File
	switch d.Action {
	case RefreshBaseline:
		result = stateFile(d.Local.File)
	case RecordDeletion:
		if prior == nil {
			return errors.New("missing previous baseline")
		}
		result = *prior
		result.Deleted = true
	case NoChange:
		if prior == nil {
			if d.Local.Presence != Absent || d.Remote.Presence != Absent {
				return errors.New("missing unchanged baseline")
			}
			return e.Store.FinishUnchanged(ctx, id, attempt)
		}
		result = *prior
	}
	return e.Store.Apply(ctx, state.ConfirmedResult{QueueID: id, Attempt: attempt, Baseline: result})
}

func (e Executor) checkInventoryRoots(local, agent scan.Observation) error {
	if (e.localRootID != "" && e.localRootID != local.RootID) || (e.agentRootID != "" && e.agentRootID != agent.RootID) {
		return errors.New("synchronization root changed after inventory")
	}
	return nil
}
