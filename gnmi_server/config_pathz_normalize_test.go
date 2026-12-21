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

func keyedPath(elems ...*pb.PathElem) []*pb.Path {
	return []*pb.Path{{Elem: elems}}
}

func pe(name string, kv ...string) *pb.PathElem {
	e := &pb.PathElem{Name: name}
	if len(kv) > 0 {
		e.Key = map[string]string{}
	}
	for i := 0; i+1 < len(kv); i += 2 {
		e.Key[kv[i]] = kv[i+1]
	}
	return e
}

func subinterface(index string) []*pb.PathElem {
	return []*pb.PathElem{pe("interfaces"), pe("interface", "name", "Ethernet0"), pe("subinterfaces"), pe("subinterface", "index", index)}
}

func aclEntry(seq string) []*pb.PathElem {
	return []*pb.PathElem{pe("acl"), pe("acl-sets"), pe("acl-set", "name", "A", "type", "ACL_IPV4"), pe("acl-entries"), pe("acl-entry", "sequence-id", seq)}
}

func TestNormalizeOpenConfigPathTypedKeys(t *testing.T) {
	path := &pb.Path{Elem: subinterface("00")}
	if err := normalizeOpenConfigPath(path); err != nil {
		t.Fatal(err)
	}
	if got := path.Elem[3].Key["index"]; got != "0" {
		t.Errorf("uint32 key = %q, want 0", got)
	}
	if got := path.Elem[1].Key["name"]; got != "Ethernet0" {
		t.Errorf("string key = %q, want Ethernet0", got)
	}

	path = &pb.Path{Elem: []*pb.PathElem{pe("interfaces"), pe("interface", "name", "007")}}
	if err := normalizeOpenConfigPath(path); err != nil {
		t.Fatal(err)
	}
	if got := path.Elem[1].Key["name"]; got != "007" {
		t.Errorf("string key with leading zeros = %q, want it unchanged", got)
	}

	path = &pb.Path{Elem: aclEntry("010")}
	if err := normalizeOpenConfigPath(path); err != nil {
		t.Fatal(err)
	}
	if got := path.Elem[4].Key["sequence-id"]; got != "10" {
		t.Errorf("sequence-id = %q, want 10", got)
	}
	if got := path.Elem[2].Key["type"]; got != "ACL_IPV4" {
		t.Errorf("enum key = %q, want ACL_IPV4", got)
	}

	path = &pb.Path{Elem: []*pb.PathElem{pe("acl"), pe("acl-sets"), pe("acl-set", "name", "*", "type", "ACL_IPV4"), pe("acl-entries"), pe("acl-entry", "sequence-id", "*")}}
	if err := normalizeOpenConfigPath(path); err != nil {
		t.Fatalf("wildcard rule path: %v", err)
	}
	if path.Elem[2].Key["name"] != "*" || path.Elem[4].Key["sequence-id"] != "*" {
		t.Errorf("wildcards changed: %v %v", path.Elem[2].Key, path.Elem[4].Key)
	}

	path = &pb.Path{Elem: []*pb.PathElem{pe("system"), pe("cpus"), pe("cpu", "index", "ALL")}}
	if err := normalizeOpenConfigPath(path); err == nil {
		t.Error("union-typed key accepted without a canonical form")
	}
}

func TestNormalizeOpenConfigPathTypedKeyDeny(t *testing.T) {
	principals := map[string][]string{"cn": {"r"}}
	compile := func(denyPath string) *configpathz.Policy {
		rows := map[string]map[string]string{
			"permit": {"role": "r", "path": "/", "mode": "WRITE", "action": "PERMIT"},
			"deny":   {"role": "r", "path": denyPath, "mode": "WRITE", "action": "DENY"},
		}
		policy, err := configpathz.Compile(rows, principals, normalizeOpenConfigPath)
		if err != nil {
			t.Fatal(denyPath, err)
		}
		return policy
	}
	permits := func(policy *configpathz.Policy, prefix *pb.Path, elems []*pb.PathElem) bool {
		return policy.Permits("cn", prefix, keyedPath(elems...), pathz.Mode_MODE_WRITE)
	}

	sub := compile("/interfaces/interface[name=*]/subinterfaces/subinterface[index=0]")
	for _, index := range []string{"0", "00", "000"} {
		if permits(sub, nil, subinterface(index)) {
			t.Errorf("subinterface index=%s permitted", index)
		}
	}
	if !permits(sub, nil, subinterface("1")) || !permits(sub, nil, subinterface("01")) {
		t.Error("subinterface index=1 denied")
	}
	for _, index := range []string{"+0", " 0", "0x0", "0.0", "-0", "1e0", ""} {
		if permits(sub, nil, subinterface(index)) {
			t.Errorf("malformed index %q permitted", index)
		}
	}

	exact := compile("/interfaces/interface[name=Ethernet0]/subinterfaces/subinterface[index=00]")
	if permits(exact, nil, subinterface("0")) {
		t.Error("rule spelled index=00 did not deny index=0")
	}

	acl := compile("/acl/acl-sets/acl-set[name=A][type=ACL_IPV4]/acl-entries/acl-entry[sequence-id=10]")
	for _, seq := range []string{"10", "010", "0010"} {
		if permits(acl, nil, aclEntry(seq)) {
			t.Errorf("sequence-id=%s permitted", seq)
		}
	}
	if !permits(acl, nil, aclEntry("11")) {
		t.Error("sequence-id=11 denied")
	}

	mixed := compile("/acl/acl-sets/acl-set[name=*][type=ACL_IPV4]/acl-entries/acl-entry[sequence-id=010]")
	if permits(mixed, nil, aclEntry("10")) {
		t.Error("rule with a wildcard and a padded key did not deny sequence-id=10")
	}

	elems := aclEntry("010")
	prefix := &pb.Path{Elem: elems[:3]}
	if policy := acl; policy.Permits("cn", prefix, keyedPath(elems[3:]...), pathz.Mode_MODE_WRITE) {
		t.Error("prefix and relative path with sequence-id=010 permitted")
	}
	prefix = &pb.Path{Elem: elems[:5]}
	if acl.Permits("cn", prefix, keyedPath(pe("config")), pathz.Mode_MODE_WRITE) {
		t.Error("prefix carrying sequence-id=010 permitted a child path")
	}
}

