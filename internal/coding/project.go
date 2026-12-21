// Package coding binds an MCP session to an explicitly approved source snapshot.
package coding

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lilong555/agentbox/internal/protocol"
	"golang.org/x/sys/unix"
)

type Source struct {
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	Editable bool   `json:"editable"`
}

type Manifest struct {
	Files []Source `json:"files"`
}

type document struct {
	Source
	base     string
	text     string
	revision int
}

// Project retains no directory descriptor or path to the original checkout.
// Only explicit edits to authorized documents survive run_command.
type Project struct {
	files map[string]*document
	names []string
	size  int
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// Open metadata first: opening a FIFO can block, and a device open can have
// side effects. Reopen the verified inode, never a second path lookup.
func readSource(root int, name string) ([]byte, error) {
	if !protocol.ValidPath(name) {
		return nil, errors.New("invalid path")
	}
	fd, err := unix.Openat2(root, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size > protocol.MaxFileBytes {
		return nil, errors.New("expected a single-link regular file within the byte limit")
	}
	f, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, protocol.MaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) != st.Size || !utf8.Valid(b) || bytes.ContainsRune(b, 0) {
		return nil, errors.New("expected stable UTF-8 text")
	}
	return b, nil
}

// Load checks the same manifest bytes it parses. A supervisor may pin the
// manifest across independent proposal and verification processes.
func Load(root string, manifest io.Reader, manifestSHA256 string) (*Project, error) {
	const maxManifest = 256 << 10
	data, err := io.ReadAll(io.LimitReader(manifest, maxManifest+1))
	if err != nil {
		return nil, err
	}
	if manifestSHA256 != "" && digest(data) != manifestSHA256 {
		return nil, errors.New("manifest digest mismatch")
	}
	var m Manifest
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if len(data) > maxManifest || d.Decode(&m) != nil || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid source manifest")
	}
	p, err := capture(root, m.Files)
	if err != nil {
		return nil, err
	}
	for _, src := range m.Files {
		if p.files[src.Path].SHA256 != src.SHA256 {
			return nil, fmt.Errorf("source %q changed", src.Path)
		}
	}
	return p, nil
}

// NewManifest records explicitly selected files. It uses the same descriptor
// checks and size limits as a later MCP session.
func NewManifest(root string, sources []Source) (Manifest, error) {
	p, err := capture(root, sources)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	for _, name := range p.names {
		m.Files = append(m.Files, p.files[name].Source)
	}
	return m, nil
}

func capture(root string, sources []Source) (*Project, error) {
	if len(sources) < 1 || len(sources) > protocol.MaxFiles {
		return nil, errors.New("invalid source count")
	}
	fd, err := unix.Open(root, unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_PATH, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	p := &Project{files: make(map[string]*document)}
	for _, src := range sources {
		if _, ok := p.files[src.Path]; ok {
			return nil, errors.New("duplicate source")
		}
		b, err := readSource(fd, src.Path)
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", src.Path, err)
		}
		src.SHA256 = digest(b)
		p.size += len(b)
		if p.size > protocol.MaxWorkspaceBytes {
			return nil, errors.New("workspace byte limit exceeded")
		}
		text := string(b)
		p.files[src.Path] = &document{Source: src, base: text, text: text, revision: 1}
		p.names = append(p.names, src.Path)
	}
	sort.Strings(p.names)
	return p, nil
}

type ListArgs struct {
	Prefix string `json:"prefix,omitempty" jsonschema:"Optional relative path prefix"`
}

type FileInfo struct {
	Path     string `json:"path"`
	Editable bool   `json:"editable"`
	Revision int    `json:"revision"`
	Bytes    int    `json:"bytes"`
}

type FileList struct {
	Files []FileInfo `json:"files"`
}

func (p *Project) list(a ListArgs) (FileList, error) {
	out := FileList{Files: []FileInfo{}}
	for _, name := range p.names {
		if strings.HasPrefix(name, a.Prefix) {
			f := p.files[name]
			out.Files = append(out.Files, FileInfo{name, f.Editable, f.revision, len(f.text)})
		}
	}
	return out, nil
}

type ReadArgs struct {
	Path  string `json:"path"`
	Start int    `json:"start,omitempty" jsonschema:"First line (1-based; default 1)"`
	Lines int    `json:"lines,omitempty" jsonschema:"Line count (default 80; maximum 200)"`
}

type FileText struct {
	Revision int    `json:"revision"`
	Text     string `json:"text"`
	Next     int    `json:"next" jsonschema:"Next line to read or 0 at end of file"`
}

