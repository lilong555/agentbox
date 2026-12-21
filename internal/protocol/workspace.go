package protocol

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

const (
	MaxFiles          = 512
	MaxFileBytes      = 512 << 10
	MaxWorkspaceBytes = 4 << 20
	MaxWorkspaceJSON  = 6 << 20
)

// Workspace is an upload of regular files into a pristine /work directory.
// File names are relative to the sandbox. The wire format has no host paths.
type Workspace struct {
	Files []File `json:"files"`
}

type File struct {
	Path string `json:"path"`
	Data []byte `json:"data"`
}

var fileName = regexp.MustCompile(`^[\p{L}\p{M}\p{N}_.+@/ -]+$`)

func ValidPath(name string) bool {
	if len(name) > 240 || name == "." || !fs.ValidPath(name) || !fileName.MatchString(name) || strings.Count(name, "/") >= 16 {
		return false
	}
	for _, p := range strings.Split(name, "/") {
		if strings.EqualFold(p, ".git") {
			return false
		}
	}
	return true
}

func (w Workspace) Validate() error {
	if len(w.Files) == 0 || len(w.Files) > MaxFiles {
		return fmt.Errorf("workspace requires 1..%d files", MaxFiles)
	}
	seen := make(map[string]bool, len(w.Files))
	total := 0
	for _, f := range w.Files {
		if !ValidPath(f.Path) || seen[f.Path] {
			return errors.New("invalid or duplicate workspace path")
		}
		seen[f.Path] = true
		total += len(f.Data)
		if len(f.Data) > MaxFileBytes || total > MaxWorkspaceBytes {
			return errors.New("workspace byte limit exceeded")
		}
	}
	for name := range seen {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return errors.New("workspace file conflicts with directory")
			}
		}
	}
	return nil
}
