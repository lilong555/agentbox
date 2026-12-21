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
	"slices"
	"sort"
	"sync"
	"sync/atomic"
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
	// op serializes changes to this sandbox. Only published copies are read
	// under Manager.mu, so reads never queue behind filesystem or runtime IO.
	op           sync.Mutex
	checking     atomic.Bool
	view         protocol.Sandbox
	host         cgroup.Stats
	cancelCreate context.CancelFunc
	grants       *egress.Grants
	protocol.Sandbox
	Transport  *http.Transport    `json:"-"`
	LastStats  cgroup.Stats       `json:"last_host_stats"`
	Failures   int                `json:"-"`
	Exited     <-chan struct{}    `json:"-"`
	WaitCancel context.CancelFunc `json:"-"`
}
type Manager struct {
	lifetime   context.Context
	operations sync.WaitGroup
	createGate chan struct{}
	historyMu  sync.Mutex
	pending    map[*reservation]struct{}
	rejected   uint64
	probes     chan struct{}
	retries    chan struct{}
	mu         sync.Mutex
	cfg        config.Config
	runtime    *runtime.Runtime
	network    network.Network
	cgroup     cgroup.Manager
	proxy      *egress.Proxy
	boxes      map[string]*entry
	lock       *os.File
	closed     bool
	cancel     context.CancelFunc
	done       chan struct{}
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
	m = &Manager{
		createGate: make(chan struct{}, c.CreateConcurrency),
		pending:    make(map[*reservation]struct{}),
		probes:     make(chan struct{}, 4),
		retries:    make(chan struct{}, 4),
		cfg:        c,
		runtime:    rt,
		network:    network.Network{Bin: c.CNIBin, State: c.StateDir, Subnet: c.Subnet, Port: c.ProxyPort},
		cgroup:     cgroup.Manager{Root: c.CgroupRoot},
		proxy:      p,
		boxes:      make(map[string]*entry),
		lock:       f,
		done:       make(chan struct{}),
	}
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
		if os.IsNotExist(e) {
			box.RuntimeBackend = c.RuntimeBackend
		}
		if box.RuntimeBackend == "" {
			box.RuntimeBackend = "runsc"
		}
		box.view = snapshot(box)
		box.host = box.LastStats
		if !terminal(box.State) {
			if box.RuntimeBackend != c.RuntimeBackend {
				return nil, fmt.Errorf("sandbox %s uses %s; start with its original backend to reclaim resources", box.ID, box.RuntimeBackend)
			}
			if err = m.stopLocked(box, "recovered"); err != nil {
				return nil, err
			}
		}
	}
	watchCtx, cancel := context.WithCancel(ctx)
	m.lifetime = watchCtx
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

func terminal(state string) bool { return state == "stopped" || state == "oom_killed" }

var ErrCapacity = errors.New("sandbox capacity reached")
var ErrClosing = errors.New("daemon shutting down")

// begin and Close synchronize admissions through the same lock. No Add can
// race the final Wait, including a create still queued for the snapshotter.
func (m *Manager) begin() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosing
	}
	m.operations.Add(1)
	return nil
}

func (m *Manager) publish(e *entry) {
	m.mu.Lock()
	e.view = snapshot(e)
	e.host = e.LastStats
	m.mu.Unlock()
}

// Only terminal entries have completed their final journal write. Include
// pending admissions when making room for concurrent creators.
func (m *Manager) pruneHistory() error {
	m.historyMu.Lock()
	defer m.historyMu.Unlock()
	m.mu.Lock()
	count := len(m.boxes) + len(m.pending)
	if count <= 256 {
		m.mu.Unlock()
		return nil
	}
	var finished []protocol.Sandbox
	for _, e := range m.boxes {
		if terminal(e.view.State) {
			finished = append(finished, e.view)
		}
	}
	m.mu.Unlock()
	sort.Slice(finished, func(i, j int) bool { return finished[i].CreatedAt.Before(finished[j].CreatedAt) })
	for _, box := range finished {
		if count <= 256 {
			break
		}
		if err := os.RemoveAll(m.runtime.Dir(box.ID)); err != nil {
			return err
		}
		m.mu.Lock()
		delete(m.boxes, box.ID)
		m.mu.Unlock()
		count--
	}
	return nil
}

