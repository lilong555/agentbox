package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/config"
	"github.com/lilong555/agentbox/internal/protocol"
	"github.com/lilong555/agentbox/internal/runtime"
)

func admissionFixture(t *testing.T) *Manager {
	t.Helper()
	c := config.Defaults()
	c.StateDir = t.TempDir()
	c.MaxSandboxes = 8
	return &Manager{
		lifetime: context.Background(), cfg: c, runtime: &runtime.Runtime{Config: c},
		createGate: make(chan struct{}, 2), pending: make(map[*reservation]struct{}), boxes: map[string]*entry{},
	}
}

func TestConcurrentBudgetReservation(t *testing.T) {
	for _, tt := range []struct {
		name   string
		budget protocol.Limits
		accept int
	}{
		{"memory_bytes", protocol.Limits{MemoryBytes: 1536 << 20}, 3},
		{"cpu_millis", protocol.Limits{CPUMillis: 4500}, 4},
		{"pids", protocol.Limits{Pids: 512}, 2},
		{"max_sandboxes", protocol.Limits{}, 8},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := admissionFixture(t)
			m.cfg.MaxReserved = tt.budget
			const requests = 64
			start := make(chan struct{})
			results := make(chan *reservation, requests)
			var group sync.WaitGroup
			for range requests {
				group.Add(1)
				go func() {
					defer group.Done()
					<-start
					r, err := m.reserve(context.Background(), m.cfg.Limits)
					if err == nil {
						results <- r
						return
					}
					if !errors.Is(err, ErrCapacity) || !strings.Contains(err.Error(), tt.name) {
						t.Errorf("reject: %v", err)
					}
				}()
			}
			close(start)
			group.Wait()
			close(results)
			c := m.Capacity()
			if c.Slots != tt.accept || c.Pending != tt.accept || len(results) != tt.accept || int(c.Rejected) != requests-tt.accept || c.Reserved.MemoryBytes != int64(tt.accept)*m.cfg.Limits.MemoryBytes {
				t.Fatal(c)
			}
			for r := range results {
				m.releasePending(r)
			}
			if c := m.Capacity(); c.Slots != 0 || c.Reserved != (protocol.Limits{}) {
				t.Fatal(c)
			}
		})
	}
}

func TestQueuedCancellationReleasesBudget(t *testing.T) {
	m := admissionFixture(t)
	m.cfg.MaxReserved = m.cfg.Limits
	m.createGate <- struct{}{}
	m.createGate <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.Create(ctx, protocol.Create{})
		done <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for m.Capacity().Pending != 1 {
		if time.Now().After(deadline) {
			t.Fatal("request did not reserve")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := m.Create(context.Background(), protocol.Create{}); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued request stuck")
	}
	if c := m.Capacity(); c.Slots != 0 || c.Pending != 0 || c.Rejected != 1 {
		t.Fatal(c)
	}
	if len(m.List()) != 0 {
		t.Fatal("queued request became visible")
	}
}

func TestPruneBeforeConcurrentPublication(t *testing.T) {
	m := admissionFixture(t)
	for i := range 256 {
		id := fmt.Sprintf("%016x", i)
		state := "stopped"
		if i < 2 {
			state = "cleanup_failed"
		}
		box := protocol.Sandbox{ID: id, State: state, CreatedAt: time.Unix(int64(i), 0), Limits: m.cfg.Limits}
		m.boxes[id] = &entry{view: box}
		if err := os.MkdirAll(m.runtime.Dir(id), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var group sync.WaitGroup
	for range 6 {
		if _, err := m.reserve(context.Background(), m.cfg.Limits); err != nil {
			t.Fatal(err)
		}
		group.Add(1)
		go func() {
			defer group.Done()
			if err := m.pruneHistory(); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if len(m.List()) != 250 || m.Capacity().Slots != 8 {
		t.Fatal(len(m.List()), m.Capacity())
	}
	for i := range 256 {
		id := fmt.Sprintf("%016x", i)
		_, err := os.Stat(m.runtime.Dir(id))
		want := i < 2 || i >= 8
		if (m.boxes[id] != nil) != want || (err == nil) != want {
			t.Fatalf("unexpected pruning of %d: %v", i, err)
		}
	}
}
