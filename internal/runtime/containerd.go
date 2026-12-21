package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	_ "github.com/containerd/cgroups/v3/cgroup1/stats"
	_ "github.com/containerd/cgroups/v3/cgroup2/stats"
	"github.com/containerd/containerd/api/types/runtimeoptions/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/lilong555/agentbox/internal/protocol"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const ownerLabel = "io.agentbox.owner"

// Only active keys live here. A cancelled waiter leaves the holder's lease
// alone. A subsequent creator rechecks the cache under its own context.
type imageLocks struct{ held sync.Map }

func (l *imageLocks) Lock(ctx context.Context, key string) error {
	for ctx.Err() == nil {
		wait, busy := l.held.LoadOrStore(key, make(chan struct{}))
		if !busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait.(chan struct{}):
		}
	}
	return ctx.Err()
}

func (l *imageLocks) Unlock(key string) {
	wait, _ := l.held.LoadAndDelete(key)
	close(wait.(chan struct{}))
}

func (r Runtime) prepareImage(ctx context.Context, ref string) (containerd.Image, error) {
	key := "ref:" + ref
	if err := r.images.Lock(ctx, key); err != nil {
		return nil, err
	}
	defer r.images.Unlock(key)
	image, err := r.client.GetImage(ctx, ref)
	if errdefs.IsNotFound(err) {
		return r.client.Pull(ctx, ref, containerd.WithPullUnpack, containerd.WithPullSnapshotter(r.Config.Snapshotter),
			containerd.WithUnpackOpts([]containerd.UnpackOpt{containerd.WithUnpackDuplicationSuppressor(r.images)}))
	}
	if err != nil {
		return nil, err
	}
	unpacked, err := image.IsUnpacked(ctx, r.Config.Snapshotter)
	if err == nil && !unpacked {
		err = image.Unpack(ctx, r.Config.Snapshotter)
	}
	return image, err
}

func (r Runtime) ctx(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, r.Config.ContainerdNamespace)
}

// A deterministic lease protects a partially created snapshot until rollback
// or startup recovery, including a crash before Container metadata is committed.
func (r Runtime) startTask(ctx context.Context, s *protocol.Sandbox) error {
	ctx = r.ctx(ctx)
	leaseCtx, _, err := r.client.WithLease(ctx, leases.WithID(s.ID))
	if err != nil {
		return err
	}
	imageStart := time.Now()
	image, err := r.prepareImage(leaseCtx, s.Image)
	if err != nil {
		return fmt.Errorf("prepare image %s: %w", s.Image, err)
	}
	s.ImageDigest = image.Target().Digest.String()
	s.Startup.ImageMS = time.Since(imageStart).Milliseconds()
	// The shim consumes the containerd runtimeoptions envelope, and reads its
	// runsc flags from a private per-sandbox TOML file.
	options := filepath.Join(r.Dir(s.ID), "runsc.toml")
	flags := fmt.Sprintf("binary_name = %q\nroot = %q\n[runsc_config]\nplatform = %q\nnetwork = \"sandbox\"\nhost-uds = \"create\"\ndirectfs = \"false\"\nignore-cgroups = \"false\"\n", r.Config.Runsc, filepath.Join(r.Config.StateDir, "runsc"), r.Config.Platform)
	if os.Getenv("AGENTBOX_RUNSC_DEBUG") == "1" {
		flags += fmt.Sprintf("debug = \"true\"\ndebug-log = %q\n", filepath.Join(r.Dir(s.ID), "runsc.log"))
	}
	if err = os.WriteFile(options, []byte(flags), 0600); err != nil {
		return err
	}
	snapshotStart := time.Now()
	c, err := r.client.NewContainer(leaseCtx, s.ID,
		containerd.WithImage(image), containerd.WithSnapshotter(r.Config.Snapshotter),
		// A writable snapshot lets the runtime prepare mount points for arbitrary
		// images. OCI Root.Readonly seals it before untrusted processes start.
		containerd.WithNewSnapshot(s.ID, image, snapshots.WithLabels(map[string]string{ownerLabel: r.Config.StateDir})),
		containerd.WithContainerLabels(map[string]string{ownerLabel: r.Config.StateDir}),
		containerd.WithSpec(r.Spec(*s)),
		containerd.WithRuntime("io.containerd.runsc.v1", &runtimeoptions.Options{TypeUrl: "io.containerd.runsc.v1.options", ConfigPath: options}),
	)
	if err != nil {
		return fmt.Errorf("create container metadata: %w", err)
	}
	s.Startup.SnapshotMS = time.Since(snapshotStart).Milliseconds()
	taskStart := time.Now()
	task, err := c.NewTask(leaseCtx, cio.NullIO)
	if err != nil {
		return fmt.Errorf("create task: %w", err)
	}
	err = task.Start(leaseCtx)
	s.Startup.TaskMS = time.Since(taskStart).Milliseconds()
	return err
}

