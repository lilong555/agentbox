package manager

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/config"
	"github.com/lilong555/agentbox/internal/egress"
	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
	"github.com/lilong555/agentbox/internal/runtime"
)

func TestIndependentControlDuringCreate(t *testing.T) {
	cfg := config.Defaults()
	cfg.MaxSandboxes = 2
	cfg.StateDir = t.TempDir()
	proxy, err := egress.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	rt := &runtime.Runtime{Config: cfg}
	running := &entry{Sandbox: protocol.Sandbox{ID: "0123456789abcdef", State: "running", IP: "10.83.0.2",
		NetworkPolicy: policy.Spec{Mode: policy.Public}, CredentialRoutes: []protocol.CredentialRoute{}}, Transport: &http.Transport{}}
	running.grants, _ = proxy.NewGrants(running.CredentialRoutes, time.Now().Add(time.Hour))
	pending := &entry{Sandbox: protocol.Sandbox{ID: "fedcba9876543210", State: "creating"}}
	if err := os.MkdirAll(rt.Dir(running.ID), 0700); err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: cfg, proxy: proxy, runtime: rt, boxes: map[string]*entry{running.ID: running, pending.ID: pending},
		lifetime: context.Background(), createGate: make(chan struct{}, 1), pending: make(map[*reservation]struct{})}
	m.publish(running)
	m.publish(pending)
	pending.op.Lock()
	defer pending.op.Unlock()
	m.createGate <- struct{}{}
	if _, err := m.reserve(context.Background(), cfg.Limits); !errors.Is(err, ErrCapacity) {
		t.Fatal("creating sandbox lost its reservation")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = m.Create(ctx, protocol.Create{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 100 {
				if len(m.List()) != 2 {
					t.Error("incomplete list")
				}
				if _, err := m.Transport(running.ID); err != nil {
					t.Error(err)
				}
				if _, err := m.Get(pending.ID); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	for range 5 {
		spec := policy.AllowDomains([]string{"example.com"})
		box, err := m.SetNetworkPolicy(running.ID, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Egress[0].Target = "changed.example.com"
		box.NetworkPolicy.Egress[0].Target = "changed.example.com"
		view, _ := m.Get(running.ID)
		if view.NetworkPolicy.Egress[0].Target != "example.com" || view.CredentialRoutes == nil {
			t.Fatal("mutable or incomplete published state")
		}
	}
	readers.Wait()
	for _, state := range []string{"stopping", "cleanup_failed"} {
		pending.State = state
		m.publish(pending)
		if _, err := m.reserve(context.Background(), cfg.Limits); !errors.Is(err, ErrCapacity) {
			t.Fatalf("capacity released during %s", state)
		}
	}
	pending.State = "stopped"
	m.publish(pending)
	r, err := m.reserve(context.Background(), cfg.Limits)
	if err != nil {
		t.Fatal(err)
	}
	m.releasePending(r)
}
