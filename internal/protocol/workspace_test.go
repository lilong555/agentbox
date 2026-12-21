package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWorkspaceValidation(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "../x", "/abs", "a//b", "x/./a", "x/../b", ".git/hooks/update", "src/.GiT/a", "a\\b", "f\x00ile", strings.Repeat("d/", 16) + "x", strings.Repeat("x", 241)} {
		if ValidPath(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, files := range [][]File{nil, {{Path: "a"}, {Path: "a"}}, {{Path: "a/b/c"}, {Path: "a"}}, {{Path: "x", Data: make([]byte, MaxFileBytes+1)}}, make([]File, MaxFiles+1)} {
		if (Workspace{files}).Validate() == nil {
			t.Errorf("accepted invalid workspace of %d files", len(files))
		}
	}
	// Base64 and path overhead must fit the advertised HTTP bound.
	w := Workspace{}
	for i := range MaxWorkspaceBytes / MaxFileBytes {
		w.Files = append(w.Files, File{Path: strings.Repeat("a", i+1), Data: make([]byte, MaxFileBytes)})
	}
	if err := w.Validate(); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(w)
	if err != nil || len(b) > MaxWorkspaceJSON {
		t.Fatal(len(b), err)
	}
	w.Files = append(w.Files, File{Path: "extra", Data: []byte{0}})
	if w.Validate() == nil {
		t.Fatal("accepted oversized aggregate")
	}
}
