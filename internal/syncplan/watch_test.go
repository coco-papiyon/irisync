package syncplan

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/scan"
)

func TestWatchFailureBeforeStartupDoesNotDispatch(t *testing.T) {
	failures := make(chan error, 1)
	failure := errors.New("notification lost before startup")
	failures <- failure
	called := false
	err := runWatchLoop(context.Background(), scan.Watch{Errors: failures}, scan.Watch{}, scan.Filter{}, config.Sync{}, nil,
		func(context.Context, func(string) bool) (RunResult, error) {
			called = true
			return RunResult{}, nil
		})
	if called || !errors.Is(err, scan.ErrWatchRescan) || !errors.Is(err, failure) {
		t.Fatalf("startup dispatched after watch loss: called=%t error=%v", called, err)
	}
}

func TestChangeDeadlinesAndSubtreeSelection(t *testing.T) {
	at := time.Unix(1700000000, 0)
	c := changes{settings: config.Sync{MinDelay: 60 * time.Second, IdleDelay: 5 * time.Second, MaxDelay: 120 * time.Second}, pending: map[string]window{}}
	add := func(seconds int, path string, subtree bool) {
		t.Helper()
		if err := c.add(at.Add(time.Duration(seconds)*time.Second), scan.Change{Path: path, Subtree: subtree}); err != nil {
			t.Fatal(err)
		}
	}
	add(0, "old", false)
	add(0, "dir", true)
	add(58, "dir/new", false)
	add(58, "old", false)
	atSecond := func(n int) time.Time { return at.Add(time.Duration(n) * time.Second) }
	if next := c.next(); !next.Equal(atSecond(60)) {
		t.Fatalf("first work due at %v", next)
	}
	got := c.take(atSecond(60))
	if !got("dir/ready") || got("dir/new") || got("old") {
		t.Fatal("subtree dispatched a path before its own deadline")
	}
	got = c.take(atSecond(63))
	if !got("old") || got("dir/new") {
		t.Fatal("idle delay was not enforced")
	}
	add(64, "old", false)
	if c.take(atSecond(120))("old") {
		t.Fatal("new update reused the earlier cycle")
	}
	for n := 20; n <= 138; n += 2 {
		add(n, "continuous", false)
	}
	if c.take(atSecond(139))("continuous") {
		t.Fatal("continuous changes dispatched too early")
	}
	if !c.take(atSecond(140))("continuous") {
		t.Fatal("continuous changes starved at the maximum delay")
	}
}
