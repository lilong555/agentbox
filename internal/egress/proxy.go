package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lilong555/agentbox/internal/config"
)

var domainRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)
var routeRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
var ErrPolicy = errors.New("egress policy denied")
var blocked = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2001::/32"),
}

func PublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

type broker struct {
	cfg    config.Credential
	secret string
	target *url.URL
}
type Proxy struct {
	allowed   map[string]bool
	brokers   map[string]broker
	mu        sync.RWMutex
	sources   map[string]bool
	transport *http.Transport
	sem       chan struct{}
	Allowed   atomic.Uint64
	Denied    atomic.Uint64
	// Resolver and Dial are injectable for deterministic network policy tests.
	Resolver func(context.Context, string) ([]netip.Addr, error)
	Dial     func(context.Context, string, string) (net.Conn, error)
}

func New(domains []string, credentials map[string]config.Credential) (*Proxy, error) {
	p := &Proxy{allowed: map[string]bool{}, brokers: map[string]broker{}, sources: map[string]bool{}, sem: make(chan struct{}, 128)}
	for _, d := range domains {
		if d != strings.ToLower(d) || len(d) > 253 || !domainRE.MatchString(d) || net.ParseIP(d) != nil {
			return nil, fmt.Errorf("invalid exact allowlist domain: %q", d)
		}
		p.allowed[d] = true
	}
	for name, c := range credentials {
		u, err := url.Parse(c.URL)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || !p.allowed[u.Hostname()] || u.Port() != "" && u.Port() != "443" || !routeRE.MatchString(name) {
			return nil, fmt.Errorf("invalid credential route %q", name)
		}
		if c.Method != "GET" && c.Method != "POST" {
			return nil, fmt.Errorf("credential route requires GET or POST")
		}
		if c.Header == "" {
			c.Header = "Authorization"
		}
		if c.Header != "Authorization" && c.Header != "X-Api-Key" {
			return nil, fmt.Errorf("unsupported credential header")
		}
		secret := os.Getenv(c.SecretEnv)
		if secret == "" || strings.ContainsAny(secret+c.Prefix, "\r\n") {
			return nil, fmt.Errorf("missing or invalid secret for route %s", name)
		}
		p.brokers[name] = broker{cfg: c, secret: secret, target: u}
	}
	p.Resolver = func(ctx context.Context, h string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
	}
	d := &net.Dialer{Timeout: 5 * time.Second}
	p.Dial = d.DialContext
	p.transport = &http.Transport{Proxy: nil, DialContext: p.dialPublic, MaxIdleConns: 32, MaxIdleConnsPerHost: 4, MaxConnsPerHost: 32, IdleConnTimeout: 30 * time.Second, ResponseHeaderTimeout: 20 * time.Second, TLSHandshakeTimeout: 10 * time.Second, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: false}
	return p, nil
}

