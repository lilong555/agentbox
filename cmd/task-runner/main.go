// task-runner is the trusted local gateway. Only serve exposes a socket.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"github.com/lilong555/agentbox/internal/client"
	"github.com/lilong555/agentbox/internal/task"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: task-runner init|issue|serve|inspect|revoke|approve|reject|deliver -config FILE")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	configPath := flags.String("config", "/etc/agentbox/tasks.json", "trusted configuration")
	actor := flags.String("actor", "", "authenticated principal for issue or review")
	ref := flags.String("dataset", "", "catalog reference to grant")
	id := flags.String("task", "", "task ID")
	expected := flags.String("digest", "", "reviewed report digest")
	ttl := flags.Duration("ttl", 15*time.Minute, "grant lifetime")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	raw, err := os.Open(*configPath)
	if err != nil {
		return err
	}
	defer raw.Close()
	dec := json.NewDecoder(raw)
	dec.DisallowUnknownFields()
	var cfg task.Config
	if err = dec.Decode(&cfg); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("trailing configuration data")
	}
	if err = cfg.Validate(); err != nil {
		return err
	}
	dsn := os.Getenv("AGENTBOX_TASK_DSN")
	if dsn == "" {
		return errors.New("AGENTBOX_TASK_DSN required")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(16)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	agent := client.New(cfg.AgentSocket)
	defer agent.Close()
	service := task.Service{DB: db, Config: cfg, Agent: agent}
	if args[0] == "serve" {
		return serve(ctx, &service)
	}
	timeout := 20 * time.Second
	if args[0] == "deliver" && *id == "" {
		timeout = 10 * time.Minute
	}
	ctx, done := context.WithTimeout(ctx, timeout)
	defer done()
	var result any
	switch args[0] {
	case "init":
		_, err = db.ExecContext(ctx, task.Schema)
	case "issue":
		result, err = service.Issue(ctx, *actor, *ref, *ttl)
	case "inspect":
		result, err = service.Inspect(ctx, *id)
	case "revoke":
		err = service.Revoke(ctx, *id)
	case "approve", "reject":
		err = service.Review(ctx, *id, *actor, *expected, args[0] == "approve")
	case "deliver":
		if *id == "" {
			result, err = service.DeliverPending(ctx)
		} else {
			result, err = service.Deliver(ctx, *id)
		}
	default:
		return errors.New("unknown command")
	}
	if err != nil {
		return err
	}
	if result != nil {
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	return nil
}

func serve(ctx context.Context, s *task.Service) error {
	socket := s.Config.Socket
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		conn, dialErr := net.DialTimeout("unix", socket, time.Second)
		if dialErr == nil {
			conn.Close()
			return errors.New("task socket is in use")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return dialErr
		}
		if err = os.Remove(socket); err != nil {
			return err
		}
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	if err = os.Chown(socket, -1, s.Config.SocketGroup); err != nil {
		return err
	}
	if err = os.Chmod(socket, 0660); err != nil {
		return err
	}
	srv := &http.Server{Handler: s.Handler(), ConnContext: task.PeerContext, ReadTimeout: 10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err = <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
