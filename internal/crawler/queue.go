package crawler

import (
	"context"
	"sync"
)

// urlQueue is an unbounded FIFO work queue. Producers never block on a full
// channel, which prevents workers from deadlocking when they discover more
// assets while the asset queue is saturated.
type urlQueue struct {
	mu     sync.Mutex
	items  []string
	notify chan struct{}
	done   chan struct{}
	closed bool
}

func newURLQueue() *urlQueue {
	return &urlQueue{
		notify: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
}

func (q *urlQueue) push(u string) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	q.items = append(q.items, u)
	q.mu.Unlock()
	q.wake()
	return true
}

func (q *urlQueue) wake() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *urlQueue) pop(ctx context.Context) (string, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			u := q.items[0]
			q.items[0] = ""
			q.items = q.items[1:]
			more := len(q.items) > 0
			q.mu.Unlock()
			if more {
				q.wake()
			}
			return u, true
		}
		if q.closed {
			q.mu.Unlock()
			return "", false
		}
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", false
		case <-q.done:
			// Loop once more to drain any items queued before close, or
			// exit when the queue is empty and closed.
		case <-q.notify:
		}
	}
}

func (q *urlQueue) close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	close(q.done)
	q.mu.Unlock()
	q.wake()
}
