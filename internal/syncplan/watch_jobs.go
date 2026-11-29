package syncplan

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

type watchJobMode uint8

const (
	watchInitial watchJobMode = iota
	watchDiscover
	watchRestore
	watchApply
)

type watchJob struct {
	mode     watchJobMode
	selected func(string) bool
	control  *pairRun
	scanCtx  context.Context
	timing   config.Sync
}

type watchResult struct {
	report        RunResult
	discovered    []string
	allDiscovered bool
	recheck       bool
	reschedule    bool
	retries       map[string]time.Time
	err           error
}

type fileJob struct {
	decision Decision
	queue    state.QueueItem
}

func actionable(d Decision) bool {
	return d.Action != Reobserve && (d.Action != Conflict || resolvable(d.Reason))
}

func (e Executor) watchJob(ctx context.Context, pair config.Pair, filter scan.Filter, job watchJob, settings config.Sync, workers *workLimit) watchResult {
	var result watchResult
	scanCtx := ctx
	if job.scanCtx != nil {
		scanCtx = job.scanCtx
	}
	local, err := scan.ScanFiltered(scanCtx, pair.LocalPath, filter)
	if err != nil {
		result.err = err
		return result
	}
	agent, err := inventoryAgent(scanCtx, pair)
	if err != nil {
		result.err = err
		return result
	}
	if local.RootID != e.localRootID || agent.RootID != e.agentRootID {
		result.err = errors.New("synchronization root changed after watch registration")
		return result
	}
	for _, inv := range []scan.Inventory{local, agent} {
		result.report.excluded += inv.ExcludedObservations
		if !inv.Complete {
			result.err = errors.New("watch inventory incomplete")
			return result
		}
		for _, issue := range inv.Issues {
			if issue.Kind == scan.ReservedName || issue.Kind == scan.Excluded || filter.Excludes(issue.Path) {
				continue
			}
			if job.mode == watchRestore {
				result.err = errors.New("watch recovery requires a complete inventory")
				return result
			}
			if job.selected == nil || issue.Path == "" || job.selected(issue.Path) {
				result.report.Unresolved++
			}
		}
	}
	if job.control != nil && (job.mode == watchRestore || job.mode == watchDiscover) && result.report.Unresolved == 0 {
		if job.mode == watchRestore {
			if err := e.Store.ResetWatchClaims(scanCtx, pair.ID); err != nil {
				result.err = err
				return result
			}
		}
		var recovered RunResult
		recovered, result.err = e.verifyWatchTransfers(ctx, pair, filter, job.control)
		result.report.Applied += recovered.Applied
		result.report.Unresolved += recovered.Unresolved
		if result.err != nil {
			return result
		}
	}
	plan, err := Plan(scanCtx, e.Store, pair, local, agent)
	if err != nil {
		result.err = err
		return result
	}
	queue, err := e.Store.Queue(scanCtx, pair.ID)
	if err != nil {
		result.err = err
		return result
	}
	byPath := make(map[string]state.QueueItem, len(queue))
	for _, q := range queue {
		if filter.Excludes(q.Path) {
			continue
		}
		if _, exists := byPath[q.Path]; !exists {
			byPath[q.Path] = q
		}
	}
	// A failed unpublished create may leave a queue item after both names
	// disappear. Reobserve it too. It must not turn an empty path into a file.
	extra, err := queuedOnlyDecisions(local, agent, byPath, plan)
	if err != nil {
		result.err = err
		return result
	}
	plan = append(plan, extra...)
	var generation int64
	needsCheckpoint := job.mode == watchInitial
	if job.mode == watchRestore {
		saved, err := e.Store.Pair(scanCtx, pair.ID)
		if err != nil {
			result.err = err
			return result
		}
		needsCheckpoint = saved.InitialSyncCompletedAt == nil
	}
	if needsCheckpoint {
		generation, err = e.Store.StartScan(scanCtx, pair.ID)
		if err != nil {
			result.err = err
			return result
		}
		count := int64(len(local.Files) + len(agent.Files))
		if err := e.Store.SaveScanProgress(scanCtx, pair.ID, generation, count, &count, nil); err != nil {
			result.err = err
			return result
		}
	}
	if job.mode == watchDiscover || job.mode == watchRestore {
		unchanged := true
		for _, d := range plan {
			e.recordConflict(scanCtx, pair.ID, d)
			if d.Action != NoChange {
				unchanged = false
			}
			q, queued := byPath[d.Path]
			if !actionable(d) || (!queued && d.Action == NoChange) || q.Status == state.InProgress || q.Status == state.NeedsVerification {
				continue
			}
			if len(result.discovered) == maxPendingChanges {
				result.allDiscovered = true
				result.discovered = nil
				break
			}
			result.discovered = append(result.discovered, d.Path)
		}
		if unchanged && len(queue) == 0 && result.report.Unresolved == 0 {
			progress, found, err := e.Store.Progress(scanCtx, pair.ID)
			if err != nil {
				result.err = err
				return result
			}
			cleanup, err := e.Store.PendingTransfers(scanCtx, pair.ID)
			if err != nil {
				result.err = err
				return result
			}
			if found && len(cleanup) == 0 {
				result.err = e.Store.CompleteInitialSync(scanCtx, pair.ID, progress.Generation, time.Now())
			}
		}
		return result
	}
	jobs := make([]fileJob, 0)
	now := time.Now()
	result.retries = make(map[string]time.Time)
	for _, d := range plan {
		if job.selected != nil && !job.selected(d.Path) {
			continue
		}
		q, queued := byPath[d.Path]
		if !actionable(d) {
			e.recordConflict(scanCtx, pair.ID, d)
			result.report.Unresolved++
			continue
		}
		if !queued && d.Action == NoChange {
			continue
		}
		switch q.Status {
		case state.InProgress, state.NeedsVerification:
			result.report.Unresolved++
			continue
		case state.RetryWait:
			if q.RetryAt != nil && q.RetryAt.After(now) {
				result.retries[d.Path] = *q.RetryAt
				result.report.Unresolved++
				continue
			}
		}
		jobs = append(jobs, fileJob{decision: d, queue: q})
	}
	sort.SliceStable(jobs, func(i, j int) bool {
		a, b := jobs[i].queue.ID, jobs[j].queue.ID
		if a == 0 && b == 0 {
			return jobs[i].decision.Path < jobs[j].decision.Path
		}
		if a == 0 {
			return false
		}
		if b == 0 {
			return true
		}
		return a < b
	})
	const maxFilesPerTurn = 128
	if len(jobs) > maxFilesPerTurn {
		if job.mode == watchInitial || len(jobs)-maxFilesPerTurn > maxPendingChanges {
			result.allDiscovered = true
		}
		if job.mode != watchInitial {
			for _, waiting := range jobs[maxFilesPerTurn:min(len(jobs), maxFilesPerTurn+maxPendingChanges)] {
				result.retries[waiting.decision.Path] = now
			}
		}
		jobs = jobs[:maxFilesPerTurn]
		result.report.Unresolved++
	}
	if job.control != nil && job.mode == watchInitial {
		job.control.update("running", "initial_syncing", "connected")
	}
	var mu sync.Mutex
	var disconnect error
	fileCtx, cancelFiles := context.WithCancel(ctx)
	defer cancelFiles()
	dispatchCtx, stopDispatch := context.WithCancel(fileCtx)
	defer stopDispatch()
	if job.control != nil {
		stopDraining := context.AfterFunc(job.control.draining, stopDispatch)
		defer stopDraining()
	}
	runLimitedFileJobs(dispatchCtx, workers, jobs, func(work fileJob) {
		if !job.control.admit() {
			return
		}
		if options := job.control.watchOptions(); options != nil {
			if !sameFilePolicy(options.pair, pair) || (job.mode == watchApply && !sameWaitTiming(job.timing, options.sync)) {
				mu.Lock()
				result.reschedule = true
				mu.Unlock()
				stopDispatch()
				return
			}
		}
		outcome, retryAt, err := e.watchFile(fileCtx, pair, work, settings.RetryInterval, job.control)
		mu.Lock()
		defer mu.Unlock()
		if job.control != nil && sshInterrupted(err) {
			disconnect = errors.Join(disconnect, err)
			cancelFiles()
		}
		if !retryAt.IsZero() {
			result.retries[work.decision.Path] = retryAt
		}
		if outcome == TransferApplied && err == nil {
			result.report.Applied++
			return
		}
		result.report.Unresolved++
		if err != nil && retryAt.IsZero() && outcome != TransferVerify {
			result.err = errors.Join(result.err, err)
		}
	})
	if result.reschedule {
		if job.mode == watchInitial {
			result.allDiscovered, result.recheck = true, true
		}
		result.report.Unresolved++
	}
	if disconnect != nil {
		result.err = disconnect
		return result
	}
	if ctx.Err() != nil {
		result.err = ctx.Err()
		return result
	}
	if job.control != nil && job.control.draining.Err() != nil {
		return result
	}
	if generation > 0 && result.err == nil && result.report.Unresolved == 0 {
		outstanding, err := e.Store.Queue(ctx, pair.ID)
		if err != nil {
			result.err = err
			return result
		}
		cleanup, err := e.Store.PendingTransfers(ctx, pair.ID)
		if err != nil {
			result.err = err
			return result
		}
		if len(outstanding) == 0 && len(cleanup) == 0 {
			result.err = e.Store.CompleteInitialSync(ctx, pair.ID, generation, time.Now())
		}
	}
	return result
}

