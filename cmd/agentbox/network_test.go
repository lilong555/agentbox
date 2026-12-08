package main

import (
	"flag"
	"testing"
)

func TestNetworkFlags(t *testing.T) {
	for _, tt := range []struct {
		args         []string
		bad, inherit bool
	}{
		{nil, false, true},
		{[]string{"--network", "public"}, false, false},
		{[]string{"--network", "disabled"}, false, false},
		{[]string{"--network", "allowlist", "--allow-domain", "example.com", "--allow-domain", "*.example.org", "--deny-domain", "private.example.org"}, false, false},
		{[]string{"--network", "denylist", "--deny-domain", "*.example.com"}, false, false},
		{[]string{"--allow-domain", "example.com"}, true, false},
		{[]string{"--network", "public", "--deny-domain", "example.com"}, true, false},
	} {
		f := flag.NewFlagSet("test", flag.ContinueOnError)
		n := addNetworkFlags(f)
		if err := f.Parse(tt.args); err != nil {
			t.Fatal(err)
		}
		spec, err := n.spec()
		if (err != nil) != tt.bad {
			t.Fatalf("%v: %v", tt.args, err)
		}
		if !tt.bad && (spec == nil) != tt.inherit {
			t.Fatal("inheritance mismatch")
		}
	}
}
