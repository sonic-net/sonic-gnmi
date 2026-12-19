// Package ipdenylist implements a source-address denylist for TCP requests.
package ipdenylist

import (
	"fmt"
	"net"
)

// Policy is immutable after construction. A nil policy allows all peers.
type Policy struct {
	networks []*net.IPNet
}

// New accepts IPv4 and IPv6 CIDRs. An empty list disables the policy; every
// entry must be a valid CIDR.
func New(cidrs []string) (*Policy, error) {
	if len(cidrs) == 0 {
		return nil, nil
	}
	policy := &Policy{networks: make([]*net.IPNet, 0, len(cidrs))}
	for _, entry := range cidrs {
		_, network, err := net.ParseCIDR(entry)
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