func (r Runtime) container(ctx context.Context, id string) (containerd.Container, error) {
	c, err := r.client.LoadContainer(ctx, id)
	if err != nil {
		return nil, err
	}
	labels, err := c.Labels(ctx)
	if err != nil {
		return nil, err
	}
	if labels[ownerLabel] != r.Config.StateDir {
		return nil, fmt.Errorf("container %s belongs to another manager", id)
	}
	return c, nil
}

func (r Runtime) taskState(ctx context.Context, id string) (string, error) {
	ctx = r.ctx(ctx)
	c, err := r.container(ctx, id)
	if errdefs.IsNotFound(err) {
		return "stopped", nil
	}
	if err != nil {
		return "", err
	}
	task, err := c.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		return "stopped", nil
	}
	if err != nil {
		return "", err
	}
	status, err := task.Status(ctx)
	if err != nil {
		return "", err
	}
	return string(status.Status), nil
}

// The runsc shim starts its exit waiter only after a successful Start.
// A root task that failed to start can still report Created with a PID.
// Kill it without waiting on an unarmed exit channel. Task.Delete then
// rechecks its state, and a still-live task remains owned for cleanup retry.
func killIfLive(ctx context.Context, p containerd.Process) error {
	status, err := p.Status(ctx)
	if err != nil || status.Status == containerd.Stopped {
		return err
	}
	if status.Status == containerd.Created {
		if p.Pid() == 0 {
			return nil
		}
		err = p.Kill(ctx, syscall.SIGKILL, containerd.WithKillAll)
		if errdefs.IsNotFound(err) || errdefs.IsFailedPrecondition(err) {
			return nil
		}
		return err
	}
	return containerd.WithProcessKill(ctx, p)
}

func (r Runtime) deleteTask(ctx context.Context, id string) error {
	ctx = r.ctx(ctx)
	c, err := r.container(ctx, id)
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	if err == nil {
		task, taskErr := c.Task(ctx, nil)
		if taskErr != nil && !errdefs.IsNotFound(taskErr) {
			return taskErr
		}
		if taskErr == nil {
			if _, err = task.Delete(ctx, killIfLive); err != nil && !errdefs.IsNotFound(err) {
				return fmt.Errorf("delete task: %w", err)
			}
		}
		if err = c.Delete(ctx, containerd.WithSnapshotCleanup); err != nil && !errdefs.IsNotFound(err) {
			return err
		}
	}
	// Covers a crash between snapshot creation and container metadata creation.
	snapshot, statErr := r.client.SnapshotService(r.Config.Snapshotter).Stat(ctx, id)
	if statErr != nil && !errdefs.IsNotFound(statErr) {
		return statErr
	}
	if statErr == nil && snapshot.Labels[ownerLabel] != r.Config.StateDir {
		return fmt.Errorf("snapshot %s belongs to another manager", id)
	}
	err = r.client.SnapshotService(r.Config.Snapshotter).Remove(ctx, id)
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	err = r.client.LeasesService().Delete(ctx, leases.Lease{ID: id})
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}

func (r Runtime) taskStats(ctx context.Context, id string) (json.RawMessage, error) {
	ctx = r.ctx(ctx)
	c, err := r.container(ctx, id)
	if err != nil {
		return nil, err
	}
	task, err := c.Task(ctx, nil)
	if err != nil {
		return nil, err
	}
	metric, err := task.Metrics(ctx)
	if err != nil {
		return nil, err
	}
	// The runsc shim translates Sentry counters into containerd cgroup metrics.
	if metric.Data == nil {
		return nil, errors.New("shim returned empty metrics")
	}
	value, err := typeurl.UnmarshalAny(metric.Data)
	if err != nil {
		return nil, err
	}
	message, ok := value.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("unsupported shim metric format %s", metric.Data.TypeUrl)
	}
	data, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(message)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Type       string          `json:"type"`
		ID         string          `json:"id"`
		Source     string          `json:"source"`
		MetricType string          `json:"metric_type"`
		Data       json.RawMessage `json:"data"`
	}{Type: "stats", ID: id, Source: "runsc-shim", MetricType: metric.Data.TypeUrl, Data: data})
}

func (r Runtime) Wait(ctx context.Context, id string) (<-chan struct{}, error) {
	if r.client == nil {
		return nil, nil
	}
	ctx = r.ctx(ctx)
	c, err := r.container(ctx, id)
	if err != nil {
		return nil, err
	}
	task, err := c.Task(ctx, nil)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			status, err := task.Wait(ctx)
			if err == nil {
				select {
				case result := <-status:
					_, _, err = result.Result()
				case <-ctx.Done():
					return
				}
				if err == nil {
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}()
	return done, nil
}
