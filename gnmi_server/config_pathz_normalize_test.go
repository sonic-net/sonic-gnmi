package gnmi

import (
	"strings"
	"testing"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"github.com/sonic-net/sonic-gnmi/internal/configpathz"
)

func TestNormalizeOpenConfigPath(t *testing.T) {
	elem := func(names ...string) *pb.Path {
		p := &pb.Path{}
		for _, n := range names {
			p.Elem = append(p.Elem, &pb.PathElem{Name: n})
		}
		return p
	}
	for name, path := range map[string]*pb.Path{
		"target":           {Target: "t", Elem: elem("interfaces").Elem},
		"foreign origin":   {Origin: "sonic-db", Elem: elem("interfaces").Elem},
		"double qualifier": elem("a:b:c"),
		"unknown element":  elem("no-such-container"),
	} {
		if err := normalizeOpenConfigPath(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := normalizeOpenConfigPath(&pb.Path{Origin: "openconfig"}); err != nil {
		t.Errorf("empty path: %v", err)
	}
	path := elem("openconfig-interfaces:interfaces", "openconfig-interfaces:interface")
	if err := normalizeOpenConfigPath(path); err != nil {
		t.Fatal(err)
	}
	if got := path.Elem[1].Name; strings.Contains(got, ":") {
		t.Errorf("redundant module qualifier kept: %q", got)
	}
}

// The rows are the GNMI_PATHZ_RULE example in the HLD (section 9.3.3).
func TestHLDExampleRulesCompile(t *testing.T) {
	principals := map[string][]string{"client.example.com": {"reader"}}
	rows := map[string]map[string]string{
		"allow-interface-read": {"role": "reader", "origin": "openconfig", "path": "/interfaces/interface[name=*]", "mode": "READ", "action": "PERMIT"},
		"deny-interface-write": {"principal": "client.example.com", "path": "/interfaces/interface[name=Ethernet1/2/3]", "mode": "WRITE", "action": "DENY"},
	}
	policy, err := configpathz.Compile(rows, principals, normalizeOpenConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	iface := func(name string) []*pb.Path {
		return []*pb.Path{{Elem: []*pb.PathElem{{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": name}}}}}
	}
	if !policy.Permits("client.example.com", nil, iface("Ethernet0"), pathz.Mode_MODE_READ) {
		t.Error("READ of Ethernet0 denied")
	}
	if policy.Permits("client.example.com", nil, iface("Ethernet1/2/3"), pathz.Mode_MODE_WRITE) {
		t.Error("WRITE of Ethernet1/2/3 permitted")
	}

	rows["allow-interface-read"]["target"] = "default"
	if _, err := configpathz.Compile(rows, principals, normalizeOpenConfigPath); err == nil {
		t.Error("a rule with a target compiled")
	}
}