func (m *Manager) Create(ctx context.Context, req protocol.Create) (out protocol.Sandbox, err error) {
	if err = m.begin(); err != nil {
		return out, err
	}
	defer m.operations.Done()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	stop := context.AfterFunc(m.lifetime, cancel)
	defer stop()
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
	queued := time.Now()
	ticket, err := m.reserve(ctx, req.Limits)
	if err != nil {
		return out, err
	}
	defer m.releasePending(ticket)
	select {
	case m.createGate <- struct{}{}:
		defer func() { <-m.createGate }()
	case <-ctx.Done():
		return out, ctx.Err()
	}
	queueMS := time.Since(queued).Milliseconds()
	if err = ctx.Err(); err != nil {
		return
	}
	if err = m.pruneHistory(); err != nil {
		return
	}
	b := make([]byte, 8)
	if _, err = rand.Read(b); err != nil {
		return
	}
	id := hex.EncodeToString(b)
	now := time.Now().UTC()
	expires := now.Add(time.Duration(req.TTLSeconds) * time.Second)
	grants, err := m.proxy.NewGrants(req.CredentialRoutes, expires)
	if err != nil {
		return out, err
	}
	ctx, cancelCreate := context.WithDeadline(ctx, expires)
	defer cancelCreate()
	e := &entry{
		grants:       grants,
		cancelCreate: cancelCreate,
		Sandbox: protocol.Sandbox{
			ID: id, RuntimeBackend: m.cfg.RuntimeBackend, Image: image, State: "creating",
			CreatedAt: now, ExpiresAt: expires, Limits: req.Limits, NetworkPolicy: networkPolicy,
			CredentialRoutes: slices.Clone(req.CredentialRoutes),
			Startup:          protocol.Startup{QueueMS: queueMS},
		},
	}
	if err = os.Mkdir(m.runtime.Dir(id), 0700); err != nil {
		return
	}
	e.op.Lock()
	defer e.op.Unlock()
	m.mu.Lock()
	e.view = snapshot(e)
	delete(m.pending, ticket)
	m.boxes[id] = e
	m.mu.Unlock()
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
	networkStart := time.Now()
	a, err = m.network.Setup(ctx, id)
	e.Startup.NetworkMS = time.Since(networkStart).Milliseconds()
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
	if err = m.proxy.Register(e.IP, e.NetworkPolicy, e.grants); err != nil {
		return
	}
	if err = m.runtime.Start(ctx, &e.Sandbox); err != nil {
		return
	}
	readyStart := time.Now()
	e.Transport = m.transport(id)
	client := &http.Client{Transport: e.Transport, Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(10 * time.Second)
	poll := 2 * time.Millisecond
	for {
		var resp *http.Response
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://executor/health", nil)
		resp, err = client.Do(request)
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
		case <-time.After(poll):
			poll = min(2*poll, 50*time.Millisecond)
		}
	}
	e.Startup.ReadyMS = time.Since(readyStart).Milliseconds()
	e.State = "running"
	waitCtx, waitCancel := context.WithCancel(context.Background())
	e.WaitCancel = waitCancel
	stopWait := context.AfterFunc(ctx, waitCancel)
	e.Exited, err = m.runtime.Wait(waitCtx, id)
	stopWait()
	if err != nil {
		return
	}
	if err = m.save(e); err != nil {
		return
	}
	m.mu.Lock()
	err = ctx.Err()
	if err == nil && m.closed {
		err = ErrClosing
	}
	if err == nil && !time.Now().Before(expires) {
		err = context.DeadlineExceeded
	}
	if err == nil {
		e.cancelCreate = nil
		e.view = snapshot(e)
		out = snapshot(e)
	}
	m.mu.Unlock()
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
	if m.closed {
		return nil, ErrClosing
	}
	e := m.boxes[id]
	if e == nil {
		return nil, os.ErrNotExist
	}
	if e.view.State != "running" {
		return nil, fmt.Errorf("sandbox is %s", e.view.State)
	}
	return e.Transport, nil
}

