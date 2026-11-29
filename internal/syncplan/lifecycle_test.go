package syncplan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

func testPairRun(ctx context.Context) *pairRun {
	ctx, cancel := context.WithCancel(ctx)
	draining, drain := context.WithCancel(ctx)
	return &pairRun{ctx: ctx, cancel: cancel, draining: draining, drain: drain,
		update: func(string, string, string) {}, reserve: func(state.PairRoots) error { return nil }}
}

func TestPairStopClosesClaimsAndControlsActiveWork(t *testing.T) {
	for _, immediate := range []bool{false, true} {
		name := "normal"
		if immediate {
			name = "immediate"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			store, err := state.Open(ctx, filepath.Join(t.TempDir(), "state.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			settings := testChanges().settings
			engine := Executor{Store: store}
			manager, err := NewPairManager(ctx, engine, []config.Pair{{ID: "pair"}}, settings,
				config.Performance{MaxConcurrentPairs: 1, MaxTransfersPerPair: 1}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.cancel()
			control := testPairRun(ctx)
			defer control.cancel()
			manager.pairs["pair"].run = control
			started, release, done := make(chan error, 1), make(chan struct{}), make(chan error, 1)
			go func() {
				done <- runPairWatchLoop(control.ctx, control, scan.Watch{}, scan.Watch{}, scan.Filter{}, testChanges(), watchInitial, nil,
					func(work context.Context, job watchJob) watchResult {
						_, _, err := engine.claimWatchFile(work, "pair", fileJob{decision: Decision{Path: "active"}}, control)
						started <- err
						select {
						case <-release:
						case <-work.Done():
						}
						return watchResult{}
					})
			}()
			select {
			case err := <-started:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("work did not start")
			}
			if err := manager.Stop("pair", immediate); err != nil {
				t.Fatal(err)
			}
			saved, err := store.Pair(ctx, "pair")
			if err != nil || saved.Desired != state.Stopped {
				t.Fatalf("stop not saved: %+v %v", saved, err)
			}
			_, _, err = engine.claimWatchFile(ctx, "pair", fileJob{decision: Decision{Path: "late"}}, control)
			if !errors.Is(err, state.ErrQueueNotReady) {
				t.Fatalf("new claim after stop: %v", err)
			}
			if !immediate {
				select {
				case <-done:
					t.Fatal("normal stop abandoned active work")
				case <-time.After(30 * time.Millisecond):
				}
				close(release)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("stop did not finish")
			}
		})
	}
}

func TestSSHReconnectWaitsForRecoveryScan(t *testing.T) {
	for _, failRecovery := range []bool{false, true} {
		name := "resume"
		if failRecovery {
			name = "incomplete scan"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			r := testPairRun(ctx)
			defer r.cancel()
			var disconnects, reconnects int64
			r.record = func(event state.Event, delta state.Counters) {
				if event.Outcome == "disconnected" {
					disconnects++
				}
				reconnects += delta.Reconnects
			}
			pending := testChanges()
			var opens int
			var restored, applied bool
			faults := make(chan error, 1)
			incomplete := errors.New("incomplete scan")
			err := supervisePairWatch(r.ctx, r, watchInitial, pending, scan.Filter{}, nil, func(context.Context) (scan.Watch, scan.Watch, error) {
				opens++
				if opens == 2 {
					return scan.Watch{}, scan.Watch{}, remote.ErrConnection
				}
				return scan.Watch{RootID: "local"}, scan.Watch{RootID: "agent", Errors: faults}, nil
			}, func(ctx context.Context, _, _ string, job watchJob) watchResult {
				switch job.mode {
				case watchInitial:
					faults <- remote.ErrDisconnected
					<-ctx.Done()
				case watchRestore:
					if failRecovery {
						return watchResult{err: incomplete}
					}
					restored = true
					return watchResult{discovered: []string{"during-outage"}}
				case watchApply:
					applied = restored && job.selected("during-outage")
					cancel()
				}
				return watchResult{}
			})
			wantReconnects := int64(1)
			if failRecovery {
				wantReconnects = 0
			}
			if disconnects != 1 || reconnects != wantReconnects {
				t.Fatalf("connection history: disconnects=%d reconnects=%d", disconnects, reconnects)
			}
			if failRecovery {
				if !errors.Is(err, incomplete) || applied || opens != 3 {
					t.Fatalf("unsafe recovery: error=%v applied=%v opens=%d", err, applied, opens)
				}
			} else if err != nil || !restored || !applied || opens != 3 {
				t.Fatalf("reconnect: error=%v restored=%v applied=%v opens=%d", err, restored, applied, opens)
			}
		})
	}
}

func TestInitialSSHFailureDoesNotCountAsReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r := testPairRun(ctx)
	defer r.cancel()
	var attempts int
	var outcomes []string
	var reconnects int64
	r.record = func(event state.Event, delta state.Counters) {
		outcomes = append(outcomes, event.Outcome)
		reconnects += delta.Reconnects
	}
	err := supervisePairWatch(r.ctx, r, watchInitial, testChanges(), scan.Filter{}, func(RunResult) { cancel() },
		func(context.Context) (scan.Watch, scan.Watch, error) {
			attempts++
			if attempts <= 2 {
				return scan.Watch{}, scan.Watch{}, remote.ErrConnection
			}
			return scan.Watch{RootID: "local"}, scan.Watch{RootID: "agent"}, nil
		}, func(context.Context, string, string, watchJob) watchResult { return watchResult{} })
	if err != nil || attempts != 3 || reconnects != 0 || !slices.Equal(outcomes, []string{"connect_failed", "connected"}) {
		t.Fatalf("initial connection history: error=%v attempts=%d reconnects=%d outcomes=%v", err, attempts, reconnects, outcomes)
	}
}

