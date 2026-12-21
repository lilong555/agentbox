package executor

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lilong555/agentbox/internal/protocol"
)

func TestOneSeedBeforeExecution(t *testing.T) {
	var w workspace
	files := protocol.Workspace{Files: []protocol.File{{Path: "dir/source", Data: []byte("sample")}}}
	root := t.TempDir()
	var success atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := w.seed(root, files)
			if err == nil {
				success.Add(1)
			} else if !errors.Is(err, errSealed) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	read, err := os.ReadFile(filepath.Join(root, "dir/source"))
	if err != nil || string(read) != "sample" || success.Load() != 1 || !w.seal() {
		t.Fatal(err, string(read), success.Load())
	}
	var used workspace
	if !used.seal() || !errors.Is(used.seed(root, files), errSealed) {
		t.Fatal("late upload")
	}
}

func TestFailedSeedStopsSessions(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "existing"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	files := protocol.Workspace{Files: []protocol.File{{Path: "partial"}, {Path: "existing"}}}
	var w workspace
	if w.seed(root, files) == nil || w.seal() {
		t.Fatal("partial upload became executable")
	}
	read, _ := os.ReadFile(filepath.Join(root, "existing"))
	if string(read) != "keep" || !errors.Is(w.seed(root, files), errSealed) {
		t.Fatal("retry overwrote file")
	}
}

func TestClosedStdin(t *testing.T) {
	req := protocol.Start{Args: []string{"/bin/sh", "-c", "cat; echo done"}, Dir: t.TempDir(), CloseStdin: true}
	s, err := start("stdin", req, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitSession(t, s)
	if sessionOutput(s) != "done\n" {
		t.Fatal(sessionOutput(s))
	}
	req.PTY = true
	if _, err := start("stdin", req, 0); err == nil {
		t.Fatal("closed PTY stdin")
	}
}
