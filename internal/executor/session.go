package executor

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/lilong555/agentbox/internal/protocol"
	"golang.org/x/sys/unix"
)

const historyBytes = 1 << 20
const maxOutputBytes = 32 << 20

type session struct {
	mu         sync.Mutex
	inputMu    sync.Mutex
	info       protocol.Session
	cmd        *exec.Cmd
	input      io.WriteCloser
	terminal   *os.File
	events     []protocol.Event
	bytes      int
	total      int
	notify     chan struct{}
	done       chan struct{}
	cancelOnce sync.Once
	uid        uint32
}

func (s *session) emit(e protocol.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.LastSeq++
	e.Seq = s.info.LastSeq
	s.events = append(s.events, e)
	s.bytes += len(e.Data) + 128
	for s.bytes > historyBytes && len(s.events) > 1 {
		s.bytes -= len(s.events[0].Data) + 128
		s.events[0] = protocol.Event{}
		s.events = s.events[1:]
	}
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *session) snapshot() protocol.Session { s.mu.Lock(); defer s.mu.Unlock(); return s.info }

func (s *session) after(seq uint64) ([]protocol.Event, <-chan struct{}, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []protocol.Event
	if len(s.events) > 0 && seq < s.events[0].Seq-1 {
		result = append(result, protocol.Event{Type: "gap", Seq: s.events[0].Seq - 1, Reason: "replay buffer exceeded"})
	}
	for _, e := range s.events {
		if e.Seq > seq {
			result = append(result, e)
		}
	}
	return result, s.notify, s.info.Done
}

type output struct {
	s      *session
	stream string
}

func (o output) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		k := min(len(b), 16<<10)
		o.s.mu.Lock()
		o.s.total += k
		over := o.s.total > maxOutputBytes
		o.s.mu.Unlock()
		if over {
			o.s.cancel("output_limit")
			return 0, errors.New("output quota exceeded")
		}
		o.s.emit(protocol.Event{Type: "output", Stream: o.stream, Data: append([]byte(nil), b[:k]...)})
		b = b[k:]
	}
	return n, nil
}

func start(id string, r protocol.Start, uid uint32) (*session, error) {
	if len(r.Args) == 0 || len(r.Args) > 256 || r.TimeoutMS < 0 || r.TimeoutMS > 3600000 {
		return nil, errors.New("invalid args or timeout")
	}
	if r.CloseStdin && r.PTY {
		return nil, errors.New("closed stdin requires a non-PTY command")
	}
	if r.Dir == "" {
		r.Dir = "/work"
	}
	if !strings.HasPrefix(r.Dir, "/") {
		return nil, errors.New("directory must be absolute")
	}
	if r.TimeoutMS == 0 {
		r.TimeoutMS = 300000
	}
	if r.Rows == 0 {
		r.Rows = 24
	}
	if r.Cols == 0 {
		r.Cols = 80
	}
	if r.Rows > 500 || r.Cols > 500 {
		return nil, errors.New("invalid terminal size")
	}
	env := map[string]string{"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": "/work", "LANG": "C.UTF-8", "TERM": "xterm-256color"}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	for k, v := range r.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) || len(k)+len(v) > 8192 {
			return nil, errors.New("invalid environment")
		}
		env[k] = v
	}
	cmd := exec.Command(r.Args[0], r.Args[1:]...)
	cmd.Dir = r.Dir
	cmd.WaitDelay = time.Second
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	s := &session{info: protocol.Session{ID: id, PTY: r.PTY, CreatedAt: time.Now().UTC()}, cmd: cmd, uid: uid, notify: make(chan struct{}), done: make(chan struct{})}
	attrs := &syscall.SysProcAttr{}
	if uid != 0 {
		attrs.Credential = &syscall.Credential{Uid: uid, Gid: 65532, Groups: []uint32{65532}}
	}
	var readerDone chan struct{}
	if r.PTY {
		attrs.Setsid = true
		attrs.Setctty = true
		f, err := pty.StartWithAttrs(cmd, &pty.Winsize{Rows: r.Rows, Cols: r.Cols}, attrs)
		if err != nil {
			return nil, err
		}
		// Fd() switches os.File to blocking mode; duplicate it and register a
		// nonblocking descriptor with Go's poller so deadlines and Close interrupt IO.
		fd, dupErr := syscall.Dup(int(f.Fd()))
		if dupErr != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			f.Close()
			return nil, dupErr
		}
		syscall.CloseOnExec(fd)
		if err = syscall.SetNonblock(fd, true); err != nil {
			syscall.Close(fd)
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			f.Close()
			return nil, err
		}
		f.Close()
		f = os.NewFile(uintptr(fd), "pty-master")
		s.terminal = f
		s.input = f
		readerDone = make(chan struct{})
		go func() { _, _ = io.Copy(output{s, "pty"}, f); close(readerDone) }()
	} else {
		attrs.Setpgid = true
		cmd.SysProcAttr = attrs
		cmd.Stdout = output{s, "stdout"}
		cmd.Stderr = output{s, "stderr"}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		s.input = stdin
		if err = cmd.Start(); err != nil {
			stdin.Close()
			return nil, err
		}
		if r.CloseStdin {
			_ = stdin.Close()
		}
	}
	s.mu.Lock()
	s.info.PID = cmd.Process.Pid
	s.mu.Unlock()
	s.emit(protocol.Event{Type: "started"})
	go func() {
		err := cmd.Wait()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if uid != 0 {
			for range 20 {
				if killUID(uid) == 0 {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
		}
		if readerDone != nil {
			select {
			case <-readerDone:
			case <-time.After(300 * time.Millisecond):
			}
			_ = s.terminal.Close()
			<-readerDone
		}
		_ = s.input.Close()
		code := 0
		if err != nil {
			code = 1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					code = 128 + int(ws.Signal())
				}
			}
		}
		s.mu.Lock()
		reason := s.info.Reason
		if reason == "" {
			reason = "exited"
		}
		s.info.ExitCode = &code
		s.info.Reason = reason
		s.mu.Unlock()
		s.emit(protocol.Event{Type: "exit", Code: &code, Reason: reason})
		s.mu.Lock()
		s.info.Done = true
		close(s.notify)
		s.notify = make(chan struct{})
		s.mu.Unlock()
		close(s.done)
	}()
	go func() {
		timer := time.NewTimer(time.Duration(r.TimeoutMS) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			s.cancel("timeout")
		case <-s.done:
		}
	}()
	return s, nil
}

