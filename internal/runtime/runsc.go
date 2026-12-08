package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/lilong555/agentbox/internal/config"
	"github.com/lilong555/agentbox/internal/network"
	"github.com/lilong555/agentbox/internal/protocol"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
)

type Runtime struct{ Config config.Config }

func (r Runtime) Dir(id string) string { return filepath.Join(r.Config.StateDir, "sandboxes", id) }
func (r Runtime) Control(id string) string {
	return filepath.Join(r.Dir(id), "control", "executor.sock")
}
func (r Runtime) Run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	flags := []string{"--root=" + filepath.Join(r.Config.StateDir, "runsc"), "--platform=" + r.Config.Platform, "--network=sandbox", "--host-uds=create", "--directfs=false", "--ignore-cgroups=false"}
	if os.Getenv("AGENTBOX_RUNSC_DEBUG") == "1" && len(args) > 0 && args[0] == "run" {
		flags = append(flags, "--debug", "--debug-log="+filepath.Join(r.Dir(args[len(args)-1]), "runsc.log"))
	}
	c := exec.CommandContext(ctx, r.Config.Runsc, append(flags, args...)...)
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	// Detached runsc children inherit stdout. A regular file prevents os/exec
	// from waiting for pipe EOF until the entire sandbox has exited.
	f, err := os.CreateTemp(r.Config.StateDir, "runsc-command-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	c.Stdout = f
	c.Stderr = f
	err = c.Run()
	_, _ = f.Seek(0, 0)
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return b, fmt.Errorf("runsc %v: %w: %s", args, err, strings.TrimSpace(string(b)))
	}
	return b, nil
}
func (r Runtime) Bundle(s protocol.Sandbox) error {
	dir := r.Dir(s.ID)
	for _, d := range []string{"bundle", "control", "work"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0700); err != nil {
			return err
		}
	}
	if err := unix.Mount("tmpfs", filepath.Join(dir, "work"), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "size=256m,mode=2770,gid=65532"); err != nil {
		return fmt.Errorf("mount bounded workspace: %w", err)
	}
	if err := os.Chown(filepath.Join(dir, "work"), 0, 65532); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Join(dir, "work"), os.ModeSetgid|0770); err != nil {
		return err
	}
	proxy := fmt.Sprintf("http://%s:%d", s.Gateway, r.Config.ProxyPort)
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/work", "AGENTBOX_SANDBOX=1", "HTTP_PROXY=" + proxy, "HTTPS_PROXY=" + proxy, "http_proxy=" + proxy, "https_proxy=" + proxy}
	caps := []string{"CAP_SETUID", "CAP_SETGID", "CAP_KILL"}
	spec := specs.Spec{Version: specs.Version, Root: &specs.Root{Path: r.Config.RootFS, Readonly: true}, Hostname: "agentbox-" + s.ID[:8], Process: &specs.Process{Args: []string{"/agentbox", "executor", "--socket", "/run/agentbox/executor.sock", "--lifetime", time.Until(s.ExpiresAt).String()}, Env: env, Cwd: "/work", User: specs.User{UID: 0, GID: 0}, NoNewPrivileges: true, Capabilities: &specs.LinuxCapabilities{Bounding: caps, Effective: caps, Permitted: caps}, Rlimits: []specs.POSIXRlimit{{Type: "RLIMIT_NOFILE", Hard: 1024, Soft: 1024}, {Type: "RLIMIT_NPROC", Hard: uint64(s.Limits.Pids), Soft: uint64(s.Limits.Pids)}, {Type: "RLIMIT_CORE", Hard: 0, Soft: 0}}}, Mounts: []specs.Mount{
		{Destination: "/proc", Type: "proc", Source: "proc", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "strictatime", "mode=755", "size=65536k"}},
		{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620", "gid=5"}},
		{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777", "size=64m"}},
		{Destination: "/tmp", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=1777", "size=64m"}},
		{Destination: "/run", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "noexec", "mode=755", "size=8m"}},
		{Destination: "/run/agentbox", Type: "bind", Source: filepath.Join(dir, "control"), Options: []string{"rbind", "rw", "nosuid", "nodev", "noexec"}},
		{Destination: "/work", Type: "bind", Source: filepath.Join(dir, "work"), Options: []string{"rbind", "rw", "nosuid", "nodev"}},
		{Destination: "/agentbox", Type: "bind", Source: r.Config.Executor, Options: []string{"bind", "ro", "nosuid", "nodev"}},
	}, Linux: &specs.Linux{CgroupsPath: strings.TrimPrefix(filepath.Join(r.Config.CgroupRoot, s.ID), "/sys/fs/cgroup"), Namespaces: []specs.LinuxNamespace{{Type: specs.PIDNamespace}, {Type: specs.MountNamespace}, {Type: specs.IPCNamespace}, {Type: specs.UTSNamespace}, {Type: specs.NetworkNamespace, Path: network.NetNS(s.ID)}}, MaskedPaths: []string{"/proc/kcore", "/proc/keys", "/proc/timer_list", "/proc/sched_debug", "/sys/firmware"}, ReadonlyPaths: []string{"/proc/sys", "/proc/irq", "/proc/bus", "/proc/sysrq-trigger"}}}
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "bundle", "config.json"), b, 0600)
}

func (r Runtime) UnmountWork(id string) error {
	err := unix.Unmount(filepath.Join(r.Dir(id), "work"), 0)
	if err == unix.EINVAL || err == unix.ENOENT {
		return nil
	}
	return err
}
func (r Runtime) Start(ctx context.Context, id string) error {
	_, err := r.Run(ctx, "run", "--detach", "--bundle", filepath.Join(r.Dir(id), "bundle"), id)
	return err
}
func (r Runtime) State(ctx context.Context, id string) (string, error) {
	b, err := r.Run(ctx, "state", id)
	if err != nil {
		return "", err
	}
	var s struct {
		Status string `json:"status"`
	}
	err = json.Unmarshal(b, &s)
	return s.Status, err
}
func (r Runtime) Delete(ctx context.Context, id string) error {
	_, err := r.Run(ctx, "delete", "--force", id)
	if err != nil && (strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "not found")) {
		return nil
	}
	return err
}
func (r Runtime) Stats(ctx context.Context, id string) (json.RawMessage, error) {
	b, err := r.Run(ctx, "events", "--stats", id)
	if err != nil {
		return nil, err
	}
	if !json.Valid(b) {
		return nil, fmt.Errorf("invalid runsc stats: %s", b)
	}
	return b, nil
}
