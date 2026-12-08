// Package policy defines immutable per-sandbox egress policy. Address safety and
// protocol enforcement remain mandatory checks in the proxy for every mode.
package policy

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

type Mode string

const (
	Disabled  Mode = "disabled"
	Allowlist Mode = "allowlist"
	Public    Mode = "public"
	Denylist  Mode = "denylist"
)

type Rule struct {
	Action string `json:"action"`
	Target string `json:"target"`
}

// Spec uses explicit modes and ordered-independent rules. Deny always wins.
// *.example.com matches proper subdomains, including nested subdomains.
type Spec struct {
	Mode   Mode   `json:"mode"`
	Egress []Rule `json:"egress,omitempty"`
}

var labelRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

func ValidDomain(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) > 63 || !labelRE.MatchString(label) {
			return false
		}
	}
	return true
}

func (s Spec) Clone() Spec { s.Egress = slices.Clone(s.Egress); return s }

func (s Spec) Validate() error {
	switch s.Mode {
	case Disabled, Public:
		if len(s.Egress) > 0 {
			return fmt.Errorf("%s mode requires an empty egress rule list", s.Mode)
		}
	case Allowlist, Denylist:
	default:
		return fmt.Errorf("network mode must be disabled, allowlist, public or denylist")
	}
	if len(s.Egress) > 256 {
		return fmt.Errorf("network policy allows at most 256 rules")
	}
	for _, r := range s.Egress {
		if r.Action != "allow" && r.Action != "deny" {
			return fmt.Errorf("egress action must be allow or deny")
		}
		if s.Mode == Denylist && r.Action != "deny" {
			return fmt.Errorf("denylist mode accepts deny rules")
		}
		if !ValidDomain(strings.TrimPrefix(r.Target, "*.")) {
			return fmt.Errorf("invalid domain rule %q; use lowercase exact domains or *.example.com", r.Target)
		}
	}
	return nil
}

func (s Spec) Allows(host string) bool {
	if !ValidDomain(host) {
		return false
	}
	allowed := s.Mode == Public || s.Mode == Denylist
	if s.Mode != Allowlist && s.Mode != Public && s.Mode != Denylist {
		return false
	}
	for _, r := range s.Egress {
		match := host == r.Target
		if strings.HasPrefix(r.Target, "*.") {
			match = strings.HasSuffix(host, r.Target[1:])
		}
		if match {
			if r.Action == "deny" {
				return false
			}
			if r.Action == "allow" {
				allowed = true
			}
		}
	}
	return allowed
}

func AllowDomains(domains []string) Spec {
	s := Spec{Mode: Allowlist}
	for _, d := range domains {
		s.Egress = append(s.Egress, Rule{Action: "allow", Target: d})
	}
	return s
}
