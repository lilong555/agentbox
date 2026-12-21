package egress

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
)

func TestGrantLifetimeAndIPReuse(t *testing.T) {
	p, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.brokers["test"] = broker{}
	expires := time.Now().Add(time.Minute)
	route := protocol.CredentialRoute{Name: "test", MaxCalls: 7}
	for _, invalid := range [][]protocol.CredentialRoute{{route, route}, {{Name: "other", MaxCalls: 1}}, {{Name: "test"}}} {
		if _, err = p.NewGrants(invalid, expires); err == nil {
			t.Fatal("invalid grant accepted", invalid)
		}
	}
	expired, _ := p.NewGrants(nil, time.Now().Add(-time.Second))
	empty, _ := p.NewGrants([]protocol.CredentialRoute{}, expires)
	grants, err := p.NewGrants([]protocol.CredentialRoute{route}, expires)
	if err != nil || expired.take("test") || empty.take("test") || grants.take("other") {
		t.Fatal("invalid grant scope", err)
	}
	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if grants.take("test") {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 7 {
		t.Fatal("budget", ok.Load())
	}
	const ip = "10.83.0.2"
	for _, grant := range []*Grants{grants, empty} {
		if err := p.Register(ip, policy.Spec{Mode: policy.Public}, grant); err != nil {
			t.Fatal(err)
		}
	}
	p.Revoke(ip, grants)
	if p.sources[ip] == nil || p.sources[ip].grants != empty {
		t.Fatal("stale cleanup affected new owner")
	}
}
