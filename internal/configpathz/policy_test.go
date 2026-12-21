package configpathz

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"strings"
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
			policy, err := Compile(rows, principals, nil)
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
	old, err := Compile(rows, principals, nil)
	if err != nil {
		t.Fatal(err)
	}
	row["action"] = "DENY"
	next, err := Compile(rows, principals, nil)
	if err != nil || next.Permits("client", nil, path, pathz.Mode_MODE_READ) || !old.Permits("client", nil, path, pathz.Mode_MODE_READ) {
		t.Fatalf("update did not replace the decision without mutating the old snapshot: %v", err)
	}
	row["path"] = "/interfaces/interface[name=eth0][name=eth1]"
	if _, err := Compile(rows, principals, nil); err == nil {
		t.Fatal("invalid update accepted")
	}
	empty, err := Compile(nil, nil, nil)
	if err != nil || !empty.Permits("", nil, path, pathz.Mode_MODE_READ) {
		t.Fatalf("empty table must preserve baseline access: %v", err)
	}
}

func TestVerifiedCommonNameEmptyChains(t *testing.T) {
	for _, chains := range [][][]*x509.Certificate{nil, {{}}, {{nil}}} {
		if got := VerifiedCommonName(tls.ConnectionState{VerifiedChains: chains}); got != "" {
			t.Errorf("chains %v: CN = %q, want empty", chains, got)
		}
	}
}

func TestParseConfigPathInvalid(t *testing.T) {
	for _, s := range []string{"", "interfaces", "/a b", "/a[k=v", "/a[k=*x]", "/a[b=1][a=2]", "/a[k=1][k=2]", "/" + strings.Repeat("a", 4097), "/\xff"} {
		if _, _, err := parseConfigPath(s); err == nil {
			t.Errorf("parseConfigPath(%q) accepted", s)
		}
	}
	elems, exact, err := parseConfigPath("/a[j=1][k=*]/b")
	if err != nil || len(elems) != 2 || exact != 1 {
		t.Fatalf("got %v, %d, %v", elems, exact, err)
	}
	if elems, _, err := parseConfigPath("/"); err != nil || elems != nil {
		t.Fatalf("root path: %v, %v", elems, err)
	}
}

