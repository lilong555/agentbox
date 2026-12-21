package config

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/distribution/reference"
	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
)

type Credential struct {
	URL       string `json:"url"`
	Method    string `json:"method"`
	SecretEnv string `json:"secret_env"`
	Header    string `json:"header"`
	Prefix    string `json:"prefix"`
}

type Config struct {
	RuntimeBackend      string                `json:"runtime_backend"`
	ContainerdAddress   string                `json:"containerd_address"`
	ContainerdNamespace string                `json:"containerd_namespace"`
	Snapshotter         string                `json:"snapshotter"`
	Image               string                `json:"image"`
	StateDir            string                `json:"state_dir"`
	Socket              string                `json:"socket"`
	Runsc               string                `json:"runsc"`
	Platform            string                `json:"platform"`
	RootFS              string                `json:"rootfs"`
	Executor            string                `json:"executor"`
	CNIBin              string                `json:"cni_bin"`
	CgroupRoot          string                `json:"cgroup_root"`
	Subnet              string                `json:"subnet"`
	ProxyPort           int                   `json:"proxy_port"`
	AllowedDomains      []string              `json:"allowed_domains"`
	NetworkPolicy       *policy.Spec          `json:"network_policy,omitempty"`
	Credentials         map[string]Credential `json:"credentials"`
	Limits              protocol.Limits       `json:"limits"`
	MaxSandboxes        int                   `json:"max_sandboxes"`
	CreateConcurrency   int                   `json:"create_concurrency"`
	MaxReserved         protocol.Limits       `json:"max_reserved"`
	MaxTTLSeconds       int                   `json:"max_ttl_seconds"`
}

func Defaults() Config {
	return Config{
		RuntimeBackend: "runsc", ContainerdAddress: "/run/containerd/containerd.sock",
		ContainerdNamespace: "agentbox", Snapshotter: "overlayfs", Image: "docker.io/library/python:3.13-slim",
		StateDir: "/var/lib/agentbox", Socket: "/run/agentbox/api.sock", Runsc: "/usr/local/bin/runsc",
		Platform: "systrap", RootFS: "/var/lib/agentbox/rootfs", Executor: "/usr/local/bin/agentbox",
		CNIBin: "/opt/cni/bin", CgroupRoot: "/sys/fs/cgroup/agentbox", Subnet: "10.83.0.0/16", ProxyPort: 18080,
		Limits:       protocol.Limits{MemoryBytes: 512 << 20, CPUMillis: 1000, Pids: 256},
		MaxSandboxes: 8, CreateConcurrency: 1, MaxTTLSeconds: 3600,
	}
}

func Load(path string) (Config, error) {
	c := Defaults()
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return c, err
	}
	if d.Decode(new(any)) != io.EOF {
		return c, fmt.Errorf("configuration contains trailing data")
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	if c.RuntimeBackend != "runsc" && c.RuntimeBackend != "containerd" {
		return fmt.Errorf("runtime_backend must be runsc or containerd")
	}
	if !filepath.IsAbs(c.ContainerdAddress) || filepath.Clean(c.ContainerdAddress) != c.ContainerdAddress {
		return fmt.Errorf("containerd_address requires a clean absolute Unix socket path")
	}
	for _, v := range []string{c.ContainerdNamespace, c.Snapshotter} {
		if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`).MatchString(v) {
			return fmt.Errorf("invalid containerd namespace or snapshotter")
		}
	}
	if c.Image == "" {
		return fmt.Errorf("image is required")
	}
	if _, err := reference.ParseDockerRef(c.Image); err != nil {
		return fmt.Errorf("invalid default image: %w", err)
	}
	if c.NetworkPolicy != nil && c.AllowedDomains != nil {
		return fmt.Errorf("configure network_policy or allowed_domains, choose one")
	}
	if err := c.DefaultPolicy().Validate(); err != nil {
		return err
	}
	for _, p := range []string{c.StateDir, c.Socket, c.Runsc, c.RootFS, c.Executor, c.CNIBin, c.CgroupRoot} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("require clean absolute path: %q", p)
		}
	}
	if len(c.StateDir) > 65 || len(c.Socket) > 100 {
		return fmt.Errorf("state/socket path too long for Unix sockets")
	}
	if c.Platform != "systrap" && c.Platform != "ptrace" && c.Platform != "kvm" {
		return fmt.Errorf("invalid runsc platform")
	}
	if c.ProxyPort < 1024 || c.ProxyPort > 65535 {
		return fmt.Errorf("proxy_port must be in 1024..65535")
	}
	ip, subnet, err := net.ParseCIDR(c.Subnet)
	if err != nil || ip.To4() == nil || !ip.IsPrivate() {
		return fmt.Errorf("subnet must be private IPv4 CIDR")
	}
	ones, _ := subnet.Mask.Size()
	if ones < 16 || ones > 28 {
		return fmt.Errorf("subnet prefix must be /16../28")
	}
	if c.Limits.MemoryBytes < 128<<20 || c.Limits.CPUMillis < 100 || c.Limits.Pids < 64 {
		return fmt.Errorf("limits require memory >=128MiB, CPU >=100m, pids >=64")
	}
	if c.MaxSandboxes < 1 || c.MaxSandboxes > 128 || c.MaxTTLSeconds < 1 || c.MaxTTLSeconds > 86400 {
		return fmt.Errorf("invalid sandbox count or TTL")
	}
	if c.CreateConcurrency < 1 || c.CreateConcurrency > c.MaxSandboxes {
		return fmt.Errorf("create_concurrency must be in 1..max_sandboxes")
	}
	// Leave room for the aggregate of 128 sandboxes and the OCI CPU quota conversion.
	for _, limit := range []int64{c.Limits.MemoryBytes, c.Limits.CPUMillis, c.Limits.Pids} {
		if limit > math.MaxInt64/128 {
			return fmt.Errorf("per-sandbox resource limit too large")
		}
	}
	if c.MaxReserved.MemoryBytes < 0 || c.MaxReserved.CPUMillis < 0 || c.MaxReserved.Pids < 0 {
		return fmt.Errorf("max_reserved values must be nonnegative")
	}
	if !strings.HasPrefix(c.CgroupRoot, "/sys/fs/cgroup/") || c.CgroupRoot == "/sys/fs/cgroup/" {
		return fmt.Errorf("cgroup_root must be a dedicated cgroup v2 subtree")
	}
	return nil
}

// DefaultPolicy preserves the legacy allowlist configuration and returns an
// owned value so requests cannot mutate the administrator's default.
func (c Config) DefaultPolicy() policy.Spec {
	if c.NetworkPolicy != nil {
		return c.NetworkPolicy.Clone()
	}
	return policy.AllowDomains(c.AllowedDomains)
}