func (m *Manager) List() []protocol.Sandbox {
	m.mu.Lock()
	out := make([]protocol.Sandbox, 0, len(m.boxes))
	for _, e := range m.boxes {
		out = append(out, clone(e.view))
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (m *Manager) Get(id string) (protocol.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.boxes[id]; e != nil {
		return clone(e.view), nil
	}
	return protocol.Sandbox{}, os.ErrNotExist
}

func clone(s protocol.Sandbox) protocol.Sandbox {
	s.NetworkPolicy = s.NetworkPolicy.Clone()
	s.CredentialRoutes = slices.Clone(s.CredentialRoutes)
	return s
}

func snapshot(e *entry) protocol.Sandbox { return clone(e.Sandbox) }

func (m *Manager) SetNetworkPolicy(id string, spec policy.Spec) (protocol.Sandbox, error) {
	if err := spec.Validate(); err != nil {
		return protocol.Sandbox{}, err
	}
	return m.updateAccess(id, &spec)
}

func (m *Manager) RevokeCredentials(id string) (protocol.Sandbox, error) {
	return m.updateAccess(id, nil)
}

// Policy changes retain the same grant budget. Revocation replaces the
// transport pool as well, closing requests made under the former permissions.
func (m *Manager) updateAccess(id string, spec *policy.Spec) (protocol.Sandbox, error) {
	if err := m.begin(); err != nil {
		return protocol.Sandbox{}, err
	}
	defer m.operations.Done()
	m.mu.Lock()
	e := m.boxes[id]
	m.mu.Unlock()
	if e == nil {
		return protocol.Sandbox{}, os.ErrNotExist
	}
	e.op.Lock()
	defer e.op.Unlock()
	if e.State != "running" {
		return protocol.Sandbox{}, fmt.Errorf("sandbox is %s", e.State)
	}
	if spec != nil {
		e.NetworkPolicy = spec.Clone()
	} else {
		e.CredentialRoutes = []protocol.CredentialRoute{}
		e.grants.RevokeCredentials()
	}
	if err := m.save(e); err != nil {
		m.proxy.Revoke(e.IP, e.grants)
		return protocol.Sandbox{}, errors.Join(err, m.stopLocked(e, "policy_persistence_failed"))
	}
	if err := m.proxy.Register(e.IP, e.NetworkPolicy, e.grants); err != nil {
		m.proxy.Revoke(e.IP, e.grants)
		return protocol.Sandbox{}, errors.Join(err, m.stopLocked(e, "policy_activation_failed"))
	}
	m.publish(e)
	return snapshot(e), nil
}

func (m *Manager) Stop(id string) error {
	if err := m.begin(); err != nil {
		return err
	}
	defer m.operations.Done()
	m.mu.Lock()
	e := m.boxes[id]
	if e != nil && e.cancelCreate != nil {
		e.cancelCreate()
	}
	m.mu.Unlock()
	if e == nil {
		return os.ErrNotExist
	}
	e.op.Lock()
	defer e.op.Unlock()
	if terminal(e.State) {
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
	m.publish(e)
	m.proxy.Revoke(e.IP, e.grants)
	journalErr := m.save(e)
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
	saveErr := m.save(e)
	if saveErr != nil {
		e.State = "cleanup_failed"
		e.Error = saveErr.Error()
	}
	m.publish(e)
	return errors.Join(err, saveErr)
}

type Stats struct {
	Host        cgroup.Stats    `json:"host"`
	Sentry      json.RawMessage `json:"sentry,omitempty"`
	SentryError string          `json:"sentry_error,omitempty"`
}

func (m *Manager) Stats(ctx context.Context, id string) (Stats, error) {
	if err := m.begin(); err != nil {
		return Stats{}, err
	}
	defer m.operations.Done()
	m.mu.Lock()
	e := m.boxes[id]
	if e == nil {
		m.mu.Unlock()
		return Stats{}, os.ErrNotExist
	}
	running, last := e.view.State == "running", e.host
	m.mu.Unlock()
	if !running {
		return Stats{Host: last}, nil
	}
	host, err := m.cgroup.Stats(id)
	out := Stats{Host: host}
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		sentry, statErr := m.runtime.Stats(ctx, id)
		if statErr != nil {
			out.SentryError = statErr.Error()
		} else {
			out.Sentry = sentry
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.view.State != "running" {
		return Stats{Host: e.host}, nil
	}
	return out, err
}

func (m *Manager) watch(ctx context.Context) {
	defer close(m.done)
	var workers sync.WaitGroup
	defer workers.Wait()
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
			state := e.view.State
			if (state != "running" && state != "cleanup_failed") || !e.checking.CompareAndSwap(false, true) {
				continue
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer e.checking.Store(false)
				m.check(ctx, e, state)
			}()
		}
		m.mu.Unlock()
	}
}

func (m *Manager) check(ctx context.Context, e *entry, state string) {
	if state == "cleanup_failed" {
		select {
		case m.retries <- struct{}{}:
			defer func() { <-m.retries }()
		case <-ctx.Done():
			return
		}
		e.op.Lock()
		defer e.op.Unlock()
		if e.State == state {
			_ = m.stopLocked(e, "retry")
		}
		return
	}
	e.op.Lock()
	if e.State != "running" {
		e.op.Unlock()
		return
	}
	if !time.Now().Before(e.ExpiresAt) {
		_ = m.stopLocked(e, "expired")
		e.op.Unlock()
		return
	}
	id, exited := e.ID, e.Exited
	e.op.Unlock()
	st, statErr := m.cgroup.Stats(id)
	reason := ""
	if statErr == nil && st.OOMKills > 0 {
		reason = "oom"
	}
	select {
	case <-exited:
		if reason == "" {
			reason = "runtime_exit"
		}
	default:
	}
	var runtimeState string
	var probeErr error
	if reason == "" {
		select {
		case m.probes <- struct{}{}:
		case <-ctx.Done():
			return
		}
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		runtimeState, probeErr = m.runtime.State(probe, id)
		cancel()
		<-m.probes
	}
	e.op.Lock()
	defer e.op.Unlock()
	if e.State != "running" || ctx.Err() != nil {
		return
	}
	if statErr == nil {
		e.LastStats = st
		e.OOMKills = st.OOMKills
	}
	if probeErr != nil {
		e.Failures++
	} else {
		e.Failures = 0
	}
	if reason == "" && (runtimeState == "stopped" || m.cfg.RuntimeBackend == "runsc" && e.Failures >= 3) {
		reason = "runtime_exit"
	}
	if reason != "" {
		_ = m.stopLocked(e, reason)
		return
	}
	m.publish(e)
}

func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.cancel()
	<-m.done
	m.operations.Wait()
	var errs []error
	for _, e := range m.boxes {
		if !terminal(e.State) {
			errs = append(errs, m.stopLocked(e, "shutdown"))
		}
	}
	errs = append(errs, m.runtime.Close(), m.lock.Close())
	return errors.Join(errs...)
}
