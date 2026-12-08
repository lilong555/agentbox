package egress

import (
	"context"
	"net"
	"net/http"
	"sync"

	"github.com/lilong555/agentbox/internal/policy"
)

// binding owns one sandbox policy generation, its connections and its HTTP
// pool. Replacing a binding revokes in-flight work as well as pooled connections.
type binding struct {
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
func (p *Proxy) Register(ip string, spec policy.Spec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &binding{spec: spec.Clone(), ctx: ctx, cancel: cancel, connections: map[*trackedConn]struct{}{}}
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

func (p *Proxy) Revoke(ip string) {
	p.mu.Lock()
	old := p.sources[ip]
	delete(p.sources, ip)
	p.mu.Unlock()
	if old != nil {
		old.close()
	}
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
