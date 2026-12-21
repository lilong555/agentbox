package coding

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lilong555/agentbox/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/unix"
)

func load(root string, sources ...Source) (*Project, error) {
	data, _ := json.Marshal(Manifest{Files: sources})
	return Load(root, bytes.NewReader(data), "")
}

func TestManifestPinnedAcrossReviews(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("code"), 0600); err != nil {
		t.Fatal(err)
	}
	m := Manifest{Files: []Source{{Path: "a", SHA256: digest([]byte("code"))}}}
	data, _ := json.Marshal(m)
	pin := digest(data)
	if _, err := Load(root, bytes.NewReader(data), pin); err != nil {
		t.Fatal(err)
	}
	m.Files[0].Editable = true
	changed, _ := json.Marshal(m)
	if _, err := Load(root, bytes.NewReader(changed), pin); err == nil {
		t.Fatal("accepted new edit permissions during verification")
	}
}

func TestInputRestrictions(t *testing.T) {
	root := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.Mkdir(filepath.Join(root, "src"), 0700))
	check(os.WriteFile(filepath.Join(root, "src/app"), []byte("text"), 0600))
	check(os.Symlink("src/app", filepath.Join(root, "filelink")))
	check(os.Symlink("src", filepath.Join(root, "dirlink")))
	check(os.WriteFile(filepath.Join(root, "hard1"), []byte("text"), 0600))
	check(os.Link(filepath.Join(root, "hard1"), filepath.Join(root, "hard2")))
	check(unix.Mkfifo(filepath.Join(root, "pipe"), 0600))
	check(os.WriteFile(filepath.Join(root, "huge"), bytes.Repeat([]byte("a"), protocol.MaxFileBytes+1), 0600))
	check(os.WriteFile(filepath.Join(root, "binary"), []byte("ab\x00cd"), 0600))
	check(os.WriteFile(filepath.Join(root, "invalid"), []byte{0xff}, 0600))
	fd, err := unix.Open(root, unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_PATH, 0)
	check(err)
	defer unix.Close(fd)
	for _, name := range []string{"../app", "/etc/hosts", "dirlink/app", "filelink", "hard2", "pipe", "src", "huge", "binary", "invalid", "absent"} {
		if _, err := readSource(fd, name); err == nil {
			t.Errorf("read %s", name)
		}
	}
	s := Source{"src/app", digest([]byte("text")), true}
	if _, err := load(root, s, s); err == nil {
		t.Fatal("duplicate path")
	}
	s.SHA256 = digest([]byte("stale"))
	if _, err := load(root, s); err == nil {
		t.Fatal("stale grant")
	}
	if _, err := Load(root, strings.NewReader(`{"files":[]} {}`), ""); err == nil {
		t.Fatal("trailing JSON")
	}
}

func exampleProject(t *testing.T) *Project {
	t.Helper()
	root := t.TempDir()
	input := []byte("one\ntwo\nthree\n")
	for _, name := range []string{"code", "test"} {
		if err := os.WriteFile(filepath.Join(root, name), input, 0600); err != nil {
			t.Fatal(err)
		}
	}
	p, err := load(root, Source{"code", digest(input), true}, Source{"test", digest(input), false})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "code"), []byte("late change"), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSnapshotEdits(t *testing.T) {
	p := exampleProject(t)
	before := p.snapshot()
	part, err := p.read(ReadArgs{"code", 2, 1})
	if err != nil || part.Text != "two\n" || part.Next != 3 || part.Revision != 1 {
		t.Fatal(part, err)
	}
	found, err := p.search(SearchArgs{"three", "c"})
	if err != nil || len(found.Matches) != 1 || found.Matches[0].Line != 3 {
		t.Fatal(found, err)
	}
	for _, a := range []EditArgs{{"test", 1, "one", "new"}, {"missing", 1, "one", "new"}, {"code", 2, "one", "new"}, {"code", 1, "", "new"}, {"code", 1, "e", "new"}} {
		if _, err := p.edit(a); err == nil {
			t.Error(a)
		}
	}
	edit := EditArgs{"code", 1, "two", "second"}
	if _, err := p.edit(edit); err != nil {
		t.Fatal(err)
	}
	if _, err := p.edit(edit); err == nil {
		t.Fatal("accepted stale edit")
	}
	changes, _ := p.changes(ChangesArgs{})
	if len(changes.Files) != 1 || changes.Files[0].Text != "one\nsecond\nthree\n" || changes.Files[0].BaseSHA256 != digest(before.Files[0].Data) {
		t.Fatal(changes)
	}
	base, _ := p.changes(ChangesArgs{Original: true})
	if len(base.Files) != 1 || base.Files[0].Path != "code" || base.Files[0].Text != string(before.Files[0].Data) ||
		base.Files[0].BaseSHA256 != changes.Files[0].BaseSHA256 {
		t.Fatal(base)
	}
	if _, err := p.edit(EditArgs{"code", 2, "second", "two"}); err != nil {
		t.Fatal(err)
	}
	for _, original := range []bool{true, false} {
		if diff, _ := p.changes(ChangesArgs{Original: original}); len(diff.Files) != 0 {
			t.Fatal("reverted edit exported")
		}
	}
}

func TestMCPWithOfficialClient(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	server := Server(ctx, exampleProject(t), Runner{})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	c := mcp.NewClient(&mcp.Implementation{Name: "task", Version: "1"}, nil)
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 6 {
		t.Fatal(list, err)
	}
	call := func(name string, arg any, wantError bool) {
		t.Helper()
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arg})
		if err != nil || result.IsError != wantError {
			t.Fatal(name, result, err)
		}
	}
	call("read_file", ReadArgs{Path: "../x"}, true)
	call("replace_text", EditArgs{"code", 1, "one", "first"}, false)
	for i := 2; i < callBudget; i++ {
		call("list_files", ListArgs{}, false)
	}
	call("search", SearchArgs{Query: "first"}, true)
	call("changes", struct{}{}, false)
	call("changes", ChangesArgs{Original: true}, false)
}
