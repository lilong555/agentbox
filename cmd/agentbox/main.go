package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lilong555/agentbox/internal/api"
	"github.com/lilong555/agentbox/internal/client"
	"github.com/lilong555/agentbox/internal/config"
	"github.com/lilong555/agentbox/internal/egress"
	"github.com/lilong555/agentbox/internal/executor"
	"github.com/lilong555/agentbox/internal/manager"
	"github.com/lilong555/agentbox/internal/protocol"
	"golang.org/x/term"
)

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
func output(v any) { e := json.NewEncoder(os.Stdout); e.SetIndent("", "  "); _ = e.Encode(v) }
func run(args []string) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("usage: agentbox serve|create|network|list|inspect|stats|stop|exec|attach|cancel|doctor")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if args[0] == "serve" {
		return 0, serve(ctx, args[1:])
	}
	if args[0] == "executor" {
		if os.Getenv("AGENTBOX_SANDBOX") != "1" || os.Geteuid() != 0 {
			return 1, errors.New("executor requires the OCI sandbox environment")
		}
		f := flag.NewFlagSet("executor", flag.ContinueOnError)
		sock := f.String("socket", "/run/agentbox/executor.sock", "")
		life := f.Duration("lifetime", time.Hour, "")
		if err := f.Parse(args[1:]); err != nil {
			return 1, err
		}
		if *life <= 0 || *life > 24*time.Hour {
			return 1, errors.New("invalid lifetime")
		}
		syscall.Umask(0007)
		ctx, cancel := context.WithTimeout(ctx, *life)
		defer cancel()
		return 0, executor.Serve(ctx, *sock)
	}
	if args[0] == "doctor" {
		return 0, doctor(args[1:])
	}
	sock := os.Getenv("AGENTBOX_SOCKET")
	if sock == "" {
		sock = "/run/agentbox/api.sock"
	}
	c := client.New(sock)
	defer c.Close()
	base := "/v1/sandboxes"
	switch args[0] {
	case "create":
		f := flag.NewFlagSet("create", flag.ContinueOnError)
		mem := f.Int64("memory-mib", 0, "")
		cpu := f.Int64("cpu-millis", 0, "")
		pids := f.Int64("pids", 0, "")
		ttl := f.Int("ttl", 0, "")
		image := f.String("image", "", "OCI image reference for the containerd backend")
		netFlags := addNetworkFlags(f)
		if err := f.Parse(args[1:]); err != nil {
			return 1, err
		}
		var s protocol.Sandbox
		spec, err := netFlags.spec()
		if err != nil {
			return 1, err
		}
		err = c.Do(ctx, "POST", base, protocol.Create{Image: *image, Limits: protocol.Limits{MemoryBytes: *mem << 20, CPUMillis: *cpu, Pids: *pids}, TTLSeconds: *ttl, NetworkPolicy: spec}, &s)
		if err == nil {
			output(s)
		}
		return 0, err
	case "network":
		f := flag.NewFlagSet("network", flag.ContinueOnError)
		netFlags := addNetworkFlags(f)
		if err := f.Parse(args[1:]); err != nil {
			return 1, err
		}
		if f.NArg() != 1 {
			return 1, errors.New("usage: agentbox network --network MODE [--allow-domain DOMAIN] [--deny-domain DOMAIN] ID")
		}
		spec, err := netFlags.spec()
		if err != nil {
			return 1, err
		}
		if spec == nil {
			return 1, errors.New("--network is required for a policy update")
		}
		var s protocol.Sandbox
		err = c.Do(ctx, "PUT", base+"/"+f.Arg(0)+"/network-policy", spec, &s)
		if err == nil {
			output(s)
		}
		return 0, err
	case "list":
		var v any
		err := c.Do(ctx, "GET", base, nil, &v)
		if err == nil {
			output(v)
		}
		return 0, err
	case "inspect", "stats", "stop":
		if len(args) != 2 {
			return 1, errors.New("sandbox id required")
		}
		path := base + "/" + args[1]
		method := "GET"
		if args[0] == "stats" {
			path += "/stats"
		}
		if args[0] == "stop" {
			return 0, c.Do(ctx, "DELETE", path, nil, nil)
		}
		var v any
		err := c.Do(ctx, method, path, nil, &v)
		if err == nil {
			output(v)
		}
		return 0, err
	case "exec":
		f := flag.NewFlagSet("exec", flag.ContinueOnError)
		pty := f.Bool("pty", false, "")
		detach := f.Bool("detach", false, "")
		timeout := f.Duration("timeout", 5*time.Minute, "")
		dir := f.String("dir", "/work", "")
		if err := f.Parse(args[1:]); err != nil {
			return 1, err
		}
		a := f.Args()
		if len(a) < 2 {
			return 1, errors.New("usage: agentbox exec [--pty] [--detach] ID -- command args...")
		}
		cmd := a[1:]
		if cmd[0] == "--" {
			cmd = cmd[1:]
		}
		if len(cmd) == 0 {
			return 1, errors.New("command required")
		}
		req := protocol.Start{Args: cmd, PTY: *pty, Dir: *dir, TimeoutMS: timeout.Milliseconds()}
		if *pty {
			cols, rows, err := term.GetSize(int(os.Stdin.Fd()))
			if err == nil {
				req.Rows = uint16(rows)
				req.Cols = uint16(cols)
			}
		}
		var s protocol.Session
		path := base + "/" + a[0] + "/sessions"
		if err := c.Do(ctx, "POST", path, req, &s); err != nil {
			return 1, err
		}
		if *detach {
			output(s)
			return 0, nil
		}
		return attach(ctx, c, path+"/"+s.ID, *pty, true, 0)
	case "attach":
		f := flag.NewFlagSet("attach", flag.ContinueOnError)
		after := f.Uint64("after", 0, "")
		if err := f.Parse(args[1:]); err != nil {
			return 1, err
		}
		if len(f.Args()) != 2 {
			return 1, errors.New("usage: agentbox attach [--after N] SANDBOX SESSION")
		}
		path := base + "/" + f.Arg(0) + "/sessions/" + f.Arg(1)
		var s protocol.Session
		if err := c.Do(ctx, "GET", path, nil, &s); err != nil {
			return 1, err
		}
		return attach(ctx, c, path, s.PTY, false, *after)
	case "cancel":
		if len(args) != 3 {
			return 1, errors.New("usage: agentbox cancel SANDBOX SESSION")
		}
		return 0, c.Do(ctx, "DELETE", base+"/"+args[1]+"/sessions/"+args[2], nil, nil)
	default:
		return 1, errors.New("unknown command")
	}
}