func TestCompileErrors(t *testing.T) {
	good := func() map[string]string {
		return map[string]string{"principal": "c", "path": "/a", "mode": "READ", "action": "PERMIT"}
	}
	principals := map[string][]string{"c": {"r"}}
	mod := func(f func(map[string]string)) map[string]map[string]string {
		row := good()
		f(row)
		return map[string]map[string]string{"rule": row}
	}
	tests := []struct {
		name       string
		rows       map[string]map[string]string
		principals map[string][]string
	}{
		{"empty principal name", map[string]map[string]string{"r": good()}, map[string][]string{"": {"r"}}},
		{"principal without roles", map[string]map[string]string{"r": good()}, map[string][]string{"c": nil}},
		{"empty role", map[string]map[string]string{"r": good()}, map[string][]string{"c": {""}}},
		{"empty rule name", map[string]map[string]string{"": good()}, principals},
		{"bad field value", mod(func(r map[string]string) { r["origin"] = ""; r["target"] = strings.Repeat("x", 256) }), principals},
		{"unknown field", mod(func(r map[string]string) { r["extra"] = "x" }), principals},
		{"principal and role", mod(func(r map[string]string) { r["role"] = "r" }), principals},
		{"unknown principal", mod(func(r map[string]string) { r["principal"] = "nobody" }), principals},
		{"unknown role", mod(func(r map[string]string) { delete(r, "principal"); r["role"] = "none" }), principals},
		{"bad path", mod(func(r map[string]string) { r["path"] = "bad" }), principals},
		{"bad mode", mod(func(r map[string]string) { r["mode"] = "EXEC" }), principals},
		{"bad action", mod(func(r map[string]string) { r["action"] = "ALLOW" }), principals},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := Compile(test.rows, test.principals, nil); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
	reject := func(*gnmi.Path) error { return errors.New("rejected") }
	if _, err := Compile(map[string]map[string]string{"r": good()}, principals, reject); err == nil {
		t.Fatal("normalizer error ignored")
	}
}

func TestConfigPolicyNormalize(t *testing.T) {
	upper := func(p *gnmi.Path) error {
		for _, e := range p.GetElem() {
			e.Name = strings.ToLower(e.Name)
		}
		return nil
	}
	rows := map[string]map[string]string{"r": {"principal": "c", "path": "/Interfaces", "mode": "WRITE", "action": "PERMIT"}}
	policy, err := Compile(rows, map[string][]string{"c": {"r"}}, upper)
	if err != nil {
		t.Fatal(err)
	}
	path := func(name string) []*gnmi.Path { return []*gnmi.Path{{Elem: []*gnmi.PathElem{{Name: name}}}} }
	if !policy.Permits("c", nil, path("INTERFACES"), pathz.Mode_MODE_WRITE) {
		t.Error("normalized path denied")
	}
	if policy.Permits("c", nil, []*gnmi.Path{{}}, pathz.Mode_MODE_WRITE) {
		t.Error("empty path accepted with normalizer")
	}
	fail := func(*gnmi.Path) error { return errors.New("bad") }
	policy.normalize = fail
	if policy.Permits("c", nil, path("x"), pathz.Mode_MODE_WRITE) {
		t.Error("normalizer failure must deny")
	}
}

func TestConfigPolicyMalformedRequests(t *testing.T) {
	rows := map[string]map[string]string{"r": {"principal": "c", "path": "/a", "mode": "READ", "action": "PERMIT"}}
	policy, err := Compile(rows, map[string][]string{"c": {"r"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := func() *gnmi.Path { return &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "a"}}} }
	if !policy.Permits("c", nil, []*gnmi.Path{a()}, pathz.Mode_MODE_READ) {
		t.Fatal("baseline request denied")
	}
	withElem := func(e *gnmi.PathElem) []*gnmi.Path { return []*gnmi.Path{{Elem: []*gnmi.PathElem{e}}} }
	for name, tc := range map[string]struct {
		prefix *gnmi.Path
		paths  []*gnmi.Path
	}{
		"no paths":        {nil, nil},
		"legacy prefix":   {&gnmi.Path{Element: []string{"x"}}, []*gnmi.Path{a()}},
		"legacy path":     {nil, []*gnmi.Path{{Element: []string{"a"}}}},
		"path target":     {nil, []*gnmi.Path{{Target: "t", Elem: a().Elem}}},
		"origin mismatch": {&gnmi.Path{Origin: "x"}, []*gnmi.Path{{Origin: "y", Elem: a().Elem}}},
		"empty elem name": {nil, withElem(&gnmi.PathElem{})},
		"wildcard name":   {nil, withElem(&gnmi.PathElem{Name: "a*"})},
		"ellipsis name":   {nil, withElem(&gnmi.PathElem{Name: "..."})},
		"empty key value": {nil, withElem(&gnmi.PathElem{Name: "a", Key: map[string]string{"k": ""}})},
		"wildcard key":    {nil, withElem(&gnmi.PathElem{Name: "a", Key: map[string]string{"k": "*"}})},
	} {
		if policy.Permits("c", tc.prefix, tc.paths, pathz.Mode_MODE_READ) {
			t.Errorf("%s: permitted", name)
		}
	}
}

func TestConfigPolicyPrecedence(t *testing.T) {
	principals := map[string][]string{"c": {"r"}}
	rows := map[string]map[string]string{
		"broad":   {"role": "r", "path": "/a", "mode": "READ", "action": "PERMIT"},
		"tie":     {"role": "r", "path": "/a", "mode": "READ", "action": "DENY", "origin": "openconfig"},
		"target":  {"role": "r", "path": "/t", "mode": "READ", "action": "DENY", "target": "other"},
		"partial": {"role": "r", "path": "/b/c[k=1]", "mode": "READ", "action": "DENY"},
		"b":       {"role": "r", "path": "/b", "mode": "READ", "action": "PERMIT"},
		"keyed":   {"principal": "c", "path": "/b/c[k=2]", "mode": "READ", "action": "PERMIT"},
	}
	policy, err := Compile(rows, principals, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := func(prefix *gnmi.Path, elems ...*gnmi.PathElem) bool {
		return policy.Permits("c", prefix, []*gnmi.Path{{Elem: elems}}, pathz.Mode_MODE_READ)
	}
	if req(nil, &gnmi.PathElem{Name: "a"}) {
		t.Error("equal-score deny must beat permit")
	}
	if req(nil, &gnmi.PathElem{Name: "b"}) {
		t.Error("partially overlapping deny must reject a broader request")
	}
	if !req(nil, &gnmi.PathElem{Name: "b"}, &gnmi.PathElem{Name: "c", Key: map[string]string{"k": "2"}}) {
		t.Error("non-overlapping keyed permit denied")
	}
	if req(nil, &gnmi.PathElem{Name: "b"}, &gnmi.PathElem{Name: "c", Key: map[string]string{"k": "1"}}) {
		t.Error("keyed deny ignored")
	}
	if req(nil, &gnmi.PathElem{Name: "z"}) {
		t.Error("request without a matching rule permitted")
	}
	if req(&gnmi.Path{Target: "other"}, &gnmi.PathElem{Name: "t"}) {
		t.Error("target-scoped deny/default ignored")
	}
}

func TestConfigPolicyKeyedPermitDoesNotCoverKeylessRequest(t *testing.T) {
	rows := map[string]map[string]string{
		"allow-eth0": {"principal": "p", "path": "/interfaces/interface[name=eth0]", "mode": "READ", "action": "PERMIT"},
	}
	policy, err := Compile(rows, map[string][]string{"p": {"r"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	keyless := &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "interfaces"}, {Name: "interface"}}}
	if policy.Permits("p", nil, []*gnmi.Path{keyless}, pathz.Mode_MODE_READ) {
		t.Fatal("PERMIT on interface[name=eth0] covered a request for all interfaces")
	}
	keyed := &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "eth0"}}}}
	if !policy.Permits("p", nil, []*gnmi.Path{keyed}, pathz.Mode_MODE_READ) {
		t.Fatal("PERMIT on interface[name=eth0] must cover that entry")
	}
}

