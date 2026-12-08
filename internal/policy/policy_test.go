package policy

import (
	"strings"
	"testing"
)

func TestPolicyModes(t *testing.T) {
	tests := []struct {
		name        string
		spec        Spec
		allow, deny []string
	}{
		{"disabled", Spec{Mode: Disabled}, nil, []string{"example.com", "api.example.com"}},
		{"empty_allowlist", Spec{Mode: Allowlist}, nil, []string{"example.com"}},
		{"public", Spec{Mode: Public}, []string{"example.com", "unknown.example.org"}, nil},
		{"allowlist", Spec{Mode: Allowlist, Egress: []Rule{{"allow", "example.com"}, {"allow", "*.example.org"}, {"deny", "private.example.org"}}}, []string{"example.com", "a.example.org", "a.b.example.org"}, []string{"example.org", "private.example.org", "example.com.evil.test", "example.org.evil.test", "badexample.org"}},
		{"denylist", Spec{Mode: Denylist, Egress: []Rule{{"deny", "example.com"}, {"deny", "*.blocked.test"}}}, []string{"api.example.com", "example.org", "blocked.test"}, []string{"example.com", "a.blocked.test", "a.b.blocked.test"}},
		{"deny_precedence", Spec{Mode: Allowlist, Egress: []Rule{{"deny", "example.com"}, {"allow", "example.com"}}}, nil, []string{"example.com"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.spec.Validate(); err != nil {
				t.Fatal(err)
			}
			for _, host := range tt.allow {
				if !tt.spec.Allows(host) {
					t.Errorf("denied %s", host)
				}
			}
			for _, host := range append(tt.deny, "127.0.0.1", "example.com.", "EXAMPLE.com", "example.com:80", "localhost", "bad..example.com") {
				if tt.spec.Allows(host) {
					t.Errorf("allowed %s", host)
				}
			}
		})
	}
}

func TestInvalidPolicies(t *testing.T) {
	bad := []Spec{{}, {Mode: "PUBLIC"}, {Mode: Disabled, Egress: []Rule{{"allow", "example.com"}}}, {Mode: Public, Egress: []Rule{{"deny", "example.com"}}}, {Mode: Denylist, Egress: []Rule{{"allow", "example.com"}}}, {Mode: Allowlist, Egress: []Rule{{"accept", "example.com"}}}}
	for _, d := range []string{"*", "*.127.0.0.1", "*example.com", "a.*.example.com", "https://example.com", "example.com/path", " example.com", "example.com ", "example.com.", "EXAMPLE.com", "localhost", "example..com", "-a.example.com", strings.Repeat("a", 64) + ".com"} {
		bad = append(bad, AllowDomains([]string{d}))
	}
	for _, spec := range bad {
		if spec.Validate() == nil {
			t.Errorf("accepted %+v", spec)
		}
	}
	s := AllowDomains([]string{"example.com"})
	copy := s.Clone()
	copy.Egress[0].Target = "other.example"
	if !s.Allows("example.com") {
		t.Fatal("policy aliases caller rules")
	}
}
