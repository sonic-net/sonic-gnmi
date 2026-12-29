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

// req addresses each path below the default instance of db.
func req(db string, mode pathz.Mode, paths ...*gnmipb.Path) Request {
	r := Request{Origin: OriginSonicDB, Mode: mode}
	for _, path := range paths {
		full := &gnmipb.Path{Elem: append([]*gnmipb.PathElem{{Name: db}, {Name: "localhost"}}, path.GetElem()...)}
		r.Paths = append(r.Paths, full)
	}
	return r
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
		"exact":                   {req("CONFIG_DB", R, elems("PORT", "Ethernet8")), true},
		"ancestor of deny exact":  {req("CONFIG_DB", R, elems("PORT", "Ethernet0")), false},
		"prefix covers field":     {req("CONFIG_DB", R, elems("PORT", "Ethernet0", "admin_status")), true},
		"other key":               {req("CONFIG_DB", R, elems("PORT", "Ethernet4")), false},
		"deny wins":               {req("CONFIG_DB", R, elems("PORT", "Ethernet0", "mtu")), false},
		"ancestor of deny":        {req("CONFIG_DB", R, elems("PORT")), false},
		"glob request":            {req("CONFIG_DB", R, elems("PORT", "*")), false},
		"glob metachar":           {req("CONFIG_DB", R, elems("PORT", "Ethernet[0]")), false},
		"mode is separate":        {req("CONFIG_DB", W, elems("PORT", "Ethernet0")), false},
		"wildcard token":          {req("CONFIG_DB", W, elems("VLAN_MEMBER", "Vlan1000", "Ethernet0")), true},
		"wildcard other vlan":     {req("CONFIG_DB", W, elems("VLAN_MEMBER", "Vlan2000", "Ethernet0")), false},
		"joined key equals split": {req("CONFIG_DB", W, elems("VLAN_MEMBER", "Vlan1000|Ethernet0")), true},
		"other database":          {req("APPL_DB", R, elems("PORT", "Ethernet0")), false},
		"unknown database":        {req("STATE_DB", R, elems("PORT", "Ethernet0")), false},
		"slash in name":           {req("APPL_DB", R, elems("ROUTE_TABLE", "10.0.0.0/24")), false},
		"slash in field":          {req("CONFIG_DB", W, elems("INTERFACE", "Ethernet4", "mtu/x")), false},
		"tilde spelling of slash": {req("CONFIG_DB", W, elems("INTERFACE", "Ethernet0|10.0.0.1~131")), false},
		"tilde split key":         {req("CONFIG_DB", W, elems("INTERFACE", "Ethernet0", "10.0.0.1~131")), false},
		"literal tilde":           {req("CONFIG_DB", W, elems("INTERFACE", "~0")), false},
		"leaf-list spelling":      {req("CONFIG_DB", R, elems("LST", "k", "lst@")), false},
		"leaf-list other field":   {req("CONFIG_DB", R, elems("LST", "k", "other@")), false},
		"key attribute":           {req("CONFIG_DB", R, &gnmipb.Path{Elem: []*gnmipb.PathElem{keyed("PORT", "Ethernet8")}}), false},
		"route": {Request{Origin: OriginSonicDB, Mode: R, Paths: []*gnmipb.Path{{
			Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT"}, {Name: "Ethernet8"}}}}}, true},
		"route denied key": {Request{Origin: OriginSonicDB, Mode: R, Paths: []*gnmipb.Path{{
			Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT"}, {Name: "Ethernet4"}}}}}, false},
		"route key attribute": {Request{Origin: OriginSonicDB, Mode: R, Paths: []*gnmipb.Path{{
			Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, keyed("PORT", "Ethernet8")}}}}, false},
		"route extra attribute": {Request{Origin: OriginSonicDB, Mode: R, Paths: []*gnmipb.Path{{
			Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT", Key: map[string]string{"x": "y"}}, {Name: "Ethernet8"}}}}}, false},
		"route other instance": {Request{Origin: OriginSonicDB, Mode: R, Paths: []*gnmipb.Path{
			elems("CONFIG_DB", "asic0", "PORT", "Ethernet8")}}, false},
		"route split between prefix and path": {Request{Origin: OriginSonicDB, Mode: R,
			Prefix: elems("CONFIG_DB", "localhost"), Paths: []*gnmipb.Path{elems("PORT", "Ethernet8")}}, true},
		"route without elems": {Request{Origin: OriginSonicDB, Mode: R, Paths: []*gnmipb.Path{{}}}, false},
		"deprecated element": {Request{Origin: OriginSonicDB, Mode: R,
			Paths: []*gnmipb.Path{{Element: []string{"CONFIG_DB", "localhost", "PORT"}}}}, false},
		"target on path": {Request{Origin: OriginSonicDB, Mode: R,
			Paths: []*gnmipb.Path{{Target: "SHOW", Elem: elems("CONFIG_DB", "localhost", "PORT", "Ethernet8").Elem}}}, false},
		"target on prefix": {Request{Origin: OriginSonicDB, Mode: R, Prefix: &gnmipb.Path{Target: "SHOW"},
			Paths: []*gnmipb.Path{elems("CONFIG_DB", "localhost", "PORT", "Ethernet8")}}, false},
		"no paths":     {req("CONFIG_DB", R), false},
		"other origin": {Request{Origin: "openconfig", Mode: R, Paths: []*gnmipb.Path{elems("interfaces")}}, false},
		"no origin":    {Request{Mode: R, Prefix: &gnmipb.Path{Target: "OTHERS"}, Paths: []*gnmipb.Path{elems("x")}}, false},
		"one bad path": {req("CONFIG_DB", R, elems("PORT", "Ethernet0"), elems("PORT", "Ethernet4")), false},
	} {
		if got := p.Permits("alice", tc.req); got != tc.want {
			t.Errorf("%s: Permits = %v, want %v", name, got, tc.want)
		}
	}
	if p.Permits("bob", req("CONFIG_DB", R, elems("PORT", "Ethernet0"))) {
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
		if p.Permits("alice", req("CONFIG_DB", pathz.Mode_MODE_READ, elems(names...))) {
			t.Errorf("%v permitted", names)
		}
	}
}

func TestWholeDB(t *testing.T) {
	p := compile(t, [4]string{"/", "READ", "PERMIT", "CONFIG_DB"})
	if !p.Permits("alice", req("CONFIG_DB", pathz.Mode_MODE_READ, elems("PORT"))) {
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
