package syncplan

import (
	"context"
	"testing"
	"time"
)

func TestLowerWorkLimitWaitsForStartedJobs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	l := newWorkLimit(2)
	first, err := l.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := l.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l.set(1)
	type result struct {
		release func()
		err     error
	}
	third := make(chan result, 1)
	go func() {
		release, err := l.acquire(ctx)
		third <- result{release, err}
	}()
	first()
	select {
	case <-third:
		t.Fatal("new job passed the lower limit while another job was running")
	case <-time.After(30 * time.Millisecond):
	}
	second()
	select {
	case got := <-third:
		if got.err != nil {
			t.Fatal(got.err)
		}
		got.release()
	case <-ctx.Done():
		t.Fatal("waiting job did not acquire the freed capacity")
	}
}
