package syncplan

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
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
}

type watchResult struct {
	report        RunResult
	discovered    []string
	allDiscovered bool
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

func (e Executor) watchJob(ctx context.Context, pair config.Pair, filter scan.Filter, job watchJob, settings config.Sync, workers int) watchResult {
	var result watchResult
	local, err := scan.ScanFiltered(ctx, pair.LocalPath, filter)
	if err != nil {
		result.err = err
		return result
	}
	agent, err := inventoryAgent(ctx, pair)
	if err != nil {
		result.err = err
		return result
	}
	if local.RootID != e.localRootID || agent.RootID != e.agentRootID {
		result.err = errors.New("synchronization root changed after watch registration")
		return result
	}
	for _, inv := range []scan.Inventory{local, agent} {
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
	plan, err := Plan(ctx, e.Store, pair, local, agent)
	if err != nil {
		result.err = err
		return result
	}
	queue, err := e.Store.Queue(ctx, pair.ID)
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
		_, found, err := e.Store.Progress(ctx, pair.ID)
		if err != nil {
			result.err = err
			return result
		}
		needsCheckpoint = !found
	}
	if needsCheckpoint {
		generation, err = e.Store.StartScan(ctx, pair.ID)
		if err != nil {
			result.err = err
			return result
		}
		count := int64(len(local.Files) + len(agent.Files))
		if err := e.Store.SaveScanProgress(ctx, pair.ID, generation, count, &count, nil); err != nil {
			result.err = err
			return result
		}
	}
	if job.mode == watchDiscover || job.mode == watchRestore {
		unchanged := true
		for _, d := range plan {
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
		if job.mode == watchDiscover && unchanged && len(queue) == 0 && result.report.Unresolved == 0 {
			progress, found, err := e.Store.Progress(ctx, pair.ID)
			if err != nil {
				result.err = err
				return result
			}
			cleanup, err := e.Store.PendingTransfers(ctx, pair.ID)
			if err != nil {
				result.err = err
				return result
			}
			if found && len(cleanup) == 0 {
				result.err = e.Store.CompleteInitialSync(ctx, pair.ID, progress.Generation, time.Now())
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
	var mu sync.Mutex
	runFileJobs(ctx, workers, jobs, func(work fileJob) {
		outcome, retryAt, err := e.watchFile(ctx, pair, work, settings.RetryInterval)
		mu.Lock()
		defer mu.Unlock()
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
	if ctx.Err() != nil {
		result.err = ctx.Err()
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
	if len(jobs) == 0 {
		return
	}
	paths := make(chan fileJob)
	var workers sync.WaitGroup
	for i := 0; i < min(limit, len(jobs)); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range paths {
				if ctx.Err() != nil {
					return
				}
				run(job)
			}
		}()
	}
send:
	for _, job := range jobs {
		select {
		case paths <- job:
		case <-ctx.Done():
			break send
		}
	}
	close(paths)
	workers.Wait()
}

func (e Executor) watchFile(ctx context.Context, pair config.Pair, job fileJob, retry time.Duration) (TransferOutcome, time.Time, error) {
	d := job.decision
	var prior *state.File
	current, found, err := e.Store.Baseline(ctx, pair.ID, d.Path)
	if err != nil {
		return "", time.Time{}, err
	}
	if found {
		prior = &current
	}
	id := job.queue.ID
	if id == 0 {
		id, err = e.Store.EnsureQueued(ctx, pair.ID, d.Path)
		if err != nil {
			return "", time.Time{}, err
		}
	}
	attempt, err := e.Store.Claim(ctx, id, time.Now())
	if err != nil {
		if errors.Is(err, state.ErrQueueNotReady) {
			return TransferReobserve, time.Time{}, nil
		}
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
	if outcome == TransferApplied || outcome == TransferVerify {
		return outcome, time.Time{}, err
	}
	// Allow the queue row to be reused after cancellation only if no
	// unresolved transfer was created for this attempt.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	at := time.Now().Add(retry)
	queued, queueErr := e.Store.DeferVerifiedWork(settle, id, attempt, at)
	if !queued {
		at = time.Time{}
	}
	return outcome, at, errors.Join(err, queueErr)
}