func attach(ctx context.Context, c *client.Client, path string, pty, cancelOnExit bool, after uint64) (int, error) {
	if cancelOnExit {
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = c.Do(cleanup, "DELETE", path, nil, nil)
		}()
	}
	ws, err := c.WebSocket(ctx, path+"/ws?after="+strconv.FormatUint(after, 10))
	if err != nil {
		return 1, err
	}
	defer ws.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	write := func(v protocol.Input) error {
		mu.Lock()
		defer mu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(3 * time.Second))
		return ws.WriteJSON(v)
	}
	if pty && term.IsTerminal(int(os.Stdin.Fd())) {
		state, err := term.MakeRaw(int(os.Stdin.Fd()))
		if err != nil {
			return 1, err
		}
		defer term.Restore(int(os.Stdin.Fd()), state)
	}
	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)
	defer signal.Stop(resize)
	go func() {
		for {
			select {
			case <-ctx.Done():
				_ = ws.Close()
				return
			case <-resize:
				if pty {
					cols, rows, err := term.GetSize(int(os.Stdin.Fd()))
					if err == nil {
						_ = write(protocol.Input{Type: "resize", Rows: uint16(rows), Cols: uint16(cols)})
					}
				}
			}
		}
	}()
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(b)
			if n > 0 {
				if pty {
					for i, c := range b[:n] {
						if c == 0x1d {
							if i > 0 {
								_ = write(protocol.Input{Type: "stdin", Data: b[:i]})
							}
							cancel()
							return
						}
					}
				}
				if write(protocol.Input{Type: "stdin", Data: b[:n]}) != nil {
					return
				}
			}
			if err != nil {
				if !pty {
					_ = write(protocol.Input{Type: "eof"})
				}
				return
			}
		}
	}()
	for {
		var e protocol.Event
		if err = ws.ReadJSON(&e); err != nil {
			if ctx.Err() != nil {
				return 130, nil
			}
			return 1, err
		}
		switch e.Type {
		case "output":
			w := io.Writer(os.Stdout)
			if e.Stream == "stderr" {
				w = os.Stderr
			}
			if _, err = w.Write(e.Data); err != nil {
				return 1, err
			}
		case "gap":
			fmt.Fprintln(os.Stderr, "[output replay truncated]")
		case "exit":
			if e.Code != nil {
				return *e.Code, nil
			}
			return 1, errors.New("missing exit code")
		}
	}
}