func (p *Project) read(a ReadArgs) (FileText, error) {
	f := p.files[a.Path]
	if f == nil {
		return FileText{}, errors.New("file outside manifest")
	}
	if a.Start == 0 {
		a.Start = 1
	}
	if a.Lines == 0 {
		a.Lines = 80
	}
	if a.Start < 1 || a.Lines < 1 || a.Lines > 200 {
		return FileText{}, errors.New("invalid line range")
	}
	out := FileText{Revision: f.revision}
	var b strings.Builder
	line := 0
	for s := range strings.SplitAfterSeq(f.text, "\n") {
		line++
		if line < a.Start || len(s) == 0 {
			continue
		}
		if line-a.Start >= a.Lines || b.Len()+len(s) > 24<<10 {
			if b.Len() == 0 {
				return FileText{}, errors.New("line exceeds read limit")
			}
			out.Next = line
			break
		}
		b.WriteString(s)
	}
	out.Text = b.String()
	return out, nil
}

type SearchArgs struct {
	Query  string `json:"query" jsonschema:"Case-sensitive literal text"`
	Prefix string `json:"prefix,omitempty"`
}

type Match struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type Matches struct {
	Matches   []Match `json:"matches"`
	Truncated bool    `json:"truncated"`
}

func (p *Project) search(a SearchArgs) (Matches, error) {
	if len(a.Query) == 0 || len(a.Query) > 256 || strings.Contains(a.Query, "\n") {
		return Matches{}, errors.New("invalid search text")
	}
	out := Matches{Matches: []Match{}}
	for _, name := range p.names {
		if !strings.HasPrefix(name, a.Prefix) {
			continue
		}
		line := 0
		for s := range strings.SplitSeq(p.files[name].text, "\n") {
			line++
			if !strings.Contains(s, a.Query) {
				continue
			}
			if len(out.Matches) == 40 {
				out.Truncated = true
				return out, nil
			}
			if len(s) > 320 {
				s = strings.ToValidUTF8(s[:320], "") + "…"
			}
			out.Matches = append(out.Matches, Match{name, line, s})
		}
	}
	return out, nil
}

type EditArgs struct {
	Path     string `json:"path"`
	Revision int    `json:"revision" jsonschema:"Current file revision from read_file"`
	Old      string `json:"old" jsonschema:"Unique exact text to replace"`
	New      string `json:"new" jsonschema:"Replacement text"`
}

func (p *Project) edit(a EditArgs) (FileInfo, error) {
	f := p.files[a.Path]
	if f == nil || !f.Editable {
		return FileInfo{}, errors.New("file outside edit grant")
	}
	if a.Revision != f.revision {
		return FileInfo{}, errors.New("stale revision; read the file again")
	}
	if len(a.Old) == 0 || len(a.Old) > 32<<10 || len(a.New) > 32<<10 || strings.IndexByte(a.New, 0) >= 0 || !utf8.ValidString(a.New) {
		return FileInfo{}, errors.New("invalid replacement")
	}
	i := strings.Index(f.text, a.Old)
	if i < 0 || strings.Contains(f.text[i+1:], a.Old) {
		return FileInfo{}, errors.New("old text must match exactly once")
	}
	delta := len(a.New) - len(a.Old)
	if len(f.text)+delta > protocol.MaxFileBytes || p.size+delta > protocol.MaxWorkspaceBytes {
		return FileInfo{}, errors.New("edit exceeds byte limit")
	}
	f.text = f.text[:i] + a.New + f.text[i+len(a.Old):]
	f.revision++
	p.size += delta
	return FileInfo{a.Path, true, f.revision, len(f.text)}, nil
}

type Change struct {
	Path       string `json:"path"`
	BaseSHA256 string `json:"base_sha256"`
	Text       string `json:"text"`
}

type Changes struct {
	Files []Change `json:"files"`
}

type ChangesArgs struct {
	Original bool `json:"original,omitempty" jsonschema:"Return the approved pre-edit text of the same changed files instead of their current text."`
}

func (p *Project) changes(a ChangesArgs) (Changes, error) {
	out := Changes{Files: []Change{}}
	for _, name := range p.names {
		f := p.files[name]
		if !f.Editable || f.text == f.base {
			continue
		}
		text := f.text
		if a.Original {
			text = f.base
		}
		out.Files = append(out.Files, Change{name, f.SHA256, text})
	}
	return out, nil
}

func (p *Project) snapshot() protocol.Workspace {
	var w protocol.Workspace
	for _, name := range p.names {
		w.Files = append(w.Files, protocol.File{Path: name, Data: []byte(p.files[name].text)})
	}
	return w
}
