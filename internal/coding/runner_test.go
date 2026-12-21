package coding

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/client"
	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const sandboxID = "0123456789abcdef"

type stub struct {
	mode                     string
	started, removed         chan struct{}
	seeds, commands, deletes atomic.Int32
}

func testRunner(t *testing.T, mode string) (Runner, *stub) {
	t.Helper()
	s := &stub{mode: mode, started: make(chan struct{}), removed: make(chan struct{})}
	sock := filepath.Join(t.TempDir(), "daemon.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	const box = "/v1/sandboxes/" + sandboxID
	mux.HandleFunc("POST /v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var spec protocol.Create
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || spec.CredentialRoutes == nil || len(spec.CredentialRoutes) != 0 ||
			spec.NetworkPolicy == nil || spec.NetworkPolicy.Mode != policy.Disabled || spec.TTLSeconds != 90 {
			t.Error("unsafe create", spec, err)
			w.WriteHeader(400)
			return
		}
		created := protocol.Sandbox{ID: sandboxID, ImageDigest: "pinned", State: "running", NetworkPolicy: *spec.NetworkPolicy, Limits: spec.Limits, CredentialRoutes: spec.CredentialRoutes}
		switch mode {
		case "connected":
			created.NetworkPolicy.Mode = policy.Public
		case "grants":
			created.CredentialRoutes = nil
		case "changed":
			created.ImageDigest = "changed"
		case "quota":
			created.Limits.Pids++
		case "capacity":
			w.WriteHeader(429)
			return
		}
		json.NewEncoder(w).Encode(created)
	})
	mux.HandleFunc("POST "+box+"/workspace", func(w http.ResponseWriter, r *http.Request) {
		s.seeds.Add(1)
		var workspace protocol.Workspace
		if err := json.NewDecoder(r.Body).Decode(&workspace); err != nil || workspace.Validate() != nil {
			t.Error("bad workspace")
		}
		if mode == "upload" {
			w.WriteHeader(409)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST "+box+"/sessions", func(w http.ResponseWriter, r *http.Request) {
		s.commands.Add(1)
		var start protocol.Start
		if err := json.NewDecoder(r.Body).Decode(&start); err != nil || !start.CloseStdin || start.PTY || start.TimeoutMS != 30000 {
			t.Error("bad session")
		}
		if mode == "start" {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(protocol.Session{ID: "abc"})
	})
	mux.HandleFunc("GET "+box+"/sessions/abc/events", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"seq":1,"type":"started"}`)
		w.(http.Flusher).Flush()
		close(s.started)
		switch mode {
		case "cancel":
			<-r.Context().Done()
			return
		case "gap":
			fmt.Fprintln(w, `{"seq":9,"type":"gap"}`)
			return
		}
		fmt.Fprintln(w, `{"seq":2,"type":"output","stream":"stdout","data":"YQ=="}`)
		fmt.Fprintln(w, `{"seq":3,"type":"output","stream":"stderr","data":"Yg=="}`)
		fmt.Fprintln(w, `{"seq":4,"type":"exit","code":7,"reason":"exited"}`)
	})
	mux.HandleFunc("DELETE "+box, func(w http.ResponseWriter, r *http.Request) {
		if s.deletes.Add(1) == 1 {
			close(s.removed)
		}
		if mode == "cleanup" {
			w.WriteHeader(409)
			return
		}
		w.WriteHeader(204)
	})
	server := &http.Server{Handler: mux}
	go server.Serve(ln)
	c := client.New(sock)
	t.Cleanup(func() { c.Close(); server.Close() })
	return Runner{Client: c, ExpectedDigest: "pinned"}, s
}

func TestRunIsBoundToApprovedProfile(t *testing.T) {
	for _, mode := range []string{"ok", "connected", "grants", "changed", "quota", "capacity", "upload", "start", "gap", "cleanup"} {
		t.Run(mode, func(t *testing.T) {
			r, s := testRunner(t, mode)
			ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			out, err := r.Run(ctx, exampleProject(t).snapshot(), RunArgs{[]string{"test"}})
			if mode == "ok" {
				if err != nil || out.Code != 7 || out.Output != "ab" || out.ID != sandboxID {
					t.Fatal(out, err)
				}
			} else if err == nil || out != (Result{}) {
				t.Fatal(out, err)
			}
			deletes, seeds, commands := int32(1), int32(1), int32(1)
			switch mode {
			case "capacity":
				deletes, seeds, commands = 0, 0, 0
			case "connected", "grants", "changed", "quota":
				seeds, commands = 0, 0
			case "upload":
				commands = 0
			}
			if s.seeds.Load() != seeds || s.commands.Load() != commands || s.deletes.Load() != deletes {
				t.Fatalf("uploads %d, commands %d, deletes %d", s.seeds.Load(), s.commands.Load(), s.deletes.Load())
			}
		})
	}
}

func TestMCPCommandCancellation(t *testing.T) {
	ctx, end := context.WithTimeout(context.Background(), 5*time.Second)
	defer end()
	r, s := testRunner(t, "cancel")
	service := Server(ctx, exampleProject(t), r)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := service.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	c := mcp.NewClient(&mcp.Implementation{Name: "cancel-test", Version: "1"}, nil)
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	command, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cs.CallTool(command, &mcp.CallToolParams{Name: "run_command", Arguments: RunArgs{[]string{"/bin/sleep", "60"}}})
	}()
	select {
	case <-s.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	select {
	case <-s.removed:
	case <-ctx.Done():
		t.Fatal("tool cancellation did not reclaim sandbox")
	}
	<-done
	if s.commands.Load() != 1 || s.deletes.Load() != 1 {
		t.Fatal("replayed side effect")
	}
}
