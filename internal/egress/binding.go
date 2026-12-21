package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
)

var ErrInvalidGrant = errors.New("invalid or duplicate credential route")

// Grants is allocated once per sandbox. A policy swap keeps its budget and
// ownership token, even when the IP is later recycled for another sandbox.
type Grants struct {
	expires   time.Time
	remaining map[string]*atomic.Int64
	revoked   atomic.Bool
}

func (p *Proxy) NewGrants(routes []protocol.CredentialRoute, expires time.Time) (*Grants, error) {
	g := &Grants{expires: expires}
	if routes == nil {
		return g, nil
	}
	g.remaining = make(map[string]*atomic.Int64, len(routes))
	for _, r := range routes {
		_, known := p.brokers[r.Name]
		if !known || r.MaxCalls < 1 || g.remaining[r.Name] != nil {
			return nil, fmt.Errorf("%w %q", ErrInvalidGrant, r.Name)
		}
		calls := new(atomic.Int64)
		calls.Store(r.MaxCalls)
		g.remaining[r.Name] = calls
	}
	return g, nil
}

func (g *Grants) RevokeCredentials() { g.revoked.Store(true) }

func (g *Grants) take(route string) bool {
	if g.revoked.Load() || !time.Now().Before(g.expires) {
		return false
	}
	if g.remaining == nil {
		return true
	}
	calls := g.remaining[route]
	if calls == nil {
		return false
	}
	for n := calls.Load(); n > 0; n = calls.Load() {
		if calls.CompareAndSwap(n, n-1) {
			return true
		}
	}
	return false
}

// binding owns one sandbox policy generation, its connections and its HTTP
// pool. Replacing a binding revokes in-flight work as well as pooled connections.
type binding struct {
	grants      *Grants
	spec        policy.Spec
	ctx         context.Context
	cancel      context.CancelFunc
	transport   *http.Transport
	mu          sync.Mutex
	closed      bool
	connections map[*trackedConn]struct{}
}

type trackedConn struct {
	net.Conn
	owner *binding
	once  sync.Once
}

func (c *trackedConn) Close() error {
	var err error
	c.once.Do(func() { err = c.Conn.Close(); c.owner.mu.Lock(); delete(c.owner.connections, c); c.owner.mu.Unlock() })
	return err
}

func (b *binding) track(c net.Conn) (net.Conn, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		c.Close()
		return nil, ErrPolicy
	}
	t := &trackedConn{Conn: c, owner: b}
	b.connections[t] = struct{}{}
	b.mu.Unlock()
	return t, nil
}

func (b *binding) close() {
	b.mu.Lock()
	b.closed = true
	conns := make([]*trackedConn, 0, len(b.connections))
	for c := range b.connections {
		conns = append(conns, c)
	}
	b.mu.Unlock()
	b.cancel()
	for _, c := range conns {
		_ = c.Close()
	}
	b.transport.CloseIdleConnections()
}

// Register atomically installs a validated policy and retires the old generation.
func (p *Proxy) Register(ip string, spec policy.Spec, grants *Grants) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &binding{grants: grants, spec: spec.Clone(), ctx: ctx, cancel: cancel, connections: map[*trackedConn]struct{}{}}
	b.transport = p.transport.Clone()
	b.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		// net/http can detach dialing from a request's cancellation. Bind it to
		// this policy generation explicitly, including DNS work still in progress.
		ctx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(b.ctx, cancel)
		defer func() { stop(); cancel() }()
		if b.ctx.Err() != nil {
			return nil, ErrPolicy
		}
		c, err := p.dialPublic(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return b.track(c)
	}
	p.mu.Lock()
	old := p.sources[ip]
	p.sources[ip] = b
	p.mu.Unlock()
	if old != nil {
		old.close()
	}
	return nil
}

func (p *Proxy) Revoke(ip string, grants *Grants) {
	p.mu.Lock()
	old := p.sources[ip]
	if old == nil || old.grants != grants {
		p.mu.Unlock()
		return
	}
	delete(p.sources, ip)
	p.mu.Unlock()
	old.close()
}

func (p *Proxy) Close() {
	p.mu.Lock()
	all := p.sources
	p.sources = map[string]*binding{}
	p.mu.Unlock()
	for _, b := range all {
		b.close()
	}
	p.transport.CloseIdleConnections()
}