func (e Executor) verifyWatchTransfers(ctx context.Context, pair config.Pair, filter scan.Filter, control *pairRun) (RunResult, error) {
	var result RunResult
	pending, err := e.Store.PendingTransfers(ctx, pair.ID)
	if err != nil {
		return result, err
	}
	for _, attempt := range pending {
		if filter.Excludes(attempt.Path) {
			continue
		}
		if !control.admit() {
			break
		}
		src, dst := e.localRootID, e.agentRootID
		if remote.Direction(attempt.Details.Direction) == remote.Download {
			src, dst = dst, src
		}
		if attempt.Details.SourceRootIdentity != src || attempt.Details.RootIdentity != dst {
			result.Unresolved++
			continue
		}
		outcome, err := e.Recover(ctx, pair, attempt.ID)
		if sshInterrupted(err) || ctx.Err() != nil {
			return result, errors.Join(ctx.Err(), err)
		}
		if err != nil || outcome == TransferVerify {
			result.Unresolved++
		} else if outcome == TransferApplied && attempt.Phase != "confirmed" {
			result.Applied++
		}
	}
	return result, nil
}

func sameFilePolicy(a, b config.Pair) bool {
	return a.MaxFileSize == b.MaxFileSize && a.ConflictPriority == b.ConflictPriority
}

