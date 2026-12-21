package runtime

import (
	"context"
	"errors"
	"syscall"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
)

type stubProcess struct {
	containerd.Process
	pid                uint32
	state              containerd.ProcessStatus
	statusErr, killErr error
	waited, killed     bool
}

func (p *stubProcess) Pid() uint32 { return p.pid }

func (p *stubProcess) Status(context.Context) (containerd.Status, error) {
	return containerd.Status{Status: p.state}, p.statusErr
}

func (p *stubProcess) Wait(context.Context) (<-chan containerd.ExitStatus, error) {
	p.waited = true
	if p.state != containerd.Running {
		return nil, errors.New("wait before successful start")
	}
	c := make(chan containerd.ExitStatus)
	close(c)
	return c, nil
}

func (p *stubProcess) Kill(ctx context.Context, signal syscall.Signal, opts ...containerd.KillOpts) error {
	p.killed = true
	var info containerd.KillInfo
	for _, f := range opts {
		if err := f(ctx, &info); err != nil {
			return err
		}
	}
	if signal != syscall.SIGKILL || !info.All {
		return errors.New("expected kill all")
	}
	return p.killErr
}

func TestKillIfLive(t *testing.T) {
	down := errors.New("unavailable")
	for _, tt := range []struct {
		name       string
		p          stubProcess
		kill, wait bool
		want       error
	}{
		{"unstarted", stubProcess{state: containerd.Created, pid: 123}, true, false, nil},
		{"vanished", stubProcess{state: containerd.Created, pid: 123, killErr: errdefs.ErrNotFound}, true, false, nil},
		{"no process", stubProcess{state: containerd.Created}, false, false, nil},
		{"stopped", stubProcess{state: containerd.Stopped, pid: 123}, false, false, nil},
		{"running", stubProcess{state: containerd.Running, pid: 123}, true, true, nil},
		{"kill failure", stubProcess{state: containerd.Created, pid: 123, killErr: down}, true, false, down},
		{"status failure", stubProcess{statusErr: down}, false, false, down},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := killIfLive(context.Background(), &tt.p)
			if !errors.Is(err, tt.want) || tt.p.killed != tt.kill || tt.p.waited != tt.wait {
				t.Errorf("err=%v kill=%t wait=%t", err, tt.p.killed, tt.p.waited)
			}
		})
	}
}
