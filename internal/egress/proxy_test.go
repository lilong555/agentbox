package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/config"
	"github.com/lilong555/agentbox/internal/policy"
)

func TestPublicIP(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.0.0.1", "172.16.1.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1", "240.1.1.1", "198.18.0.1", "192.0.2.1", "::1", "::ffff:127.0.0.1", "fe80::1", "fc00::1", "64:ff9b::a00:1", "2002:a00:1::"} {
		if PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("accepted %s", s)
		}
	}
	for _, s := range []string{"93.184.216.34", "1.1.1.1", "2606:4700:4700::1111"} {
		if !PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("rejected %s", s)
		}
	}
}
func TestPolicyAndDNSPinning(t *testing.T) {
	p, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err = p.Register("10.83.0.2", policy.AllowDomains([]string{"example.com"}), nil); err != nil {
		t.Fatal(err)
	}
	resolved := 0
	p.Resolver = func(ctx context.Context, h string) ([]netip.Addr, error) {
		resolved++
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	p.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "93.184.216.34:80" {
			t.Errorf("DNS was not pinned: %s", address)
		}
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			r, e := http.ReadRequest(bufio.NewReader(b))
			if e != nil {
				return
			}
			if r.Header.Get("Proxy-Authorization") != "" {
				t.Error("proxy credential forwarded")
			}
			io.WriteString(b, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		}()
		return a, nil
	}
	r := httptest.NewRequest("GET", "http://example.com/", nil)
	r.RemoteAddr = "10.83.0.2:1000"
	r.Header.Set("Proxy-Authorization", "secret")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != "ok" || resolved != 1 {
		t.Fatalf("%d %s %d", w.Code, w.Body.String(), resolved)
	}
	for _, target := range []string{"http://example.com.evil.test/", "http://127.0.0.1/", "http://example.com:1234/", "http://user:password@example.com/", "http://EXAMPLE.com/", "http://example.com./"} {
		r := httptest.NewRequest("GET", target, nil)
		r.RemoteAddr = "10.83.0.2:1000"
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Errorf("accepted %s: %d", target, w.Code)
		}
	}
	p.Resolver = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("169.254.169.254")}, nil
	}
	if _, err = p.dialPublic(context.Background(), "tcp", "example.com:443"); err == nil {
		t.Error("mixed DNS answer accepted")
	}
	p.Revoke("10.83.0.2", nil)
	w = httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Error("revoked sandbox accepted")
	}
}

func hello(t *testing.T, name string) []byte {
	t.Helper()
	a, b := net.Pipe()
	defer b.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer a.Close()
		_ = tls.Client(a, &tls.Config{ServerName: name, MinVersion: tls.VersionTLS12}).Handshake()
	}()
	_ = b.SetReadDeadline(time.Now().Add(time.Second))
	h := make([]byte, 5)
	if _, err := io.ReadFull(b, h); err != nil {
		t.Fatal(err)
	}
	n := int(binary.BigEndian.Uint16(h[3:]))
	body := make([]byte, n)
	if _, err := io.ReadFull(b, body); err != nil {
		t.Fatal(err)
	}
	b.Close()
	<-done
	return append(h, body...)
}
func TestTLSNameAndFragmentation(t *testing.T) {
	h := hello(t, "example.com")
	wire, name, err := clientHello(bufio.NewReader(bytes.NewReader(h)))
	if err != nil || name != "example.com" || !bytes.Equal(wire, h) {
		t.Fatalf("%s %v", name, err)
	}
	payload := h[5:]
	var fragments []byte
	for len(payload) > 0 {
		n := min(len(payload), 17)
		fragments = append(fragments, 22, 3, 3, byte(n>>8), byte(n))
		fragments = append(fragments, payload[:n]...)
		payload = payload[n:]
	}
	_, name, err = clientHello(bufio.NewReader(bytes.NewReader(fragments)))
	if err != nil || name != "example.com" {
		t.Fatal(name, err)
	}
	for _, bad := range [][]byte{[]byte("GET / HTTP/1.0\r\n\r\n"), h[:20], {22, 3, 3, 255, 255}, hello(t, "127.0.0.1")} {
		if _, _, err := clientHello(bufio.NewReader(bytes.NewReader(bad))); err == nil {
			t.Error("accepted invalid ClientHello")
		}
	}
}

func TestBrokerIsolation(t *testing.T) {
	t.Setenv("AGENTBOX_TEST_SECRET", "host-secret")
	p, err := New(map[string]config.Credential{"model": {URL: "https://api.example.com/v1/chat", Method: "POST", SecretEnv: "AGENTBOX_TEST_SECRET", Header: "Authorization", Prefix: "Bearer "}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// Observe an actual TLS request using a local TLS server behind a pinned dial.
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat" || r.Header.Get("Authorization") != "Bearer host-secret" || r.Header.Get("Cookie") != "" {
			t.Error("invalid broker forwarding")
		}
		io.WriteString(w, "accepted")
	}))
	defer up.Close()
	p.transport.TLSClientConfig = up.Client().Transport.(*http.Transport).TLSClientConfig
	p.Resolver = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	p.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", up.Listener.Addr().String())
	}
	if err = p.Register("10.83.0.2", policy.AllowDomains([]string{"api.example.com"}), &Grants{expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://broker.agentbox/model", strings.NewReader(`{}`))
	r.RemoteAddr = "10.83.0.2:5000"
	r.Header.Set("Authorization", "attacker")
	r.Header.Set("Cookie", "private")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != "accepted" {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, path := range []string{"/model/../other", "/model?url=https://evil.test", "/%6dodel", "/missing"} {
		r := httptest.NewRequest("POST", "http://broker.agentbox"+path, nil)
		r.RemoteAddr = "10.83.0.2:5000"
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Errorf("accepted %s", path)
		}
	}
}

func FuzzClientHello(f *testing.F) {
	f.Add([]byte{22, 3, 3, 0, 1, 0})
	f.Fuzz(func(t *testing.T, b []byte) { _, _, _ = clientHello(bufio.NewReader(bytes.NewReader(b))) })
}