func queuedOnlyDecisions(local, agent scan.Inventory, queue map[string]state.QueueItem, plan []Decision) ([]Decision, error) {
	var extra []Decision
	unplanned := make(map[string]bool, len(queue))
	for path := range queue {
		unplanned[path] = true
	}
	for _, d := range plan {
		delete(unplanned, d.Path)
	}
	if len(unplanned) == 0 {
		return nil, nil
	}
	a, err := indexInventory(local)
	if err != nil {
		return nil, err
	}
	b, err := indexInventory(agent)
	if err != nil {
		return nil, err
	}
	for path := range unplanned {
		left, right := a.observe(path), b.observe(path)
		if left.Presence == Absent && right.Presence == Absent {
			extra = append(extra, Decision{Path: path, Action: NoChange, Local: left, Remote: right})
		}
	}
	return extra, nil
}

func runFileJobs(ctx context.Context, limit int, jobs []fileJob, run func(fileJob)) {
	runLimitedFileJobs(ctx, newWorkLimit(limit), jobs, run)
}

func runLimitedFileJobs(ctx context.Context, limit *workLimit, jobs []fileJob, run func(fileJob)) {
	var workers sync.WaitGroup
	for _, job := range jobs {
		release, err := limit.acquire(ctx)
		if err != nil {
			break
		}
		workers.Add(1)
		go func(job fileJob) {
			defer workers.Done()
			defer release()
			if ctx.Err() == nil {
				run(job)
			}
		}(job)
	}
	workers.Wait()
}

func (e Executor) watchFile(ctx context.Context, pair config.Pair, job fileJob, retry time.Duration, control *pairRun) (TransferOutcome, time.Time, error) {
	d := job.decision
	var prior *state.File
	current, found, err := e.Store.Baseline(ctx, pair.ID, d.Path)
	if err != nil {
		return "", time.Time{}, err
	}
	if found {
		prior = &current
	}
	id, attempt, err := e.claimWatchFile(ctx, pair.ID, job, control)
	if err != nil {
		if errors.Is(err, state.ErrQueueNotReady) {
			return TransferReobserve, time.Time{}, nil
		}
		e.recordFile(ctx, pair.ID, d.Path, job.queue.ID, "", err)
		return "", time.Time{}, err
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
	if outcome == TransferApplied || outcome == TransferVerify {
		return outcome, time.Time{}, err
	}
	// Allow the queue row to be reused after cancellation only if no
	// unresolved transfer was created for this attempt.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if options := control.watchOptions(); options != nil {
		retry = options.sync.RetryInterval
	}
	at := time.Now().Add(retry)
	queued, queueErr := e.Store.DeferVerifiedWork(settle, id, attempt, at)
	if !queued {
		at = time.Time{}
	}
	return outcome, at, errors.Join(err, queueErr)
}

func (e Executor) claimWatchFile(ctx context.Context, pairID string, job fileJob, control *pairRun) (int64, int64, error) {
	if control != nil {
		control.gate.Lock()
		defer control.gate.Unlock()
		if control.draining.Err() != nil {
			return 0, 0, state.ErrQueueNotReady
		}
	}
	id := job.queue.ID
	if id == 0 {
		var err error
		id, err = e.Store.EnsureQueued(ctx, pairID, job.decision.Path)
		if err != nil {
			return 0, 0, err
		}
	}
	attempt, err := e.Store.Claim(ctx, id, time.Now())
	return id, attempt, err
}