func TestManualScanRunsAfterActiveJobAndWaitsForDiscovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	control := testPairRun(ctx)
	defer control.cancel()
	control.manual = make(chan chan error, 1)
	pending := testChanges()
	pending.settings.FullScanInterval = time.Hour
	jobs, release := make(chan watchJobMode, 2), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runPairWatchLoop(ctx, control, scan.Watch{}, scan.Watch{}, scan.Filter{}, pending, watchInitial, nil,
			func(ctx context.Context, job watchJob) watchResult {
				jobs <- job.mode
				select {
				case <-release:
				case <-ctx.Done():
				}
				return watchResult{}
			})
	}()
	readJob := func() watchJobMode {
		t.Helper()
		select {
		case job := <-jobs:
			return job
		case <-ctx.Done():
			t.Fatal("job did not run")
			return watchInitial
		}
	}
	if job := readJob(); job != watchInitial {
		t.Fatalf("initial job: %v", job)
	}
	result := make(chan error, 1)
	control.manual <- result
	select {
	case <-jobs:
		t.Fatal("manual scan overlapped active job")
	case <-time.After(15 * time.Millisecond):
	}
	release <- struct{}{}
	if job := readJob(); job != watchDiscover {
		t.Fatalf("manual job: %v", job)
	}
	select {
	case <-result:
		t.Fatal("manual scan completed before discovery returned")
	default:
	}
	release <- struct{}{}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("manual scan never acknowledged")
	}
	cancel()
	<-done
}

func TestManualScanQueueFailsWhenWatchEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	control := testPairRun(ctx)
	defer control.cancel()
	control.manual = make(chan chan error, 1)
	result := make(chan error, 1)
	control.manual <- result
	failures := make(chan error, 1)
	failures <- remote.ErrDisconnected
	err := runPairWatchLoop(ctx, control, scan.Watch{}, scan.Watch{Errors: failures}, scan.Filter{}, testChanges(), watchInitial, nil,
		func(context.Context, watchJob) watchResult {
			t.Error("started a job after watch failure")
			return watchResult{}
		})
	if !errors.Is(err, remote.ErrDisconnected) {
		t.Fatalf("watch error: %v", err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrPairNotReady) {
			t.Fatalf("manual scan error: %v", err)
		}
	default:
		t.Fatal("buffered request was left pending")
	}
	if control.manualOpen {
		t.Fatal("ended watch still accepts manual scans")
	}
}

func TestManualScanWaitEndsWhenStopStarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	control := testPairRun(ctx)
	defer control.cancel()
	control.manual = make(chan chan error, 1)
	control.manualOpen = true
	manager := PairManager{pairs: map[string]*managedPair{
		"pair": {run: control, status: PairStatus{Actual: "running", Desired: state.Running, Connection: "connected"}},
	}}
	wait, err := manager.RequestScan("pair")
	if err != nil {
		t.Fatal(err)
	}
	control.drain()
	if err := wait(ctx); !errors.Is(err, ErrPairNotReady) || control.ctx.Err() != nil {
		t.Fatalf("manual request did not exit before graceful stop completed: %v", err)
	}
}

func TestRootReservationsRejectEqualAndNestedDirectories(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base := t.TempDir()
	one, two, three := filepath.Join(base, "one"), filepath.Join(base, "two"), filepath.Join(base, "three")
	child := filepath.Join(two, "child")
	for _, dir := range []string{one, two, three, child} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	identify := func(dir string) scan.RootIdentity {
		t.Helper()
		inventory, err := scan.ScanFiltered(ctx, dir, scan.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		identity, err := scan.IdentifyRoot(dir, inventory.RootID)
		if err != nil {
			t.Fatal(err)
		}
		return identity
	}
	a, b, c, nested := identify(one), identify(two), identify(three), identify(child)
	first, second := &managedPair{}, &managedPair{}
	m := PairManager{ctx: ctx, pairs: map[string]*managedPair{"first": first, "second": second}, order: []string{"first", "second"}}
	if err := m.reserve(first, [2]scan.RootIdentity{a, b}); err != nil {
		t.Fatal(err)
	}
	for _, conflict := range []scan.RootIdentity{identify(two), nested} {
		if err := m.reserve(second, [2]scan.RootIdentity{c, conflict}); err == nil || !strings.Contains(err.Error(), "overlaps") {
			t.Fatalf("expected overlap: %v", err)
		}
	}
	if err := m.reserve(first, [2]scan.RootIdentity{a, c}); err == nil {
		t.Fatal("reserved root replacement was admitted")
	}
}
