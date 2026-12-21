package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lilong555/agentbox/internal/coding"
)

func TestIssueAndUse(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"中文 sample.py", "test.py", "outside"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("contents"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := issue([]string{"-root", root, "-read", "test.py", "-edit", "中文 sample.py"}, &buf); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(buf.Bytes(), []byte("outside")) || bytes.Contains(buf.Bytes(), []byte("contents")) {
		t.Fatal(buf.String())
	}
	if _, err := coding.Load(root, bytes.NewReader(buf.Bytes()), ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "test.py"), []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := coding.Load(root, &buf, ""); err == nil {
		t.Fatal("accepted a stale manifest")
	}
	buf.Reset()
	if err := issue([]string{"-root", root, "-read", "test.py", "-edit", "test.py"}, &buf); err == nil || buf.Len() != 0 {
		t.Fatal(err, buf.String())
	}
}
