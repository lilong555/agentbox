package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lilong555/agentbox/internal/policy"
)

func TestNetworkDefaults(t *testing.T) {
	for _, tt := range []struct {
		json    string
		mode    policy.Mode
		allowed bool
		bad     bool
	}{
		{`{}`, policy.Allowlist, false, false},
		{`{"allowed_domains":["example.com"]}`, policy.Allowlist, true, false},
		{`{"network_policy":{"mode":"public"}}`, policy.Public, true, false},
		{`{"network_policy":{"mode":"disabled"}}`, policy.Disabled, false, false},
		{`{"network_policy":{"mode":"denylist","egress":[{"action":"deny","target":"example.com"}]}}`, policy.Denylist, false, false},
		{`{"allowed_domains":[],"network_policy":{"mode":"public"}}`, "", false, true},
		{`{"network_policy":{}}`, "", false, true},
		{`{"network_policy":{"mode":"public","egress":[{"action":"deny","target":"example.com"}]}}`, "", false, true},
		{`{"network_policy":{"mode":"public","unknown":true}}`, "", false, true},
	} {
		t.Run(tt.json, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(p, []byte(tt.json), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if tt.bad {
				if err == nil {
					t.Fatal("accepted invalid configuration")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			s := c.DefaultPolicy()
			if s.Mode != tt.mode || s.Allows("example.com") != tt.allowed {
				t.Fatal(s)
			}
		})
	}
}

func TestRuntimeConfiguration(t *testing.T) {
	c := Defaults()
	if c.RuntimeBackend != "runsc" {
		t.Fatal("legacy configuration changed backend")
	}
	c.RuntimeBackend = "containerd"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.ContainerdNamespace = "../moby"
	if c.Validate() == nil {
		t.Fatal("invalid namespace accepted")
	}
	c = Defaults()
	c.RuntimeBackend = "other"
	if c.Validate() == nil {
		t.Fatal("invalid backend accepted")
	}
}

func TestAdmissionConfig(t *testing.T) {
	for _, v := range []string{
		`{"create_concurrency":0}`, `{"create_concurrency":3,"max_sandboxes":2}`,
		`{"max_reserved":{"memory_bytes":-1}}`, `{"max_reserved":{"cpu_millis":-1}}`,
		`{"max_reserved":{"pids":-1}}`, `{"limits":{"cpu_millis":9223372036854775807}}`,
	} {
		p := filepath.Join(t.TempDir(), "config")
		if err := os.WriteFile(p, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Errorf("accepted %s", v)
		}
	}
}
