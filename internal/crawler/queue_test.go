package crawler

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestURLQueueUnboundedAndClose(t *testing.T) {
	q := newURLQueue()
	const n = 10000
	for range n {
		if !q.push("item") {
			t.Fatal("push failed on open queue")
		}
	}
	var wg sync.WaitGroup
	got := make(chan struct{}, n)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				u, ok := q.pop(context.Background())
				if !ok {
					return
				}
				if u != "item" {
					t.Errorf("unexpected item %q", u)
				}
				got <- struct{}{}
			}
		}()
	}
	deadline := time.After(5 * time.Second)
	for range n {
		select {
		case <-got:
		case <-deadline:
			t.Fatal("timed out draining queue")
		}
	}
	q.close()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("workers did not exit after close")
	}
	if q.push("late") {
		t.Fatal("push after close should fail")
	}
}
