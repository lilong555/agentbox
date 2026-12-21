package runtime

import (
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/config"
	"github.com/lilong555/agentbox/internal/protocol"
)

func TestSpecEnforcesOCIResourcesAndIsolation(t *testing.T) {
	t.Setenv("AGENTBOX_TEST_SECRET", "secret")
	for _, backend := range []string{"runsc", "containerd"} {
		t.Run(backend, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.RuntimeBackend = backend
			s := protocol.Sandbox{ID: "0123456789abcdef", Gateway: "10.83.0.1", ExpiresAt: time.Now().Add(time.Minute), Limits: protocol.Limits{MemoryBytes: 256 << 20, CPUMillis: 500, Pids: 128}}
			spec := (Runtime{Config: cfg}).Spec(s)
			resources := spec.Linux.Resources
			if *resources.Memory.Limit != s.Limits.MemoryBytes || *resources.Memory.Swap != s.Limits.MemoryBytes || *resources.CPU.Quota != 50000 || *resources.CPU.Period != 100000 || *resources.Pids.Limit != 128 || resources.Unified["memory.oom.group"] != "1" {
				t.Fatal(resources)
			}
			if spec.Linux.CgroupsPath != "/agentbox/0123456789abcdef" || !spec.Root.Readonly || !spec.Process.NoNewPrivileges {
				t.Fatal("missing isolation settings")
			}
			for _, env := range spec.Process.Env {
				if env == "AGENTBOX_TEST_SECRET=secret" {
					t.Fatal("host environment inherited")
				}
			}
			root := cfg.RootFS
			if backend == "containerd" {
				root = "rootfs"
				if spec.Annotations["io.kubernetes.cri.container-type"] != "sandbox" {
					t.Fatal("the shim needs an explicit sandbox type for NullIO")
				}
			} else if len(spec.Annotations) != 0 {
				t.Fatal("unexpected CRI annotation on direct runsc bundle")
			}
			if spec.Root.Path != root {
				t.Fatal(spec.Root.Path)
			}
		})
	}
}
