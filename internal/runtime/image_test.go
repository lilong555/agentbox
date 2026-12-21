package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestImageLocks(t *testing.T) {
	var locks imageLocks
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := locks.Lock(ctx, "ref:cold"); err != nil {
		t.Fatal(err)
	}
	wait, stop := context.WithTimeout(ctx, 10*time.Millisecond)
	defer stop()
	if err := locks.Lock(wait, "ref:cold"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := locks.Lock(ctx, "ref:cached"); err != nil {
		t.Fatal(err)
	}
	locks.Unlock("ref:cached")
	var active atomic.Int32
	var group sync.WaitGroup
	for range 20 {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := locks.Lock(ctx, "ref:cold"); err != nil {
				t.Error(err)
				return
			}
			defer locks.Unlock("ref:cold")
			if active.Add(1) != 1 {
				t.Error("concurrent image preparations")
			}
			time.Sleep(time.Millisecond)
			active.Add(-1)
		}()
	}
	locks.Unlock("ref:cold")
	group.Wait()
	locks.held.Range(func(k, v any) bool { t.Errorf("key retained: %v", k); return true })
}
