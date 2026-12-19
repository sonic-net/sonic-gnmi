package ipdenylist

import (
	"net"
	"testing"
)

func TestNew(t *testing.T) {
	for _, value := range []string{"192.0.2.0", "192.0.2.0/33", "2001:db8::/129", "bad", ""} {
		t.Run(value, func(t *testing.T) {
			if policy, err := New([]string{"198.51.100.0/24", value}); err == nil || policy != nil {
				t.Fatalf("New(%q) = %v, %v; want error and no policy", value, policy, err)
			}
		})
	}
	for _, cidrs := range [][]string{nil, {}} {
		policy, err := New(cidrs)
		if err != nil || policy.Denies(nil) {
			t.Fatalf("empty policy should allow missing peer: %v", err)
		}
	}
}

func TestDenies(t *testing.T) {
	policy, err := New([]string{"192.0.2.0/24", "2001:db8::/32", "198.51.100.7/32", "2001:db9::1/128"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		ip   string
		want bool
	}{
		{"192.0.2.0", true},
		{"192.0.2.255", true},
		{"192.0.1.255", false},
		{"192.0.3.0", false},
		{"::ffff:192.0.2.8", true},
		{"::ffff:192.0.3.8", false},
		{"2001:db8::", true},
		{"2001:db8:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"2001:db9::", false},
		{"198.51.100.7", true},
		{"198.51.100.8", false},
		{"2001:db9::1", true},
		{"2001:db9::2", false},
	} {
		t.Run(tt.ip, func(t *testing.T) {
			addr := &net.TCPAddr{IP: net.ParseIP(tt.ip), Port: 12345}
			if got := policy.Denies(addr); got != tt.want {
				t.Fatalf("Denies(%v) = %t, want %t", addr, got, tt.want)
			}
		})
	}
	for _, addr := range []net.Addr{nil, (*net.TCPAddr)(nil), &net.TCPAddr{}, &net.TCPAddr{IP: net.IP{1, 2}}, &net.IPAddr{IP: net.ParseIP("203.0.113.1")}} {
		if !policy.Denies(addr) {
			t.Errorf("enabled policy allowed unknown peer %v", addr)
		}
	}
	if policy.Denies(&net.UnixAddr{Name: "gnmi.sock", Net: "unix"}) {
		t.Error("policy denied Unix socket peer")
	}
	for _, value := range []string{"0.0.0.0/0", "::/0"} {
		all, err := New([]string{value})
		if err != nil {
			t.Fatal(err)
		}
		ip := "203.0.113.7"
		if value == "::/0" {
			ip = "2001:db8::7"
		}
		if !all.Denies(&net.TCPAddr{IP: net.ParseIP(ip)}) {
			t.Errorf("%s did not deny %s", value, ip)
		}
	}
}