func (p *Proxy) Register(ip string) { p.mu.Lock(); p.sources[ip] = true; p.mu.Unlock() }
func (p *Proxy) Revoke(ip string)   { p.mu.Lock(); delete(p.sources, ip); p.mu.Unlock() }
func (p *Proxy) Close()             { p.transport.CloseIdleConnections() }
func (p *Proxy) deny(w http.ResponseWriter, code int) {
	p.Denied.Add(1)
	http.Error(w, "egress policy denied", code)
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	p.mu.RLock()
	known := p.sources[ip]
	p.mu.RUnlock()
	if err != nil || !known {
		p.deny(w, 403)
		return
	}
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	default:
		http.Error(w, "proxy capacity reached", 503)
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	if r.URL.Scheme != "http" || r.URL.User != nil || r.URL.Fragment != "" || r.Header.Get("Upgrade") != "" {
		p.deny(w, 403)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	if r.URL.Host == "broker.agentbox" {
		p.broker(w, r)
		return
	}
	host := r.URL.Hostname()
	if !p.allowed[host] || r.URL.Port() != "" && r.URL.Port() != "80" {
		p.deny(w, 403)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Host = out.URL.Host
	stripHop(out.Header)
	p.forward(w, out)
}

func stripHop(h http.Header) {
	for _, v := range h.Values("Connection") {
		for _, k := range strings.Split(v, ",") {
			h.Del(strings.TrimSpace(k))
		}
	}
	for _, k := range []string{"Connection", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}

func (p *Proxy) broker(w http.ResponseWriter, r *http.Request) {
	b, ok := p.brokers[strings.TrimPrefix(r.URL.Path, "/")]
	if !ok || r.URL.RawQuery != "" || r.URL.RawPath != "" || r.Method != b.cfg.Method {
		p.deny(w, 403)
		return
	}
	out, err := http.NewRequestWithContext(r.Context(), b.cfg.Method, b.target.String(), r.Body)
	if err != nil {
		p.deny(w, 400)
		return
	}
	for _, h := range []string{"Content-Type", "Accept"} {
		if v := r.Header.Get(h); v != "" {
			out.Header.Set(h, v)
		}
	}
	out.Header.Set(b.cfg.Header, b.cfg.Prefix+b.secret)
	out.ContentLength = r.ContentLength
	p.forward(w, out)
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	r = r.WithContext(ctx)
	resp, err := p.transport.RoundTrip(r)
	if err != nil {
		status := 502
		if errors.Is(err, ErrPolicy) {
			status = 403
		}
		p.deny(w, status)
		return
	}
	defer resp.Body.Close()
	stripHop(resp.Header)
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	p.Allowed.Add(1)
	w.WriteHeader(resp.StatusCode)
	// A bounded copy buffer and per-write deadline keep slow clients from pinning resources.
	buf := make([]byte, 32<<10)
	rc := http.NewResponseController(w)
	for {
		n, e := resp.Body.Read(buf)
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err = w.Write(buf[:n]); err != nil {
				return
			}
			_ = rc.Flush()
		}
		if e != nil {
			return
		}
	}
}

func (p *Proxy) addresses(ctx context.Context, host string) ([]netip.Addr, error) {
	if net.ParseIP(host) != nil || !domainRE.MatchString(host) {
		return nil, errors.New("domain required")
	}
	ips, err := p.Resolver(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, errors.New("DNS resolution failed")
	}
	for _, ip := range ips {
		if !PublicIP(ip) {
			return nil, ErrPolicy
		}
	}
	return ips, nil
}

func (p *Proxy) dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "80" && port != "443" {
		return nil, errors.New("invalid upstream")
	}
	if !p.allowed[host] {
		return nil, errors.New("domain denied")
	}
	ips, err := p.addresses(ctx, host)
	if err != nil {
		return nil, err
	}
	var last error
	for _, ip := range ips {
		var c net.Conn
		c, last = p.Dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if last == nil {
			return c, nil
		}
	}
	return nil, last
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || port != "443" || !p.allowed[host] || r.URL.Host != r.Host {
		p.deny(w, 403)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	ips, err := p.addresses(ctx, host)
	cancel()
	if err != nil {
		p.deny(w, 403)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unavailable", 500)
		return
	}
	client, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if rw.Flush() != nil {
		return
	}
	hello, sni, err := clientHello(rw.Reader)
	if err != nil || sni != host {
		p.Denied.Add(1)
		return
	}
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var upstream net.Conn
	for _, ip := range ips {
		upstream, err = p.Dial(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			break
		}
	}
	if err != nil {
		p.Denied.Add(1)
		return
	}
	defer upstream.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Minute))
	_ = upstream.SetDeadline(time.Now().Add(5 * time.Minute))
	if _, err = upstream.Write(hello); err != nil {
		return
	}
	p.Allowed.Add(1)
	done := make(chan struct{})
	go func() { _, _ = io.Copy(upstream, rw); _ = upstream.Close(); _ = client.Close(); close(done) }()
	_, _ = io.Copy(client, upstream)
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

// clientHello validates the TLS server name before any bytes reach the remote host.
// Fragmented handshake records are accepted up to 64 KiB. ECH is rejected because
// it hides the origin name required by the policy.
func clientHello(r *bufio.Reader) (wire []byte, sni string, err error) {
	var handshake []byte
	for len(wire) < 64<<10 {
		h := make([]byte, 5)
		if _, err = io.ReadFull(r, h); err != nil {
			return
		}
		if h[0] != 22 || h[1] != 3 {
			return nil, "", errors.New("TLS handshake required")
		}
		n := int(h[3])<<8 | int(h[4])
		if n == 0 || n > 16384 || len(wire)+5+n > 64<<10 {
			return nil, "", errors.New("invalid TLS record")
		}
		body := make([]byte, n)
		if _, err = io.ReadFull(r, body); err != nil {
			return
		}
		wire = append(wire, h...)
		wire = append(wire, body...)
		handshake = append(handshake, body...)
		if len(handshake) < 4 {
			continue
		}
		size := int(handshake[1])<<16 | int(handshake[2])<<8 | int(handshake[3])
		if handshake[0] != 1 || size > 60<<10 {
			return nil, "", errors.New("invalid ClientHello")
		}
		if len(handshake) < size+4 {
			continue
		}
		sni, err = parseHello(handshake[4 : 4+size])
		return
	}
	return nil, "", errors.New("ClientHello too large")
}

func parseHello(b []byte) (string, error) {
	bad := errors.New("invalid TLS server name")
	if len(b) < 35 {
		return "", bad
	}
	i := 34
	if i+1+int(b[i]) > len(b) {
		return "", bad
	}
	i += 1 + int(b[i])
	if i+2 > len(b) {
		return "", bad
	}
	n := int(b[i])<<8 | int(b[i+1])
	i += 2 + n
	if i >= len(b) {
		return "", bad
	}
	i += 1 + int(b[i])
	if i+2 > len(b) {
		return "", bad
	}
	n = int(b[i])<<8 | int(b[i+1])
	i += 2
	if i+n != len(b) {
		return "", bad
	}
	name := ""
	for i < len(b) {
		if i+4 > len(b) {
			return "", bad
		}
		typ := int(b[i])<<8 | int(b[i+1])
		n = int(b[i+2])<<8 | int(b[i+3])
		i += 4
		if i+n > len(b) {
			return "", bad
		}
		e := b[i : i+n]
		i += n
		if typ == 0xfe0d {
			return "", errors.New("ECH hides server name")
		}
		if typ == 0 {
			if name != "" || len(e) < 5 || int(e[0])<<8|int(e[1]) != len(e)-2 || e[2] != 0 || int(e[3])<<8|int(e[4]) != len(e)-5 {
				return "", bad
			}
			name = string(e[5:])
			if !domainRE.MatchString(name) {
				return "", bad
			}
		}
	}
	if name == "" {
		return "", bad
	}
	return name, nil
}
