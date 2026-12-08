package cgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lilong555/agentbox/internal/network"
	"github.com/lilong555/agentbox/internal/protocol"
)

type Stats struct {
	MemoryCurrent    uint64 `json:"memory_current_bytes"`
	MemoryPeak       uint64 `json:"memory_peak_bytes"`
	MemoryMax        string `json:"memory_max"`
	CPUUsageUsec     uint64 `json:"cpu_usage_usec"`
	CPUThrottledUsec uint64 `json:"cpu_throttled_usec"`
	PidsCurrent      uint64 `json:"pids_current"`
	OOMKills         uint64 `json:"oom_kill"`
	OOMEvents        uint64 `json:"oom"`
}
type Manager struct{ Root string }

func (m Manager) Path(id string) string { return filepath.Join(m.Root, id) }
func (m Manager) Prepare() error {
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return errors.New("cgroups v2 required")
	}
	parent := filepath.Dir(m.Root)
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+cpu +memory +pids"), 0644); err != nil {
		return fmt.Errorf("enable parent controllers: %w", err)
	}
	if err := os.MkdirAll(m.Root, 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(m.Root, "cgroup.subtree_control"), []byte("+cpu +memory +pids"), 0644)
}
func (m Manager) Create(id string, l protocol.Limits) error {
	if !network.ValidID(id) {
		return errors.New("invalid sandbox id")
	}
	if err := os.Mkdir(m.Path(id), 0755); err != nil {
		return err
	}
	for _, v := range [][2]string{{"memory.max", strconv.FormatInt(l.MemoryBytes, 10)}, {"memory.swap.max", "0"}, {"memory.oom.group", "1"}, {"cpu.max", fmt.Sprintf("%d 100000", l.CPUMillis*100)}, {"pids.max", strconv.FormatInt(l.Pids, 10)}} {
		if err := os.WriteFile(filepath.Join(m.Path(id), v[0]), []byte(v[1]), 0644); err != nil {
			return err
		}
	}
	return nil
}
func scalar(path string) uint64 {
	b, _ := os.ReadFile(path)
	n, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n
}
func fields(path string) map[string]uint64 {
	out := map[string]uint64{}
	b, _ := os.ReadFile(path)
	for _, line := range strings.Split(string(b), "\n") {
		p := strings.Fields(line)
		if len(p) == 2 {
			out[p[0]], _ = strconv.ParseUint(p[1], 10, 64)
		}
	}
	return out
}
func (m Manager) Stats(id string) (Stats, error) {
	d := m.Path(id)
	if _, err := os.Stat(filepath.Join(d, "memory.current")); err != nil {
		return Stats{}, err
	}
	e := fields(filepath.Join(d, "memory.events"))
	c := fields(filepath.Join(d, "cpu.stat"))
	max, _ := os.ReadFile(filepath.Join(d, "memory.max"))
	return Stats{MemoryCurrent: scalar(filepath.Join(d, "memory.current")), MemoryPeak: scalar(filepath.Join(d, "memory.peak")), MemoryMax: strings.TrimSpace(string(max)), CPUUsageUsec: c["usage_usec"], CPUThrottledUsec: c["throttled_usec"], PidsCurrent: scalar(filepath.Join(d, "pids.current")), OOMKills: e["oom_kill"], OOMEvents: e["oom"]}, nil
}
func (m Manager) Remove(ctx context.Context, id string) error {
	if !network.ValidID(id) {
		return errors.New("invalid sandbox id")
	}
	d := m.Path(id)
	if _, err := os.Stat(d); os.IsNotExist(err) {
		return nil
	}
	if err := os.WriteFile(filepath.Join(d, "cgroup.kill"), []byte("1"), 0644); err != nil {
		return err
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for {
		err := os.Remove(d)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("remove cgroup: %w", err)
		case <-tick.C:
		}
	}
}
