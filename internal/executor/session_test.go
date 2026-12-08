package executor

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/protocol"
)

func waitSession(t *testing.T, s *session) protocol.Session {
	t.Helper()
	select {
	case <-s.done:
		return s.snapshot()
	case <-time.After(5 * time.Second):
		s.cancel("test_timeout")
		t.Fatal("session did not terminate")
		return protocol.Session{}
	}
}
func sessionOutput(s *session) string {
	events, _, _ := s.after(0)
	var b strings.Builder
	for _, e := range events {
		b.Write(e.Data)
	}
	return b.String()
}
func TestStreamsAndExit(t *testing.T) {
	s, err := start("test", protocol.Start{Args: []string{"/bin/sh", "-c", "printf output; printf error >&2; exit 7"}, Dir: t.TempDir()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := waitSession(t, s)
	if info.ExitCode == nil || *info.ExitCode != 7 {
		t.Fatal(info)
	}
	out := sessionOutput(s)
	if !strings.Contains(out, "output") || !strings.Contains(out, "error") {
		t.Fatal(out)
	}
}
func TestCancellationAndTimeout(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprint(timeout), func(t *testing.T) {
			r := protocol.Start{Args: []string{"/bin/sh", "-c", "trap '' TERM; sleep 30 & wait"}, Dir: t.TempDir()}
			if timeout {
				r.TimeoutMS = 50
			}
			s, err := start("cancel", r, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !timeout {
				s.cancel("cancelled")
			}
			info := waitSession(t, s)
			if *info.ExitCode == 0 || info.Reason == "exited" {
				t.Fatal(info)
			}
		})
	}
}
func TestPersistentPTY(t *testing.T) {
	s, err := start("terminal", protocol.Start{Args: []string{"/bin/sh"}, PTY: true, Dir: t.TempDir()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.cancel("test_end")
	if err = s.write(protocol.Input{Type: "stdin", Data: []byte("export ANSWER=42\n")}); err != nil {
		t.Fatal(err)
	}
	if err = s.write(protocol.Input{Type: "resize", Rows: 40, Cols: 120}); err != nil {
		t.Fatal(err)
	}
	if err = s.write(protocol.Input{Type: "stdin", Data: []byte("echo result:$ANSWER; stty size; exit\n")}); err != nil {
		t.Fatal(err)
	}
	waitSession(t, s)
	out := sessionOutput(s)
	if !strings.Contains(out, "result:42") || !strings.Contains(out, "40 120") {
		t.Fatal(out)
	}
}
func TestBoundedReplayAndOutputLimit(t *testing.T) {
	s, err := start("flood", protocol.Start{Args: []string{"/bin/sh", "-c", "yes x"}, Dir: t.TempDir()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := waitSession(t, s)
	if info.Reason != "output_limit" {
		t.Fatal(info)
	}
	es, _, _ := s.after(0)
	if es[0].Type != "gap" {
		t.Fatal("missing replay gap")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bytes > historyBytes {
		t.Fatal(s.bytes)
	}
}
func TestRepeatedCallsReleaseDescriptors(t *testing.T) {
	before, _ := os.ReadDir("/proc/self/fd")
	for i := 0; i < 30; i++ {
		s, err := start(fmt.Sprint(i), protocol.Start{Args: []string{"/bin/true"}, Dir: t.TempDir()}, 0)
		if err != nil {
			t.Fatal(err)
		}
		waitSession(t, s)
	}
	after, _ := os.ReadDir("/proc/self/fd")
	if len(after) > len(before)+3 {
		t.Fatalf("fd growth %d -> %d", len(before), len(after))
	}
}

func TestPTYInputDeadlineAfterResize(t *testing.T) {
	s, err := start("blocked-input", protocol.Start{Args: []string{"/bin/sh", "-c", "stty raw -echo; printf ready; sleep 30"}, PTY: true, Dir: t.TempDir()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.cancel("test_end")
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(sessionOutput(s), "ready") {
		if time.Now().After(deadline) {
			t.Fatal("terminal not ready")
		}
		time.Sleep(time.Millisecond)
	}
	if err = s.write(protocol.Input{Type: "resize", Rows: 25, Cols: 81}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 128; i++ {
			if err := s.write(protocol.Input{Type: "stdin", Data: []byte(strings.Repeat("x", 8192))}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if !os.IsTimeout(err) {
			t.Fatalf("expected write deadline, got %v", err)
		}
	case <-time.After(4 * time.Second):
		s.cancel("blocked_input")
		t.Fatal("PTY write exceeded deadline")
	}
	s.cancel("test_end")
	waitSession(t, s)
}
