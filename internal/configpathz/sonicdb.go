package configpathz

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	log "github.com/golang/glog"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
)

const (
	OriginSonicDB = "sonic-db"

	// RouteTarget is the legacy form: the database is the prefix target and
	// the path elements are table, key and field.
	RouteTarget = "target"
	// RouteOrigin is the origin "sonic-db" form: the path elements are
	// database, namespace or container, table, key and field.
	RouteOrigin = "origin"
)

// SonicDB matches SONiC database paths as the element list
// [database, table, key parts..., field]. Only the default namespace is
// matched.
type SonicDB struct {
	// Separator returns the key separator of a database or an error if the
	// database is unknown.
	Separator func(db string) (string, error)
	// IsVirtual reports paths the server serves from a virtual mapping
	// instead of from the database; they cannot be matched by their text.
	IsVirtual func(names []string) bool
}

// Rule paths use the YANG form /TABLE[key=KEY]/FIELD. A requested key is
// written as an element name, so [T, K, F] and the single key "K|F" are the
// same path.
var sonicDBRuleElem = regexp.MustCompile(`^/([A-Za-z_][A-Za-z0-9_.:-]*)(?:\[key=([^\[\]=]+)\])?`)

func (m SonicDB) ParseRule(r Rule) ([]string, error) {
	if strings.Contains(r.Target, "/") {
		return nil, errors.New("namespace in target is not supported")
	}
	sep, err := m.separator(r.Target)
	if err != nil {
		return nil, err
	}
	var elems []*gnmipb.PathElem
	for rest := r.Path; rest != "/"; {
		match := sonicDBRuleElem.FindStringSubmatch(rest)
		if match == nil {
			return nil, fmt.Errorf("invalid path %q", r.Path)
		}
		elem := &gnmipb.PathElem{Name: match[1]}
		if match[2] != "" {
			elem.Key = map[string]string{"key": match[2]}
		}
		elems = append(elems, elem)
		rest = rest[len(match[0]):]
		if rest == "" {
			break
		}
	}
	out, err := sonicDBElements(r.Target, sep, elems, true)
	if err == nil && strings.Contains(strings.Join(out, ""), "/") {
		log.Warningf("Pathz rule path %q has a key with '/', which requests can never name", r.Path)
	}
	return out, err
}

// Requests are matched on element names only. The backends read some
// spellings differently from their text, so those are denied instead:
// element attributes (a CONFIG_DB Get ignores them), "/" and "~"
// (a Set turns them into JSON-patch path syntax), a trailing "@" (a leaf-list
// is read as "field@").
func checkRequestElems(elems []*gnmipb.PathElem) error {
	for _, elem := range elems {
		if len(elem.GetKey()) != 0 {
			return errors.New("path element keys are not supported")
		}
		if name := elem.GetName(); strings.ContainsAny(name, "/~") || strings.HasSuffix(name, "@") {
			return fmt.Errorf("unsupported element %q", name)
		}
	}
	return nil
}

func (m SonicDB) Elements(route string, prefix, path *gnmipb.Path) ([]string, error) {
	if len(prefix.GetElement())+len(path.GetElement()) != 0 {
		return nil, errors.New("deprecated path elements")
	}
	elems := append(append([]*gnmipb.PathElem(nil), prefix.GetElem()...), path.GetElem()...)
	if err := checkRequestElems(elems); err != nil {
		return nil, err
	}
	var db string
	switch route {
	case RouteTarget:
		parts := strings.Split(prefix.GetTarget(), "/")
		if len(parts) != 1 {
			return nil, errors.New("namespace in target is not supported")
		}
		db = parts[0]
		names := []string{db}
		for _, elem := range elems {
			names = append(names, elem.GetName())
		}
		if m.IsVirtual != nil && m.IsVirtual(names) {
			return nil, errors.New("virtual path")
		}
	case RouteOrigin:
		if len(path.GetElem()) == 0 || len(elems) < 2 {
			return nil, errors.New("path lacks database and namespace")
		}
		if elems[1].GetName() != "localhost" {
			return nil, errors.New("instance is not supported")
		}
		db, elems = elems[0].GetName(), elems[2:]
	default:
		return nil, fmt.Errorf("unknown route %q", route)
	}
	sep, err := m.separator(db)
	if err != nil {
		return nil, err
	}
	return sonicDBElements(db, sep, elems, false)
}

func (m SonicDB) separator(db string) (string, error) {
	if db == "" || m.Separator == nil {
		return "", errors.New("missing database")
	}
	sep, err := m.Separator(db)
	if err != nil || sep == "" {
		return "", fmt.Errorf("unknown database %q", db)
	}
	return sep, nil
}

// A key written with the separator and the same key written as several
// elements address the same Redis key, so both are split into parts. A rule
// may carry its key as an attribute; a request may not.
func sonicDBElements(db, sep string, elems []*gnmipb.PathElem, rule bool) ([]string, error) {
	out := []string{db}
	for _, elem := range elems {
		out = append(out, strings.Split(elem.GetName(), sep)...)
		if key, ok := elem.GetKey()["key"]; ok && rule {
			out = append(out, strings.Split(key, sep)...)
		}
	}
	for _, part := range out {
		if part == "" || (part != "*" && strings.ContainsAny(part, `*?[]\`)) {
			return nil, fmt.Errorf("unsupported element %q", part)
		}
	}
	return out, nil
}
