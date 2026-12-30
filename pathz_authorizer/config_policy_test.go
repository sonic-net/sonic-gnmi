package pathz_authorizer

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"testing"

	gnmi "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
)

func TestVerifiedCommonName(t *testing.T) {
	verified := &x509.Certificate{Subject: pkix.Name{CommonName: "Verified"}, DNSNames: []string{"not-the-cn"}}
	unverified := &x509.Certificate{Subject: pkix.Name{CommonName: "Unverified"}}
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{unverified}}
	if got := VerifiedCommonName(state); got != "" {
		t.Fatalf("unverified CN accepted: %q", got)
	}
	state.VerifiedChains = [][]*x509.Certificate{{verified, unverified}}
	if got := VerifiedCommonName(state); got != "Verified" {
		t.Fatalf("CN = %q, want exact verified leaf CN", got)
	}
}

func TestConfigPolicyDecisions(t *testing.T) {
	principals := map[string][]string{"reader": {"ops"}, "writer": {"ops"}}
	rows := map[string]map[string]string{
		"read":  {"role": "ops", "origin": "openconfig", "path": "/interfaces/interface[name=*]", "mode": "READ", "action": "PERMIT"},
		"deny":  {"principal": "reader", "path": "/interfaces/interface[name=eth0]/secret", "mode": "READ", "action": "DENY"},
		"write": {"principal": "writer", "path": "/interfaces/interface[name=eth0]/description", "mode": "WRITE", "action": "PERMIT"},
	}
	prefix := &gnmi.Path{Origin: "openconfig", Elem: []*gnmi.PathElem{{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "eth0"}}}}
	for _, test := range []struct {
		name, cn, leaf string
		mode           pathz.Mode
		want           bool
	}{
		{"role read and prefix", "reader", "description", pathz.Mode_MODE_READ, true},
		{"explicit deny", "reader", "secret", pathz.Mode_MODE_READ, false},
		{"deny subtree with protected child", "reader", "", pathz.Mode_MODE_READ, false},
		{"default deny for another mode", "reader", "description", pathz.Mode_MODE_WRITE, false},
		{"direct principal write", "writer", "description", pathz.Mode_MODE_WRITE, true},
		{"unlisted CN", "other", "secret", pathz.Mode_MODE_READ, true},
		{"missing CN", "", "description", pathz.Mode_MODE_READ, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy, err := CompileConfigPolicy(rows, principals, nil)
			if err != nil {
				t.Fatal(err)
			}
			path := &gnmi.Path{}
			if test.leaf != "" {
				path.Elem = []*gnmi.PathElem{{Name: test.leaf}}
			}
			if got := policy.Permits(test.cn, prefix, []*gnmi.Path{path}, test.mode); got != test.want {
				t.Errorf("Permits = %v, want %v", got, test.want)
			}
		})
	}
}

func TestConfigPolicyUpdate(t *testing.T) {
	principals := map[string][]string{"client": {"demo"}}
	row := map[string]string{"principal": "client", "path": "/", "mode": "READ", "action": "PERMIT"}
	rows := map[string]map[string]string{"r": row}
	path := []*gnmi.Path{{}}
	old, err := CompileConfigPolicy(rows, principals, nil)
	if err != nil {
		t.Fatal(err)
	}
	row["action"] = "DENY"
	next, err := CompileConfigPolicy(rows, principals, nil)
	if err != nil || next.Permits("client", nil, path, pathz.Mode_MODE_READ) || !old.Permits("client", nil, path, pathz.Mode_MODE_READ) {
		t.Fatalf("update did not replace the decision without mutating the old snapshot: %v", err)
	}
	row["path"] = "/interfaces/interface[name=eth0][name=eth1]"
	if _, err := CompileConfigPolicy(rows, principals, nil); err == nil {
		t.Fatal("invalid update accepted")
	}
	empty, err := CompileConfigPolicy(nil, nil, nil)
	if err != nil || !empty.Permits("", nil, path, pathz.Mode_MODE_READ) {
		t.Fatalf("empty table must preserve baseline access: %v", err)
	}
}
