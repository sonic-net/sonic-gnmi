package configpathz

import (
	"strings"
	"testing"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
)

func testMatchers() map[string]Matcher {
	return map[string]Matcher{OriginSonicDB: SonicDB{
		Separator: func(db string) (string, error) {
			switch db {
			case "CONFIG_DB", "COUNTERS_DB":
				return "|", nil
			case "APPL_DB":
				return ":", nil
			}
			return "", errUnknown
		},
		IsVirtual: func(names []string) bool { return names[0] == "COUNTERS_DB" },
	}}
}

type constErr string

func (e constErr) Error() string { return string(e) }

const errUnknown = constErr("unknown database")

func rows(rs ...[4]string) map[string]map[string]string {
	out := map[string]map[string]string{}
	for i, r := range rs {
		out[string(rune('a'+i))] = map[string]string{"principal": "alice", "origin": OriginSonicDB, "target": "CONFIG_DB", "path": r[0], "mode": r[1], "action": r[2]}
		if r[3] != "" {
			out[string(rune('a'+i))]["target"] = r[3]
		}
	}
	return out
}

func compile(t *testing.T, rs ...[4]string) *Policy {
	t.Helper()
	p, err := Compile(rows(rs...), nil, testMatchers())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func elems(names ...string) *gnmipb.Path {
	p := &gnmipb.Path{}
	for _, n := range names {
		p.Elem = append(p.Elem, &gnmipb.PathElem{Name: n})
	}
	return p
}

func keyed(name, key string) *gnmipb.PathElem {
	return &gnmipb.PathElem{Name: name, Key: map[string]string{"key": key}}
}

func req(route, target string, mode pathz.Mode, paths ...*gnmipb.Path) Request {
	return Request{Origin: OriginSonicDB, Route: route, Prefix: &gnmipb.Path{Target: target}, Paths: paths, Mode: mode}
}

func TestPermits(t *testing.T) {
	const R, W = pathz.Mode_MODE_READ, pathz.Mode_MODE_WRITE
	p := compile(t,
		[4]string{"/PORT[key=Ethernet0]", "READ", "PERMIT", ""},
		[4]string{"/PORT[key=Ethernet0]/mtu", "READ", "DENY", ""},
		[4]string{"/PORT[key=Ethernet8]", "READ", "PERMIT", ""},
		[4]string{"/VLAN_MEMBER[key=Vlan1000|*]", "WRITE", "PERMIT", ""},
		[4]string{"/ROUTE_TABLE[key=10.0.0.0/24]", "READ", "PERMIT", "APPL_DB"},
		[4]string{"/LST[key=k]/lst", "READ", "DENY", ""},
		[4]string{"/LST[key=k]", "READ", "PERMIT", ""},
		[4]string{"/INTERFACE", "WRITE", "PERMIT", ""},
		[4]string{"/INTERFACE[key=Ethernet0|10.0.0.1/31]", "WRITE", "DENY", ""},
	)
	for name, tc := range map[string]struct {
		req  Request
		want bool
	}{
		"exact":                   {req(RouteTarget, "CONFIG_DB", R, elems("PORT", "Ethernet8")), true},
		"ancestor of deny exact":  {req(RouteTarget, "CONFIG_DB", R, elems("PORT", "Ethernet0")), false},
		"prefix covers field":     {req(RouteTarget, "CONFIG_DB", R, elems("PORT", "Ethernet0", "admin_status")), true},
		"other key":               {req(RouteTarget, "CONFIG_DB", R, elems("PORT", "Ethernet4")), false},
		"deny wins":               {req(RouteTarget, "CONFIG_DB", R, elems("PORT", "Ethernet0", "mtu")), false},
		"ancestor of deny":        {req(RouteTarget, "CONFIG_DB", R, elems("PORT")), false},
		"glob request":            {req(RouteTarget, "CONFIG_DB", R, elems("PORT", "*")), false},
		"glob metachar":           {req(RouteTarget, "CONFIG_DB", R, elems("PORT", "Ethernet[0]")), false},
		"mode is separate":        {req(RouteTarget, "CONFIG_DB", W, elems("PORT", "Ethernet0")), false},
		"wildcard token":          {req(RouteTarget, "CONFIG_DB", W, elems("VLAN_MEMBER", "Vlan1000", "Ethernet0")), true},
		"wildcard other vlan":     {req(RouteTarget, "CONFIG_DB", W, elems("VLAN_MEMBER", "Vlan2000", "Ethernet0")), false},
		"joined key equals split": {req(RouteTarget, "CONFIG_DB", W, elems("VLAN_MEMBER", "Vlan1000|Ethernet0")), true},
		"other database":          {req(RouteTarget, "APPL_DB", R, elems("PORT", "Ethernet0")), false},
		"unknown database":        {req(RouteTarget, "STATE_DB", R, elems("PORT", "Ethernet0")), false},
		"slash in name":           {req(RouteTarget, "APPL_DB", R, elems("ROUTE_TABLE", "10.0.0.0/24")), false},
		"slash in field":          {req(RouteTarget, "CONFIG_DB", W, elems("INTERFACE", "Ethernet4", "mtu/x")), false},
		"tilde spelling of slash": {req(RouteTarget, "CONFIG_DB", W, elems("INTERFACE", "Ethernet0|10.0.0.1~131")), false},
		"tilde split key":         {req(RouteTarget, "CONFIG_DB", W, elems("INTERFACE", "Ethernet0", "10.0.0.1~131")), false},
		"literal tilde":           {req(RouteTarget, "CONFIG_DB", W, elems("INTERFACE", "~0")), false},
		"leaf-list spelling":      {req(RouteTarget, "CONFIG_DB", R, elems("LST", "k", "lst@")), false},
		"leaf-list other field":   {req(RouteTarget, "CONFIG_DB", R, elems("LST", "k", "other@")), false},
		"namespace target":        {req(RouteTarget, "CONFIG_DB/asic0", R, elems("PORT", "Ethernet8")), false},
		"namespace only target":   {req(RouteTarget, "/asic0", R, elems("PORT", "Ethernet8")), false},
		"trailing slash target":   {req(RouteTarget, "CONFIG_DB/", R, elems("PORT", "Ethernet8")), false},
		"key attribute":           {req(RouteTarget, "CONFIG_DB", R, &gnmipb.Path{Elem: []*gnmipb.PathElem{keyed("PORT", "Ethernet8")}}), false},
		"origin route": {Request{Origin: OriginSonicDB, Route: RouteOrigin, Mode: R, Paths: []*gnmipb.Path{{
			Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT"}, {Name: "Ethernet8"}}}}}, true},
		"origin route denied key": {Request{Origin: OriginSonicDB, Route: RouteOrigin, Mode: R, Paths: []*gnmipb.Path{{
			Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT"}, {Name: "Ethernet4"}}}}}, false},
		"origin route key attribute": {Request{Origin: OriginSonicDB, Route: RouteOrigin, Mode: R, Paths: []*gnmipb.Path{{
			Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, keyed("PORT", "Ethernet8")}}}}, false},
		"origin route extra attribute": {Request{Origin: OriginSonicDB, Route: RouteOrigin, Mode: R, Paths: []*gnmipb.Path{{
			Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT", Key: map[string]string{"x": "y"}}, {Name: "Ethernet8"}}}}}, false},
		"origin route other instance": {Request{Origin: OriginSonicDB, Route: RouteOrigin, Mode: R, Paths: []*gnmipb.Path{
			elems("CONFIG_DB", "asic0", "PORT", "Ethernet8")}}, false},
		"origin route split between prefix and path": {Request{Origin: OriginSonicDB, Route: RouteOrigin, Mode: R,
			Prefix: elems("CONFIG_DB", "localhost"), Paths: []*gnmipb.Path{elems("PORT", "Ethernet8")}}, true},
		"origin route without elems": {Request{Origin: OriginSonicDB, Route: RouteOrigin, Mode: R, Paths: []*gnmipb.Path{{}}}, false},
		"deprecated element": {Request{Origin: OriginSonicDB, Route: RouteTarget, Mode: R, Prefix: &gnmipb.Path{Target: "CONFIG_DB"},
			Paths: []*gnmipb.Path{{Element: []string{"PORT"}}}}, false},
		"no paths":     {req(RouteTarget, "CONFIG_DB", R), false},
		"other origin": {Request{Origin: "openconfig", Mode: R, Paths: []*gnmipb.Path{elems("interfaces")}}, false},
		"no origin":    {Request{Mode: R, Prefix: &gnmipb.Path{Target: "OTHERS"}, Paths: []*gnmipb.Path{elems("x")}}, false},
		"one bad path": {req(RouteTarget, "CONFIG_DB", R, elems("PORT", "Ethernet0"), elems("PORT", "Ethernet4")), false},
	} {
		if got := p.Permits("alice", tc.req); got != tc.want {
			t.Errorf("%s: Permits = %v, want %v", name, got, tc.want)
		}
	}
	if p.Permits("bob", req(RouteTarget, "CONFIG_DB", R, elems("PORT", "Ethernet0"))) {
		t.Error("client without rules permitted by Permits")
	}
}

func TestKeyWithSlashNeverMatches(t *testing.T) {
	p := compile(t, [4]string{"/INTERFACE[key=Ethernet0|10.0.0.1/31]", "READ", "PERMIT", ""})
	for _, names := range [][]string{
		{"INTERFACE", "Ethernet0|10.0.0.1/31"},
		{"INTERFACE", "Ethernet0", "10.0.0.1/31"},
		{"INTERFACE", "Ethernet0|10.0.0.1~131"},
	} {
		if p.Permits("alice", req(RouteTarget, "CONFIG_DB", pathz.Mode_MODE_READ, elems(names...))) {
			t.Errorf("%v permitted", names)
		}
	}
}

func TestVirtualAndWholeDB(t *testing.T) {
	p := compile(t, [4]string{"/", "READ", "PERMIT", "COUNTERS_DB"})
	if p.Permits("alice", req(RouteTarget, "COUNTERS_DB", pathz.Mode_MODE_READ, elems("COUNTERS", "Ethernet0"))) {
		t.Error("virtual path permitted")
	}
	p = compile(t, [4]string{"/", "READ", "PERMIT", "CONFIG_DB"})
	if !p.Permits("alice", req(RouteTarget, "CONFIG_DB", pathz.Mode_MODE_READ, elems("PORT"))) {
		t.Error("whole-database rule does not cover table")
	}
}

func TestRestricts(t *testing.T) {
	p := compile(t, [4]string{"/PORT", "READ", "PERMIT", ""})
	for cn, want := range map[string]bool{"alice": true, "bob": false, "": true} {
		if got := p.Restricts(cn); got != want {
			t.Errorf("Restricts(%q) = %v, want %v", cn, got, want)
		}
	}
	empty, err := Compile(nil, nil, testMatchers())
	if err != nil || empty.Restricts("") || empty.Restricts("alice") {
		t.Errorf("no rule rows must leave every client unchanged: %v", err)
	}
}

func TestCompileRejects(t *testing.T) {
	good := map[string]string{"principal": "alice", "origin": OriginSonicDB, "target": "CONFIG_DB", "path": "/PORT[key=Ethernet0]", "mode": "READ", "action": "PERMIT"}
	for name, edit := range map[string]func(map[string]string){
		"missing origin":      func(r map[string]string) { delete(r, "origin") },
		"other origin":        func(r map[string]string) { r["origin"] = "openconfig" },
		"namespace in target": func(r map[string]string) { r["target"] = "CONFIG_DB/asic0" },
		"missing target":      func(r map[string]string) { delete(r, "target") },
		"unknown database":    func(r map[string]string) { r["target"] = "NOPE_DB" },
		"bad path":            func(r map[string]string) { r["path"] = "PORT" },
		"other key name":      func(r map[string]string) { r["path"] = "/PORT[name=Ethernet0]" },
		"glob in name":        func(r map[string]string) { r["path"] = "/PORT[key=Eth[0]]" },
		"bad mode":            func(r map[string]string) { r["mode"] = "BOTH" },
		"bad action":          func(r map[string]string) { r["action"] = "ALLOW" },
		"unknown field":       func(r map[string]string) { r["extra"] = "x" },
		"no subject":          func(r map[string]string) { delete(r, "principal") },
		"principal and role":  func(r map[string]string) { r["role"] = "ops" },
	} {
		row := map[string]string{}
		for k, v := range good {
			row[k] = v
		}
		edit(row)
		if _, err := Compile(map[string]map[string]string{"r": row}, nil, testMatchers()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Compile(map[string]map[string]string{"r": good}, nil, testMatchers()); err != nil {
		t.Errorf("good row: %v", err)
	}
	if _, err := Compile(map[string]map[string]string{"r": {"role": "ops", "origin": OriginSonicDB, "target": "CONFIG_DB", "path": "/", "mode": "READ", "action": "PERMIT"}},
		map[string][]string{"alice": {"ops"}}, testMatchers()); err != nil {
		t.Errorf("role row: %v", err)
	}
	if _, err := Compile(map[string]map[string]string{"r": good}, nil, map[string]Matcher{}); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("missing matcher: %v", err)
	}
}
