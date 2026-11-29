package syncplan

import (
	"container/list"
	"context"
	"sync"
)

type workLimit struct {
	mu    sync.Mutex
	size  int
	inUse int
	wait  list.List
}

type workWaiter struct {
	ready   chan struct{}
	granted bool
}

func newWorkLimit(size int) *workLimit { return &workLimit{size: size} }

func (l *workLimit) set(size int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.size = size
	l.grant()
}

func (l *workLimit) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := &workWaiter{ready: make(chan struct{})}
	l.mu.Lock()
	element := l.wait.PushBack(w)
	l.grant()
	l.mu.Unlock()
	select {
	case <-ctx.Done():
		l.mu.Lock()
		if w.granted {
			l.inUse--
		} else {
			l.wait.Remove(element)
		}
		l.grant()
		l.mu.Unlock()
		return nil, ctx.Err()
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			l.release()
			return nil, err
		}
		return l.release, nil
	}
}

func (l *workLimit) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inUse--
	l.grant()
}

func (l *workLimit) grant() {
	for l.inUse < l.size && l.wait.Len() != 0 {
		w := l.wait.Remove(l.wait.Front()).(*workWaiter)
		w.granted = true
		l.inUse++
		close(w.ready)
	}
}
