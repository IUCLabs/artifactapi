package server

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestStartLoopsRunsEachConcurrently(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	const n = 3
	started := make(chan int, n)
	loops := make([]func(context.Context), n)
	for i := range loops {
		loops[i] = func(ctx context.Context) {
			started <- i
			<-ctx.Done()
		}
	}
	var wg sync.WaitGroup
	startLoops(ctx, &wg, loops...)

	seen := map[int]bool{}
	for range n {
		select {
		case i := <-started:
			seen[i] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of %d blocking loops started", len(seen), n)
		}
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("wait returned before ctx was canceled")
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loops did not stop after cancel")
	}
}
