package executor

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"sync"

	"github.com/lilong555/agentbox/internal/protocol"
)

// An upload is allowed exactly once, before the first session. No process
// controlled by the client can run concurrently with these privileged writes.
type workspace struct {
	mu     sync.Mutex
	sealed bool
	failed bool
}

func (s *workspace) seal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sealed = true
	return !s.failed
}

var errSealed = errors.New("workspace already initialized or used")

func (s *workspace) seed(root string, w protocol.Workspace) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return errSealed
	}
	s.sealed = true
	s.failed = true
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	for _, f := range w.Files {
		parent := path.Dir(f.Path)
		if parent != "." {
			if err := dir.MkdirAll(parent, 0770); err != nil {
				return err
			}
		}
		file, err := dir.OpenFile(f.Path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0660)
		if err != nil {
			return err
		}
		_, writeErr := file.Write(f.Data)
		err = file.Close()
		if writeErr != nil {
			return writeErr
		}
		if err != nil {
			return err
		}
	}
	s.failed = false
	return nil
}

func (s *Server) seed(w http.ResponseWriter, r *http.Request) {
	var files protocol.Workspace
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, protocol.MaxWorkspaceJSON))
	d.DisallowUnknownFields()
	if d.Decode(&files) != nil || d.Decode(new(any)) != io.EOF || files.Validate() != nil {
		http.Error(w, "invalid workspace", http.StatusBadRequest)
		return
	}
	if err := s.work.seed("/work", files); err != nil {
		if errors.Is(err, errSealed) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, "workspace initialization failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