func subinterfaceIP(family, ip string) []*pb.PathElem {
	return append(subinterface("0"), pe(family), pe("addresses"), pe("address", "ip", ip))
}

func TestNormalizeOpenConfigPathIPKeys(t *testing.T) {
	for family, tests := range map[string]map[string]string{
		"ipv6": {
			"2001:DB8::1":           "2001:db8::1",
			"2001:0db8:0:0:0:0:0:1": "2001:db8::1",
			"2001:db8::0:1":         "2001:db8::1",
			"2001:db8::1":           "2001:db8::1",
		},
		"ipv4": {"10.0.0.1": "10.0.0.1"},
	} {
		for in, want := range tests {
			path := &pb.Path{Elem: subinterfaceIP(family, in)}
			if err := normalizeOpenConfigPath(path); err != nil {
				t.Errorf("%s: %v", in, err)
			} else if got := path.Elem[6].Key["ip"]; got != want {
				t.Errorf("%s = %q, want %q", in, got, want)
			}
		}
	}
	for _, in := range []string{"", "x", "010.0.0.1", "fe80::1%eth0", "2001:db8::1/64"} {
		if err := normalizeOpenConfigPath(&pb.Path{Elem: subinterfaceIP("ipv6", in)}); err == nil {
			t.Errorf("ip=%q accepted", in)
		}
	}
	path := &pb.Path{Elem: subinterfaceIP("ipv6", "*")}
	if err := normalizeOpenConfigPath(path); err != nil || path.Elem[6].Key["ip"] != "*" {
		t.Errorf("wildcard ip: %v %v", err, path.Elem[6].Key)
	}
}

func TestNormalizeOpenConfigPathIPKeyDeny(t *testing.T) {
	principals := map[string][]string{"cn": {"r"}}
	compile := func(ip string) *configpathz.Policy {
		rows := map[string]map[string]string{
			"permit": {"role": "r", "path": "/", "mode": "READ", "action": "PERMIT"},
			"deny": {"role": "r", "mode": "READ", "action": "DENY",
				"path": "/interfaces/interface[name=Ethernet0]/subinterfaces/subinterface[index=0]/ipv6/addresses/address[ip=" + ip + "]"},
		}
		policy, err := configpathz.Compile(rows, principals, normalizeOpenConfigPath)
		if err != nil {
			t.Fatal(ip, err)
		}
		return policy
	}
	for _, rule := range []string{"2001:db8::1", "2001:DB8:0:0:0:0:0:1"} {
		policy := compile(rule)
		for _, ip := range []string{"2001:db8::1", "2001:DB8::1", "2001:0db8:0:0:0:0:0:1", "2001:db8:0:0:0:0:0:1", "2001:db8::0:1"} {
			if policy.Permits("cn", nil, keyedPath(subinterfaceIP("ipv6", ip)...), pathz.Mode_MODE_READ) {
				t.Errorf("rule %s: ip=%s permitted", rule, ip)
			}
		}
		if !policy.Permits("cn", nil, keyedPath(subinterfaceIP("ipv6", "2001:db8::2")...), pathz.Mode_MODE_READ) {
			t.Errorf("rule %s: ip=2001:db8::2 denied", rule)
		}
	}
	rows := map[string]map[string]string{
		"permit": {"role": "r", "path": "/", "mode": "READ", "action": "PERMIT"},
		"deny": {"role": "r", "mode": "READ", "action": "DENY",
			"path": "/interfaces/interface[name=Ethernet0]/subinterfaces/subinterface[index=0]/ipv4/addresses/address[ip=10.0.0.1]"},
	}
	policy, err := configpathz.Compile(rows, principals, normalizeOpenConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if policy.Permits("cn", nil, keyedPath(subinterfaceIP("ipv4", "10.0.0.1")...), pathz.Mode_MODE_READ) {
		t.Error("ipv4 deny ignored")
	}
	if _, err := configpathz.Compile(map[string]map[string]string{
		"deny": {"role": "r", "mode": "READ", "action": "DENY", "path": "/interfaces/interface[name=Ethernet0]/subinterfaces/subinterface[index=0]/ipv6/addresses/address[ip=fe80::1%eth0]"},
	}, principals, normalizeOpenConfigPath); err == nil {
		t.Error("rule with a zoned address compiled")
	}
}