func serve(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("serve", flag.ContinueOnError)
	path := f.String("config", "/etc/agentbox/config.json", "")
	if err := f.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	p, err := egress.New(cfg.Credentials)
	if err != nil {
		return err
	}
	defer p.Close()
	m, err := manager.New(ctx, cfg, p)
	if err != nil {
		return err
	}
	defer func() {
		if err := m.Close(); err != nil {
			log.Printf("cleanup: %v", err)
		}
	}()
	if err = os.MkdirAll(filepath.Dir(cfg.Socket), 0700); err != nil {
		return err
	}
	// The state lock is held before replacing an owned stale API socket.
	if st, err := os.Lstat(cfg.Socket); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return errors.New("API path already exists and is not a socket")
		}
		if active, dialErr := net.DialTimeout("unix", cfg.Socket, 300*time.Millisecond); dialErr == nil {
			active.Close()
			return errors.New("API socket already has a listener")
		} else if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, os.ErrNotExist) {
			return dialErr
		}
		if err = os.Remove(cfg.Socket); err != nil {
			return err
		}
	}
	apiLn, err := net.Listen("unix", cfg.Socket)
	if err != nil {
		return err
	}
	defer apiLn.Close()
	defer os.Remove(cfg.Socket)
	if err = os.Chmod(cfg.Socket, 0600); err != nil {
		return err
	}
	proxyLn, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", cfg.ProxyPort))
	if err != nil {
		return err
	}
	defer proxyLn.Close()
	apiSrv := &http.Server{Handler: api.Handler(m, p), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	proxySrv := &http.Server{Handler: p, ReadTimeout: 30 * time.Second, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	errs := make(chan error, 2)
	go func() { errs <- apiSrv.Serve(apiLn) }()
	go func() { errs <- proxySrv.Serve(proxyLn) }()
	log.Printf("agentbox ready: %s", cfg.Socket)
	select {
	case <-ctx.Done():
		err = nil
	case err = <-errs:
	}
	_ = apiSrv.Close()
	_ = proxySrv.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func doctor(args []string) error {
	f := flag.NewFlagSet("doctor", flag.ContinueOnError)
	path := f.String("config", "/etc/agentbox/config.json", "")
	if err := f.Parse(args); err != nil {
		return err
	}
	c, err := config.Load(*path)
	if err != nil {
		return err
	}
	checks := map[string]any{"root": os.Geteuid() == 0, "config": *path}
	ok := os.Geteuid() == 0
	paths := map[string]string{"runsc": c.Runsc, "executor": c.Executor, "cni_ptp": filepath.Join(c.CNIBin, "ptp"), "cni_ipam": filepath.Join(c.CNIBin, "host-local"), "cgroup_v2": "/sys/fs/cgroup/cgroup.controllers"}
	if c.RuntimeBackend == "runsc" {
		paths["rootfs"] = c.RootFS
	} else {
		paths["containerd_socket"] = c.ContainerdAddress
	}
	checks["runtime_backend"] = c.RuntimeBackend
	for k, p := range paths {
		_, err := os.Stat(p)
		checks[k] = err == nil
		ok = ok && err == nil
	}
	output(checks)
	if !ok {
		return errors.New("host prerequisites missing")
	}
	return nil
}
