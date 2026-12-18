// Package ipdenylist implements a source-address denylist for TCP requests.
package ipdenylist

import (
	"fmt"
	"net"
	"strings"
)

// Policy is immutable after parsing. A nil policy allows all peers.
type Policy struct {
	networks []*net.IPNet
}

// Parse accepts comma-separated IPv4 and IPv6 CIDRs. Empty input disables the
// policy; invalid entries, including empty entries in a list, are errors.
func Parse(value string) (*Policy, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	policy := &Policy{}
	for _, entry := range strings.Split(value, ",") {
		_, network, err := net.ParseCIDR(strings.TrimSpace(entry))
		if err != nil {
			return nil, fmt.Errorf("invalid source CIDR %q: %w", entry, err)
		}
		policy.networks = append(policy.networks, network)
	}
	return policy, nil
}

// Denies reports whether a peer is blocked. Unix sockets have no source IP and
// are unaffected. An enabled policy denies missing or unsupported peer addresses.
func (p *Policy) Denies(addr net.Addr) bool {
	if p == nil || len(p.networks) == 0 {
		return false
	}
	switch addr := addr.(type) {
	case *net.UnixAddr:
		return addr == nil
	case *net.TCPAddr:
		if addr == nil || addr.IP.To16() == nil {
			return true
		}
		for _, network := range p.networks {
			if network.Contains(addr.IP) {
				return true
			}
		}
		return false
	default:
		return true
	}
}