func TestConfigPolicyNormalizerCanonicalizesKeys(t *testing.T) {
	trimZeros := func(p *gnmi.Path) error {
		for _, e := range p.GetElem() {
			for k, v := range e.GetKey() {
				if v != "*" {
					e.Key[k] = strings.TrimLeft(v, "0")
				}
			}
		}
		return nil
	}
	rows := map[string]map[string]string{
		"permit": {"principal": "c", "path": "/interfaces", "mode": "READ", "action": "PERMIT"},
		"deny":   {"principal": "c", "path": "/interfaces/interface[name=*]/subinterfaces/subinterface[index=0010]", "mode": "READ", "action": "DENY"},
	}
	policy, err := Compile(rows, map[string][]string{"c": {"r"}}, trimZeros)
	if err != nil {
		t.Fatal(err)
	}
	path := func(index string) []*gnmi.Path {
		return []*gnmi.Path{{Elem: []*gnmi.PathElem{
			{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "e"}},
			{Name: "subinterfaces"}, {Name: "subinterface", Key: map[string]string{"index": index}},
		}}}
	}
	for _, index := range []string{"10", "010", "0010"} {
		if policy.Permits("c", nil, path(index), pathz.Mode_MODE_READ) {
			t.Errorf("index=%s permitted", index)
		}
	}
	if !policy.Permits("c", nil, path("11"), pathz.Mode_MODE_READ) {
		t.Error("index=11 denied")
	}
}

func TestCanonicalIP(t *testing.T) {
	for in, want := range map[string]string{
		"2001:DB8::1":           "2001:db8::1",
		"2001:0db8:0:0:0:0:0:1": "2001:db8::1",
		"2001:db8::0:1":         "2001:db8::1",
		"::ffff:10.0.0.1":       "10.0.0.1",
		"10.0.0.1":              "10.0.0.1",
	} {
		if got, err := CanonicalIP(in); err != nil || got != want {
			t.Errorf("CanonicalIP(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "x", "010.0.0.1", "fe80::1%eth0", "2001:db8::1/64", " 10.0.0.1"} {
		if _, err := CanonicalIP(in); err == nil {
			t.Errorf("CanonicalIP(%q) accepted", in)
		}
	}
}
