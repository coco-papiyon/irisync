package httpapi

import (
	"context"
	"strconv"
	"sync"
	"time"
)

type operation struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	Pair       string    `json:"pair_id,omitempty"`
	State      string    `json:"state"`
	AcceptedAt time.Time `json:"accepted_at"`
	Error      *problem  `json:"error,omitempty"`
}

type workItem struct {
	id  string
	run func() (func(context.Context) error, error)
}

type operations struct {
	ctx    context.Context
	queue  chan workItem
	done   chan struct{}
	epoch  string
	mu     sync.Mutex
	serial uint64
	items  map[string]operation
	order  []string
	record func(operation)
}

func newOperations(ctx context.Context, epoch string, record func(operation)) *operations {
	q := &operations{ctx: ctx, queue: make(chan workItem, 64), done: make(chan struct{}),
		epoch: epoch, items: make(map[string]operation), record: record}
	go q.run()
	return q
}

func (q *operations) submit(kind, pair string, run func() (func(context.Context) error, error)) (operation, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil || len(q.queue) == cap(q.queue) {
		return operation{}, false
	}
	if len(q.order) == 256 {
		index := -1
		for i, id := range q.order {
			state := q.items[id].State
			if state == "succeeded" || state == "failed" {
				index = i
				break
			}
		}
		if index < 0 {
			return operation{}, false
		}
		delete(q.items, q.order[index])
		copy(q.order[index:], q.order[index+1:])
		q.order = q.order[:len(q.order)-1]
	}
	q.serial++
	id := q.epoch + "-" + strconv.FormatUint(q.serial, 10)
	op := operation{ID: id, Kind: kind, Pair: pair, State: "queued", AcceptedAt: time.Now().UTC()}
	q.items[id] = op
	q.order = append(q.order, id)
	q.queue <- workItem{id: id, run: run}
	return op, true
}

func (q *operations) run() {
	var waiting sync.WaitGroup
	defer close(q.done)
	defer waiting.Wait()
	for {
		select {
		case <-q.ctx.Done():
			return
		case item := <-q.queue:
			if q.ctx.Err() != nil {
				return
			}
			q.set(item.id, "running", nil)
			wait, err := item.run()
			if err == nil && wait != nil {
				waiting.Add(1)
				go func() {
					defer waiting.Done()
					q.finish(item.id, wait(q.ctx))
				}()
			} else {
				q.finish(item.id, err)
			}
		}
	}
}

func (q *operations) finish(id string, err error) {
	op, _ := q.get(id)
	op.State = "succeeded"
	if err != nil {
		_, p := operationProblem(err)
		op.State, op.Error = "failed", &p
	}
	if q.record != nil {
		q.record(op)
	}
	q.set(id, op.State, op.Error)
}

func (q *operations) set(id, status string, reason *problem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	op := q.items[id]
	op.State, op.Error = status, reason
	q.items[id] = op
}

func (q *operations) get(id string) (operation, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	op, found := q.items[id]
	return op, found
}

func (q *operations) all() []operation {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]operation, 0, len(q.order))
	for _, id := range q.order {
		out = append(out, q.items[id])
	}
	return out
}
