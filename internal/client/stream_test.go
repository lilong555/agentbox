package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/protocol"
)

func streamClient(t *testing.T, events http.HandlerFunc) *Client {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "test.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /session/events", events)
	mux.HandleFunc("POST /session/input", func(w http.ResponseWriter, r *http.Request) {
		var frame protocol.Input
		if err := json.NewDecoder(r.Body).Decode(&frame); err != nil || len(frame.Data) > 32<<10 {
			t.Errorf("invalid frame: %v, size %d", err, len(frame.Data))
		}
		w.WriteHeader(http.StatusNoContent)
	})
	server := &http.Server{Handler: mux}
	go server.Serve(ln)
	client := New(socket)
	t.Cleanup(func() { client.Close(); server.Close() })
	return client
}

func TestRunStreamResume(t *testing.T) {
	var calls atomic.Int32
	client := streamClient(t, func(w http.ResponseWriter, r *http.Request) {
		cursor := r.URL.Query().Get("after")
		if calls.Add(1) == 1 && cursor == "0" {
			fmt.Fprintln(w, `{"seq":1,"type":"started"}`)
			fmt.Fprintln(w, `{"seq":2,"type":"output","stream":"stdout","data":"YQ=="}`)
			fmt.Fprint(w, `{"seq":3`)
			return
		}
		if cursor != "2" {
			t.Errorf("resume cursor %q", cursor)
		}
		fmt.Fprintln(w, `{"seq":2,"type":"output","stream":"stdout","data":"YQ=="}`)
		fmt.Fprintln(w, `{"seq":3,"type":"output","stream":"stderr","data":"WA=="}`)
		fmt.Fprintln(w, `{"seq":4,"type":"output","stream":"stdout","data":"Yg=="}`)
		fmt.Fprintln(w, `{"seq":5,"type":"exit","code":0,"reason":"exited"}`)
	})
	out, exit, err := client.RunStream(context.Background(), "/session", make([]byte, 64000), 2)
	if err != nil || calls.Load() != 2 || string(out) != "ab" || exit.Seq != 5 {
		t.Fatalf("got %q, %#v, %v", out, exit, err)
	}
}

func TestRunStreamFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, event string
		want        error
	}{
		{"gap", `{"seq":1,"type":"gap"}`, ErrIncomplete},
		{"missing frame", `{"seq":3,"type":"exit","code":0,"reason":"exited"}`, ErrIncomplete},
		{"truncated", `{"seq":1,"type":"started"}`, ErrIncomplete},
		{"limit", `{"seq":1,"type":"output","stream":"stdout","data":"YWI="}`, ErrOutputLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := streamClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, tc.event) })
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			out, _, err := client.RunStream(ctx, "/session", nil, 1)
			if !errors.Is(err, tc.want) || out != nil {
				t.Fatalf("unexpected output/error: %q %v", out, err)
			}
		})
	}
}
