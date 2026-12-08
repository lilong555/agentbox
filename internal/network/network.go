package network

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var idRE = regexp.MustCompile(`^[a-f0-9]{16}$`)

func ValidID(id string) bool { return idRE.MatchString(id) }

type Network struct {
	Bin, State, Subnet string
	Port               int
}
type Attachment struct {
	IP        string
	Gateway   string
	Interface string
}

func NetNS(id string) string { return "/var/run/netns/ab-" + id }
func Table(id string) string { return "ab_" + id }
func command(ctx context.Context, stdin []byte, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...)
	c.Stdin = bytes.NewReader(stdin)
	b, err := c.CombinedOutput()
	if err != nil {
		return b, fmt.Errorf("%s %v: %w: %s", bin, args, err, strings.TrimSpace(string(b)))
	}
	return b, nil
}
func (n Network) config() []byte {
	v := map[string]any{"cniVersion": "1.0.0", "name": "agentbox", "type": "ptp", "ipMasq": false, "mtu": 1500, "ipam": map[string]any{"type": "host-local", "dataDir": filepath.Join(n.State, "ipam"), "ranges": []any{[]any{map[string]any{"subnet": n.Subnet}}}, "routes": []any{map[string]any{"dst": "0.0.0.0/0"}}}}
	b, _ := json.Marshal(v)
	return b
}
func (n Network) cni(ctx context.Context, action, id string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, filepath.Join(n.Bin, "ptp"))
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "CNI_COMMAND=" + action, "CNI_CONTAINERID=" + id, "CNI_NETNS=" + NetNS(id), "CNI_IFNAME=eth0", "CNI_PATH=" + n.Bin}
	c.Stdin = bytes.NewReader(n.config())
	b, err := c.CombinedOutput()
	if err != nil {
		return b, fmt.Errorf("CNI %s: %w: %s", action, err, b)
	}
	return b, nil
}
func (n Network) Setup(ctx context.Context, id string) (a Attachment, err error) {
	if !ValidID(id) {
		return a, errors.New("invalid sandbox id")
	}
	if _, err = command(ctx, nil, "ip", "netns", "add", "ab-"+id); err != nil {
		return
	}
	if _, err = command(ctx, nil, "ip", "-n", "ab-"+id, "link", "set", "lo", "up"); err != nil {
		return
	}
	var b []byte
	b, err = n.cni(ctx, "ADD", id)
	if err != nil {
		return
	}
	var result struct {
		Interfaces []struct {
			Name    string `json:"name"`
			Sandbox string `json:"sandbox"`
		} `json:"interfaces"`
		IPs []struct{ Address, Gateway string } `json:"ips"`
	}
	if err = json.Unmarshal(b, &result); err != nil {
		return
	}
	if len(result.IPs) != 1 {
		err = errors.New("CNI requires one IPv4 address")
		return
	}
	ip, _, e := net.ParseCIDR(result.IPs[0].Address)
	if e != nil || ip.To4() == nil {
		err = errors.New("invalid CNI address")
		return
	}
	a.IP = ip.String()
	a.Gateway = result.IPs[0].Gateway
	for _, i := range result.Interfaces {
		if i.Sandbox == "" {
			a.Interface = i.Name
			break
		}
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,15}$`).MatchString(a.Interface) || net.ParseIP(a.Gateway) == nil {
		err = errors.New("invalid CNI interface or gateway")
		return
	}
	// All rules are installed in one nft transaction before the sandbox starts.
	// AF_PACKET used by Netstack still crosses the host end of this veth pair.
	rules := fmt.Sprintf(`table inet %s {
 chain ingress { type filter hook input priority -20; policy accept;
  iifname %q ip saddr %s ip daddr %s tcp dport %d accept
  iifname %q counter drop
 }
 chain forward { type filter hook forward priority -20; policy accept;
  iifname %q counter drop
  oifname %q counter drop
 }
 chain output { type filter hook output priority -20; policy accept;
  oifname %q ct state established,related accept
  oifname %q counter drop
 }
}
`, Table(id), a.Interface, a.IP, a.Gateway, n.Port, a.Interface, a.Interface, a.Interface, a.Interface, a.Interface)
	_, err = command(ctx, []byte(rules), "nft", "-f", "-")
	return
}

func (n Network) Cleanup(ctx context.Context, id string) error {
	if !ValidID(id) {
		return errors.New("invalid sandbox id")
	}
	var errs []error
	// Keep the firewall in place until the veth is gone.
	if _, err := n.cni(ctx, "DEL", id); err != nil {
		errs = append(errs, err)
	}
	if _, err := os.Stat(NetNS(id)); err == nil {
		if _, err = command(ctx, nil, "ip", "netns", "delete", "ab-"+id); err != nil {
			errs = append(errs, err)
		}
	} else if !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if _, err := command(ctx, nil, "nft", "list", "table", "inet", Table(id)); err == nil {
		if _, err = command(ctx, nil, "nft", "delete", "table", "inet", Table(id)); err != nil {
			errs = append(errs, err)
		}
	} else if !strings.Contains(err.Error(), "No such file or directory") {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
