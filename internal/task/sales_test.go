package task

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestVerifiedSales(t *testing.T) {
	data := Dataset{Tenant: "a", Region: "east", Path: filepath.Join(t.TempDir(), "input.csv")}
	const source = "tenant,region,quarter,amount_fen\na,east,Q2,0\na,west,Q3,99\nb,east,Q3,88\na,east,Q3,-1\n"
	if err := os.WriteFile(data.Path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := loadInput(data)
	if err != nil {
		t.Fatal(err)
	}
	if string(input.csv) != "region,quarter,amount_fen\neast,Q2,0\neast,Q3,-1\n" || input.totals.Growth != nil {
		t.Fatal("bad scope or zero baseline")
	}
	const valid = `{"q2_fen":0,"q3_fen":-1,"rows":2}`
	if !input.totals.matches([]byte(valid)) {
		t.Fatal("valid result rejected")
	}
	for _, bad := range []string{
		valid + valid,
		`{"rows":2,"q2_fen":0,"q3_fen":-1,"details":[]}`,
		`{"rows":2,"q2_fen":0,"q3_fen":-1,"rows":2}`,
		`{"rows":2,"q2_fen":null,"q3_fen":-1}`,
		`{"rows":2,"q2_fen":0}`,
	} {
		if input.totals.matches([]byte(bad)) {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestRejectSpecialInput(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadInput(Dataset{Path: fifo}); err == nil {
		t.Fatal("accepted FIFO")
	}
}