func (s *session) cancel(reason string) {
	s.cancelOnce.Do(func() {
		s.mu.Lock()
		if s.info.Done {
			s.mu.Unlock()
			return
		}
		s.info.Reason = reason
		pid := s.cmd.Process.Pid
		s.mu.Unlock()
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		go func() {
			select {
			case <-s.done:
			case <-time.After(300 * time.Millisecond):
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				if s.uid != 0 {
					killUID(s.uid)
				}
			}
		}()
	})
}

// Each session gets a unique, unprivileged UID. UID sweeps also collect children
// that detached with setsid or double-forked after their original parent exited.
func killUID(uid uint32) int {
	entries, _ := os.ReadDir("/proc")
	count := 0
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/status")
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "Uid:") {
				f := strings.Fields(line)
				n, _ := strconv.ParseUint(f[1], 10, 32)
				if uint32(n) == uid {
					count++
					_ = syscall.Kill(pid, syscall.SIGKILL)
					var status syscall.WaitStatus
					_, _ = syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
				}
				break
			}
		}
	}
	return count
}

func (s *session) write(r protocol.Input) error {
	s.inputMu.Lock()
	defer s.inputMu.Unlock()
	if s.snapshot().Done {
		return errors.New("session finished")
	}
	switch r.Type {
	case "stdin":
		if len(r.Data) > 32<<10 {
			return errors.New("input frame too large")
		}
		if f, ok := s.input.(*os.File); ok {
			_ = f.SetWriteDeadline(time.Now().Add(2 * time.Second))
		}
		_, err := s.input.Write(r.Data)
		return err
	case "resize":
		if s.terminal == nil || r.Rows == 0 || r.Cols == 0 || r.Rows > 500 || r.Cols > 500 {
			return errors.New("invalid resize")
		}
		raw, err := s.terminal.SyscallConn()
		if err != nil {
			return err
		}
		var resizeErr error
		if err = raw.Control(func(fd uintptr) {
			resizeErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: r.Rows, Col: r.Cols})
		}); err != nil {
			return err
		}
		return resizeErr
	case "eof":
		if s.terminal != nil {
			_, err := s.input.Write([]byte{4})
			return err
		}
		return s.input.Close()
	case "signal":
		var sig syscall.Signal
		switch r.Signal {
		case "INT":
			sig = syscall.SIGINT
		case "TERM":
			s.cancel("cancelled")
			return nil
		case "KILL":
			sig = syscall.SIGKILL
		default:
			return errors.New("signal must be INT, TERM or KILL")
		}
		return syscall.Kill(-s.cmd.Process.Pid, sig)
	default:
		return fmt.Errorf("unknown input type")
	}
}
