package manager

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/distribution/reference"
	"github.com/lilong555/agentbox/internal/cgroup"
	"github.com/lilong555/agentbox/internal/config"
	"github.com/lilong555/agentbox/internal/egress"
	"github.com/lilong555/agentbox/internal/network"
	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
	"github.com/lilong555/agentbox/internal/runtime"
	"golang.org/x/sys/unix"
)

type entry struct {
	protocol.Sandbox
	Transport  *http.Transport    `json:"-"`
	LastStats  cgroup.Stats       `json:"last_host_stats"`
	Failures   int                `json:"-"`
	Exited     <-chan struct{}    `json:"-"`
	WaitCancel context.CancelFunc `json:"-"`
}
type Manager struct {
	mu      sync.Mutex
	cfg     config.Config
	runtime *runtime.Runtime
	network network.Network
	cgroup  cgroup.Manager
	proxy   *egress.Proxy
	boxes   map[string]*entry
	lock    *os.File
	closed  bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func New(ctx context.Context, c config.Config, p *egress.Proxy) (m *Manager, err error) {
	if err = c.Validate(); err != nil {
		return nil, err
	}
	if os.Geteuid() != 0 {
		return nil, errors.New("daemon requires root for namespaces and cgroups")
	}
	if err = os.MkdirAll(filepath.Join(c.StateDir, "sandboxes"), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(c.StateDir, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("daemon already running: %w", err)
	}
	rt, err := runtime.New(ctx, c)
	if err != nil {
		f.Close()
		return nil, err
	}
	m = &Manager{cfg: c, runtime: rt, network: network.Network{Bin: c.CNIBin, State: c.StateDir, Subnet: c.Subnet, Port: c.ProxyPort}, cgroup: cgroup.Manager{Root: c.CgroupRoot}, proxy: p, boxes: map[string]*entry{}, lock: f, done: make(chan struct{})}
	defer func() {
		if err != nil {
			f.Close()
			rt.Close()
		}
	}()
	if err = m.cgroup.Prepare(); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(filepath.Join(c.StateDir, "sandboxes"))
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if !file.IsDir() || !network.ValidID(file.Name()) {
			continue
		}
		b, e := os.ReadFile(filepath.Join(m.runtime.Dir(file.Name()), "state.json"))
		box := &entry{Sandbox: protocol.Sandbox{ID: file.Name(), State: "creating"}}
		if e == nil {
			if e = json.Unmarshal(b, box); e != nil {
				return nil, fmt.Errorf("state %s: %w", file.Name(), e)
			}
			if box.ID != file.Name() {
				return nil, errors.New("state id mismatch")
			}
		} else if !os.IsNotExist(e) {
			return nil, e
		}
		m.boxes[box.ID] = box
		if box.RuntimeBackend == "" {
			box.RuntimeBackend = "runsc"
		}
		if box.State != "stopped" && box.State != "oom_killed" {
			if box.RuntimeBackend != c.RuntimeBackend {
				return nil, fmt.Errorf("sandbox %s uses %s; start with its original backend to reclaim resources", box.ID, box.RuntimeBackend)
			}
			if err = m.stopLocked(box, "recovered"); err != nil {
				return nil, err
			}
		}
	}
	watchCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	go m.watch(watchCtx)
	return m, nil
}

func (m *Manager) save(e *entry) error {
	b, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	dir := m.runtime.Dir(e.ID)
	f, err := os.OpenFile(filepath.Join(dir, "state.tmp"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	if err = os.Rename(filepath.Join(dir, "state.tmp"), filepath.Join(dir, "state.json")); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (m *Manager) Create(ctx context.Context, req protocol.Create) (out protocol.Sandbox, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return out, errors.New("daemon shutting down")
	}
	image := req.Image
	if m.cfg.RuntimeBackend == "runsc" && image != "" {
		return out, errors.New("image selection requires the containerd backend")
	}
	if m.cfg.RuntimeBackend == "containerd" && image == "" {
		image = m.cfg.Image
	}
	if image != "" {
		parsed, parseErr := reference.ParseDockerRef(image)
		if parseErr != nil {
			return out, fmt.Errorf("invalid OCI image reference: %w", parseErr)
		}
		image = parsed.String()
	}
	networkPolicy := m.cfg.DefaultPolicy()
	if req.NetworkPolicy != nil {
		networkPolicy = req.NetworkPolicy.Clone()
	}
	if err = networkPolicy.Validate(); err != nil {
		return out, err
	}
	active := 0
	for _, e := range m.boxes {
		if e.State == "running" || e.State == "creating" || e.State == "cleanup_failed" {
			active++
		}
	}
	if active >= m.cfg.MaxSandboxes {
		return out, errors.New("sandbox capacity reached")
	}
	// Terminal records are bounded; live and failed-cleanup sandboxes are retained.
	if len(m.boxes) >= 256 {
		var completed []*entry
		for _, box := range m.boxes {
			if box.State == "stopped" || box.State == "oom_killed" {
				completed = append(completed, box)
			}
		}
		sort.Slice(completed, func(i, j int) bool { return completed[i].CreatedAt.Before(completed[j].CreatedAt) })
		for _, box := range completed {
			if len(m.boxes) < 256 {
				break
			}
			if err = os.RemoveAll(m.runtime.Dir(box.ID)); err != nil {
				return out, err
			}
			delete(m.boxes, box.ID)
		}
	}
	if req.Limits.MemoryBytes == 0 {
		req.Limits.MemoryBytes = m.cfg.Limits.MemoryBytes
	}
	if req.Limits.CPUMillis == 0 {
		req.Limits.CPUMillis = m.cfg.Limits.CPUMillis
	}
	if req.Limits.Pids == 0 {
		req.Limits.Pids = m.cfg.Limits.Pids
	}
	if req.TTLSeconds == 0 {
		req.TTLSeconds = m.cfg.MaxTTLSeconds
	}
	if req.Limits.MemoryBytes < 128<<20 || req.Limits.MemoryBytes > m.cfg.Limits.MemoryBytes || req.Limits.CPUMillis < 100 || req.Limits.CPUMillis > m.cfg.Limits.CPUMillis || req.Limits.Pids < 64 || req.Limits.Pids > m.cfg.Limits.Pids || req.TTLSeconds < 1 || req.TTLSeconds > m.cfg.MaxTTLSeconds {
		return out, errors.New("requested limits exceed configured range")
	}
	b := make([]byte, 8)
	if _, err = rand.Read(b); err != nil {
		return
	}
	id := hex.EncodeToString(b)
	now := time.Now().UTC()
	e := &entry{Sandbox: protocol.Sandbox{ID: id, RuntimeBackend: m.cfg.RuntimeBackend, Image: image, State: "creating", CreatedAt: now, ExpiresAt: now.Add(time.Duration(req.TTLSeconds) * time.Second), Limits: req.Limits, NetworkPolicy: networkPolicy}}
	if err = os.Mkdir(m.runtime.Dir(id), 0700); err != nil {
		return
	}
	m.boxes[id] = e
	defer func() {
		if err != nil {
			cause := err
			e.Error = cause.Error()
			cleanup := m.stopLocked(e, "create_failed")
			err = errors.Join(cause, cleanup)
		}
	}()
	// Journal ownership before the first external side effect. Recovery uses the
	// deterministic id to retry runsc, CNI, nftables and cgroup cleanup.
	if err = m.save(e); err != nil {
		return
	}
	var a network.Attachment
	a, err = m.network.Setup(ctx, id)
	if err != nil {
		return
	}
	e.IP = a.IP
	e.Gateway = a.Gateway
	if err = m.save(e); err != nil {
		return
	}
	if err = m.runtime.Prepare(e.Sandbox); err != nil {
		return
	}
	if err = m.proxy.Register(e.IP, e.NetworkPolicy); err != nil {
		return
	}
	if err = m.runtime.Start(ctx, &e.Sandbox); err != nil {
		return
	}
	e.Transport = m.transport(id)
	client := &http.Client{Transport: e.Transport, Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var resp *http.Response
		resp, err = client.Get("http://executor/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			err = errors.New("executor readiness timed out")
			return
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	e.State = "running"
	waitCtx, waitCancel := context.WithCancel(context.Background())
	e.WaitCancel = waitCancel
	if e.Exited, err = m.runtime.Wait(waitCtx, id); err != nil {
		return
	}
	err = m.save(e)
	out = snapshot(e)
	return
}

func (m *Manager) transport(id string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: time.Second}
		return d.DialContext(ctx, "unix", m.runtime.Control(id))
	}, MaxIdleConnsPerHost: 8, MaxConnsPerHost: 32, IdleConnTimeout: 30 * time.Second, ResponseHeaderTimeout: 10 * time.Second}
}
func (m *Manager) Transport(id string) (*http.Transport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.boxes[id]
	if e == nil {
		return nil, os.ErrNotExist
	}
	if e.State != "running" {
		return nil, fmt.Errorf("sandbox is %s", e.State)
	}
	return e.Transport, nil
}
func (m *Manager) List() []protocol.Sandbox {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.Sandbox, 0, len(m.boxes))
	for _, e := range m.boxes {
		out = append(out, snapshot(e))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}
func (m *Manager) Get(id string) (protocol.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.boxes[id]; e != nil {
		return snapshot(e), nil
	}
	return protocol.Sandbox{}, os.ErrNotExist
}

func snapshot(e *entry) protocol.Sandbox {
	s := e.Sandbox
	s.NetworkPolicy = s.NetworkPolicy.Clone()
	return s
}

// SetNetworkPolicy serializes updates with stop/recovery. Persistence precedes
// activation; a persistence failure revokes egress and retires the sandbox.
func (m *Manager) SetNetworkPolicy(id string, spec policy.Spec) (protocol.Sandbox, error) {
	if err := spec.Validate(); err != nil {
		return protocol.Sandbox{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.boxes[id]
	if e == nil {
		return protocol.Sandbox{}, os.ErrNotExist
	}
	if m.closed || e.State != "running" {
		return protocol.Sandbox{}, fmt.Errorf("sandbox is %s", e.State)
	}
	e.NetworkPolicy = spec.Clone()
	if err := m.save(e); err != nil {
		m.proxy.Revoke(e.IP)
		return protocol.Sandbox{}, errors.Join(err, m.stopLocked(e, "policy_persistence_failed"))
	}
	if err := m.proxy.Register(e.IP, e.NetworkPolicy); err != nil {
		m.proxy.Revoke(e.IP)
		return protocol.Sandbox{}, errors.Join(err, m.stopLocked(e, "policy_activation_failed"))
	}
	return snapshot(e), nil
}
func (m *Manager) Stop(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.boxes[id]
	if e == nil {
		return os.ErrNotExist
	}
	if e.State == "stopped" || e.State == "oom_killed" {
		return nil
	}
	return m.stopLocked(e, "requested")
}

func (m *Manager) stopLocked(e *entry, reason string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	e.State = "stopping"
	if reason != "retry" {
		e.StopReason = reason
	}
	journalErr := m.save(e)
	m.proxy.Revoke(e.IP)
	if e.WaitCancel != nil {
		e.WaitCancel()
	}
	if e.Transport != nil {
		e.Transport.CloseIdleConnections()
	}
	if st, err := m.cgroup.Stats(e.ID); err == nil {
		e.LastStats = st
		e.OOMKills = st.OOMKills
	}
	// Sample OOM before delete, as runsc may remove its cgroup during teardown.
	runtimeErr := m.runtime.Delete(ctx, e.ID)
	cgErr := m.cgroup.Remove(ctx, e.ID)
	var netErr, workErr error
	if runtimeErr == nil || cgErr == nil {
		netErr = m.network.Cleanup(ctx, e.ID)
		workErr = m.runtime.UnmountWork(e.ID)
	}
	err := errors.Join(journalErr, runtimeErr, cgErr, netErr, workErr)
	if err != nil {
		e.State = "cleanup_failed"
		e.Error = err.Error()
	} else {
		e.State = "stopped"
		if e.OOMKills > 0 {
			e.State = "oom_killed"
		}
		if reason == "recovered" {
			e.Error = "daemon restart: sandbox reclaimed"
		}
	}
	return errors.Join(err, m.save(e))
}

type Stats struct {
	Host        cgroup.Stats    `json:"host"`
	Sentry      json.RawMessage `json:"sentry,omitempty"`
	SentryError string          `json:"sentry_error,omitempty"`
}

func (m *Manager) Stats(ctx context.Context, id string) (Stats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.boxes[id]
	if e == nil {
		return Stats{}, os.ErrNotExist
	}
	out := Stats{Host: e.LastStats}
	if e.State != "running" {
		return out, nil
	}
	var err error
	out.Host, err = m.cgroup.Stats(id)
	if err != nil {
		return out, err
	}
	out.Sentry, err = m.runtime.Stats(ctx, id)
	if err != nil {
		out.SentryError = err.Error()
	}
	return out, nil
}

func (m *Manager) watch(ctx context.Context) {
	defer close(m.done)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		m.mu.Lock()
		for _, e := range m.boxes {
			if e.State == "cleanup_failed" {
				_ = m.stopLocked(e, "retry")
				continue
			}
			if e.State != "running" {
				continue
			}
			if time.Now().After(e.ExpiresAt) {
				_ = m.stopLocked(e, "expired")
				continue
			}
			st, err := m.cgroup.Stats(e.ID)
			if err == nil {
				e.LastStats = st
				e.OOMKills = st.OOMKills
				if st.OOMKills > 0 {
					_ = m.stopLocked(e, "oom")
					continue
				}
			}
			select {
			case <-e.Exited:
				_ = m.stopLocked(e, "runtime_exit")
				continue
			default:
			}
			c, cancel := context.WithTimeout(ctx, 2*time.Second)
			state, err := m.runtime.State(c, e.ID)
			cancel()
			if err != nil {
				e.Failures++
			} else {
				e.Failures = 0
			}
			if state == "stopped" || m.cfg.RuntimeBackend == "runsc" && e.Failures >= 3 {
				_ = m.stopLocked(e, "runtime_exit")
			}
		}
		m.mu.Unlock()
	}
}

func (m *Manager) Close() error {
	m.cancel()
	<-m.done
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	var errs []error
	for _, e := range m.boxes {
		if e.State != "stopped" && e.State != "oom_killed" {
			errs = append(errs, m.stopLocked(e, "shutdown"))
		}
	}
	errs = append(errs, m.lock.Close())
	errs = append(errs, m.runtime.Close())
	return errors.Join(errs...)
}
