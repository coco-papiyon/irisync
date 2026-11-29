package syncplan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/scan"
)

func testChanges() changes {
	return changes{settings: config.Sync{MinDelay: 30 * time.Millisecond, IdleDelay: 10 * time.Millisecond, MaxDelay: 70 * time.Millisecond,
		FullScanInterval: 60 * time.Millisecond, RetryInterval: time.Millisecond}, pending: make(map[string]window), retries: make(map[string]time.Time)}
}

func TestPeriodicWatchScanDiscoversMissedChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pending := testChanges()
	local := scan.Watch{Events: make(chan scan.Change), Errors: make(chan error)}
	agent := scan.Watch{Events: make(chan scan.Change), Errors: make(chan error)}
	var foundAt time.Time
	var applied bool
	err := runWatchLoop(ctx, local, agent, scan.Filter{}, pending, watchInitial, nil, func(ctx context.Context, job watchJob) watchResult {
		switch job.mode {
		case watchDiscover:
			if foundAt.IsZero() {
				foundAt = time.Now()
			}
			return watchResult{discovered: []string{"missed"}}
		case watchApply:
			applied = job.selected("missed") && !job.selected("unrelated") && time.Since(foundAt) >= pending.settings.MinDelay
			cancel()
		}
		return watchResult{}
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !applied {
		t.Fatal("periodic discovery did not dispatch the settled path")
	}
}

func TestWatchOverflowRecoversButDisconnectAndRootChangeStop(t *testing.T) {
	for _, tt := range []struct {
		name                                 string
		fault                                error
		changeRoot, jobFailures, wantRestore bool
	}{
		{name: "overflow", fault: scan.ErrWatchOverflow, wantRestore: true},
		{name: "overflow with concurrent job failure", fault: scan.ErrWatchOverflow, jobFailures: true, wantRestore: true},
		{name: "disconnect", fault: io.EOF},
		{name: "root replaced", fault: scan.ErrWatchOverflow, changeRoot: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			pending := testChanges()
			agentFault := make(chan error, 1)
			var opens atomic.Int32
			var restored atomic.Bool
			var dispatched atomic.Bool
			err := superviseWatch(ctx, pending, scan.Filter{}, nil, func(context.Context) (scan.Watch, scan.Watch, error) {
				n := opens.Add(1)
				remoteID := "agent"
				if tt.changeRoot && n > 1 {
					remoteID = "replacement"
				}
				return scan.Watch{RootID: "local"}, scan.Watch{RootID: remoteID, Errors: agentFault}, nil
			}, func(ctx context.Context, localID, agentID string, job watchJob) watchResult {
				switch job.mode {
				case watchInitial:
					agentFault <- tt.fault
					if tt.jobFailures {
						return watchResult{err: errors.New("job failed during overflow")}
					}
					<-ctx.Done()
					return watchResult{err: ctx.Err()}
				case watchRestore:
					restored.Store(localID == "local" && agentID == "agent")
					return watchResult{discovered: []string{"missed"}}
				case watchApply:
					dispatched.Store(restored.Load() && job.selected("missed"))
					cancel()
				}
				return watchResult{}
			})
			if tt.wantRestore {
				if err != nil || !dispatched.Load() || opens.Load() != 2 {
					t.Fatalf("overflow did not recover: error=%v opens=%d", err, opens.Load())
				}
			} else if err == nil || dispatched.Load() || restored.Load() || (!tt.changeRoot && opens.Load() != 1) {
				t.Fatalf("watch did not stop safely: error=%v opens=%d", err, opens.Load())
			}
		})
	}
}

func TestWatchDiscoveryPreservesDeadlineAndRetry(t *testing.T) {
	p := testChanges()
	at := time.Unix(0, 0)
	if err := p.add(at, scan.Change{Path: "from-watch"}); err != nil {
		t.Fatal(err)
	}
	p.retries["retry"] = at.Add(time.Second)
	p.discover(at.Add(15*time.Millisecond), []string{"from-watch", "discovered", "retry"}, false)
	if !p.next().Equal(at.Add(30 * time.Millisecond)) {
		t.Fatal("discovery moved an existing deadline")
	}
	selected := p.take(at.Add(30 * time.Millisecond))
	if !selected("from-watch") || selected("discovered") || selected("retry") {
		t.Fatal("discovery dispatched unsettled paths")
	}
	if selected = p.take(at.Add(45 * time.Millisecond)); !selected("discovered") || selected("retry") {
		t.Fatal("discovery lost new work or retry schedule")
	}
}

func TestPairAndFileLimitsMakeProgressUnderLoad(t *testing.T) {
	const pairs, files = 5, 300
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	slots := make(chan struct{}, 2)
	var active, peak atomic.Int32
	var arrived atomic.Int32
	pairsTogether := make(chan struct{})
	var wg sync.WaitGroup
	perPair := [pairs]atomic.Int32{}
	for id := 0; id < pairs; id++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			withPairSlot(ctx, slots, func() watchResult {
				now := active.Add(1)
				defer active.Add(-1)
				updatePeak(&peak, now)
				if now > 2 {
					t.Errorf("active pairs = %d", now)
				}
				if arrived.Add(1) == 2 {
					close(pairsTogether)
				}
				select {
				case <-pairsTogether:
				case <-ctx.Done():
					return watchResult{err: ctx.Err()}
				}
				var live, maximum atomic.Int32
				var started atomic.Int32
				filesTogether := make(chan struct{})
				jobs := make([]fileJob, files)
				for index := range jobs {
					jobs[index].decision.Path = fmt.Sprintf("%d/%d", id, index)
				}
				runFileJobs(ctx, 2, jobs, func(fileJob) {
					n := live.Add(1)
					updatePeak(&maximum, n)
					if n > 2 {
						t.Errorf("active files = %d", n)
					}
					if started.Add(1) == 2 {
						close(filesTogether)
					}
					select {
					case <-filesTogether:
					case <-ctx.Done():
					}
					perPair[id].Add(1)
					live.Add(-1)
				})
				if maximum.Load() != 2 {
					t.Errorf("files did not run concurrently: %d", maximum.Load())
				}
				return watchResult{}
			})
		}(id)
	}
	wg.Wait()
	if peak.Load() != 2 {
		t.Fatalf("pairs did not run concurrently: %d", peak.Load())
	}
	for id := range perPair {
		if perPair[id].Load() != files {
			t.Fatalf("pair %d completed only %d files", id, perPair[id].Load())
		}
	}
}

func TestBusyWatchStillDispatchesSettledPaths(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	events := make(chan scan.Change, 4096)
	for i := 0; i < 2048; i++ {
		events <- scan.Change{Path: fmt.Sprintf("burst/%03d", i%128)}
	}
	pending := testChanges()
	pending.settings.FullScanInterval = time.Hour
	var selected atomic.Int32
	err := runWatchLoop(ctx, scan.Watch{Events: events}, scan.Watch{}, scan.Filter{}, pending, watchInitial, nil,
		func(ctx context.Context, job watchJob) watchResult {
			if job.mode == watchApply {
				for i := 0; i < 128; i++ {
					if job.selected(fmt.Sprintf("burst/%03d", i)) {
						selected.Add(1)
					}
				}
				if selected.Load() >= 128 {
					cancel()
				}
			}
			return watchResult{}
		})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if selected.Load() < 128 {
		t.Fatalf("work was starved by the burst: %d", selected.Load())
	}
}

func updatePeak(peak *atomic.Int32, n int32) {
	for prev := peak.Load(); n > prev; prev = peak.Load() {
		if peak.CompareAndSwap(prev, n) {
			return
		}
	}
}
