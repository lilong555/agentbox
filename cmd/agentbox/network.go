package main

import (
	"errors"
	"flag"

	"github.com/lilong555/agentbox/internal/policy"
)

type networkFlags struct {
	mode  *string
	rules []policy.Rule
}

func addNetworkFlags(f *flag.FlagSet) *networkFlags {
	n := &networkFlags{mode: f.String("network", "", "disabled, allowlist, public or denylist; omitted inherits the configured default")}
	f.Func("allow-domain", "allow an exact domain or '*.example.com'; repeatable", func(v string) error { n.rules = append(n.rules, policy.Rule{Action: "allow", Target: v}); return nil })
	f.Func("deny-domain", "deny an exact domain or '*.example.com'; repeatable", func(v string) error { n.rules = append(n.rules, policy.Rule{Action: "deny", Target: v}); return nil })
	return n
}
func (n *networkFlags) spec() (*policy.Spec, error) {
	if *n.mode == "" {
		if len(n.rules) > 0 {
			return nil, errors.New("domain rules require --network")
		}
		return nil, nil
	}
	s := &policy.Spec{Mode: policy.Mode(*n.mode), Egress: n.rules}
	return s, s.Validate()
}
