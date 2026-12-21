package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/policy"
)

func register(t *testing.T, p *Proxy, ip string, s policy.Spec) {
	t.Helper()
	if err := p.Register(ip, s, nil); err != nil {
		t.Fatal(err)
	}
}
func request(p *Proxy, ip, target string) int {
	r := httptest.NewRequest("GET", target, nil)
	r.RemoteAddr = ip + ":1234"
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w.Code
}

func TestPerSandboxPoliciesAndConnectionPools(t *testing.T) {
	p, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer up.Close()
	var dials, lookups atomic.Int64
	p.Resolver = func(context.Context, string) ([]netip.Addr, error) {
		lookups.Add(1)
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	p.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp", up.Listener.Addr().String())
	}
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Public})
	register(t, p, "10.83.0.3", policy.Spec{Mode: policy.Disabled})
	register(t, p, "10.83.0.4", policy.AllowDomains([]string{"*.example.com"}))
	register(t, p, "10.83.0.5", policy.Spec{Mode: policy.Denylist, Egress: []policy.Rule{{Action: "deny", Target: "*.example.com"}}})
	for _, test := range []struct {
		ip, target string
		want       int
	}{
		{"10.83.0.2", "http://any.example.net/", 200},
		{"10.83.0.2", "http://any.example.net/", 200},
		{"10.83.0.3", "http://any.example.net/", 403},
		{"10.83.0.4", "http://api.example.com/", 200},
		{"10.83.0.4", "http://example.com/", 403},
		{"10.83.0.5", "http://api.example.com/", 403},
		{"10.83.0.5", "http://any.example.net/", 200},
		{"10.83.0.6", "http://any.example.net/", 403},
	} {
		if got := request(p, test.ip, test.target); got != test.want {
			t.Fatalf("%+v: %d", test, got)
		}
	}
	if dials.Load() != 3 || lookups.Load() != 3 {
		t.Fatalf("separate pools must reuse only within their sandbox: dials %d, DNS %d", dials.Load(), lookups.Load())
	}
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Disabled})
	if got := request(p, "10.83.0.2", "http://any.example.net/"); got != 403 {
		t.Fatal(got)
	}
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Public})
	if got := request(p, "10.83.0.2", "http://any.example.net/"); got != 200 {
		t.Fatal(got)
	}
	if dials.Load() != 4 {
		t.Fatal("policy replacement retained old pool")
	}
	p.Revoke("10.83.0.2", nil)
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Allowlist})
	if got := request(p, "10.83.0.2", "http://any.example.net/"); got != 403 {
		t.Fatal("IP reuse inherited old policy")
	}
	if err = p.Register("10.83.0.5", policy.Spec{Mode: "typo"}, nil); err == nil {
		t.Fatal("invalid replacement accepted")
	}
	if got := request(p, "10.83.0.5", "http://api.example.com/"); got != 403 {
		t.Fatal("invalid update replaced existing policy")
	}
}

func TestSensitiveDNSInEveryConnectedMode(t *testing.T) {
	for _, mode := range []policy.Mode{policy.Public, policy.Allowlist, policy.Denylist} {
		t.Run(string(mode), func(t *testing.T) {
			p, _ := New(nil)
			defer p.Close()
			spec := policy.Spec{Mode: mode}
			if mode == policy.Allowlist {
				spec = policy.AllowDomains([]string{"metadata.example.com"})
			}
			register(t, p, "10.83.0.2", spec)
			p.Dial = func(context.Context, string, string) (net.Conn, error) {
				t.Error("sensitive address reached dial")
				return nil, ErrPolicy
			}
			for _, ip := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "168.63.129.16", "100.100.100.200", "::ffff:127.0.0.1", "fe80::1", "fd00::1"} {
				p.Resolver = func(context.Context, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr(ip)}, nil
				}
				if got := request(p, "10.83.0.2", "http://metadata.example.com/"); got != 403 {
					t.Fatalf("%s: %d", ip, got)
				}
			}
		})
	}
}

func TestUpdateCancelsHTTPStream(t *testing.T) {
	p, _ := New(nil)
	defer p.Close()
	started := make(chan struct{})
	cancelled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(cancelled)
	}))
	defer up.Close()
	p.Resolver = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	p.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", up.Listener.Addr().String())
	}
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Public})
	done := make(chan struct{})
	go func() { request(p, "10.83.0.2", "http://stream.example.com/"); close(done) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("upstream not started")
	}
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Disabled})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old HTTP stream survived update")
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("upstream socket leaked")
	}
}

func TestUpdateClosesLiveCONNECT(t *testing.T) {
	p, _ := New(nil)
	defer p.Close()
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer up.Close()
	p.Resolver = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	p.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", up.Listener.Addr().String())
	}
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Public})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.RemoteAddr = "10.83.0.2:1234"; p.ServeHTTP(w, r) }))
	defer server.Close()
	c, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprint(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	r := bufio.NewReader(c)
	status, err := r.ReadString('\n')
	if err != nil || status != "HTTP/1.1 200 Connection Established\r\n" {
		t.Fatal(status, err)
	}
	if _, err = r.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	// Fixture certificate has a different hostname; policy SNI remains explicit.
	tlsConn := tls.Client(c, &tls.Config{ServerName: "example.com", InsecureSkipVerify: true})
	if err = tlsConn.Handshake(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(tlsConn, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	response, err := http.ReadResponse(bufio.NewReader(tlsConn), nil)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Disabled})
	_ = tlsConn.SetReadDeadline(time.Now().Add(time.Second))
	_, err = tlsConn.Read(make([]byte, 1))
	if err == nil {
		t.Fatal("CONNECT survived update")
	}
	if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("CONNECT was not actively closed")
	}
}

func TestConcurrentPolicyUpdates(t *testing.T) {
	p, _ := New(nil)
	defer p.Close()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = p.Register("10.83.0.2", policy.Spec{Mode: policy.Disabled}, nil)
				request(p, "10.83.0.2", "http://example.com/")
				p.Revoke("10.83.0.2", nil)
			}
		}()
	}
	wg.Wait()
}

func TestUpdateCancelsPendingDNS(t *testing.T) {
	p, _ := New(nil)
	defer p.Close()
	started := make(chan struct{})
	cancelled := make(chan struct{})
	p.Resolver = func(ctx context.Context, _ string) ([]netip.Addr, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Public})
	done := make(chan struct{})
	go func() { request(p, "10.83.0.2", "http://slow.example.com/"); close(done) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("DNS did not start")
	}
	register(t, p, "10.83.0.2", policy.Spec{Mode: policy.Disabled})
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("pending DNS survived revocation")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old request survived revocation")
	}
}
