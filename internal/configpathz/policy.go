// Package configpathz authorizes gNMI paths per client certificate CN from
// rules in CONFIG_DB.
package configpathz

import (
	"crypto/tls"
	"fmt"
	"net"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/golang/protobuf/proto"
	gnmi "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
)

type Policy struct {
	rules     map[string][]configRule
	enabled   bool
	normalize func(*gnmi.Path) error
}

type configRule struct {
	target, origin string
	path           []*gnmi.PathElem
	mode           pathz.Mode
	deny           bool
	score          [3]int
}

var (
	configElement = regexp.MustCompile(`^/[A-Za-z_][A-Za-z0-9_.:-]*`)
	configKey     = regexp.MustCompile(`^\[([A-Za-z_][A-Za-z0-9_.:-]*)=([^\[\]=]+)\]`)
)

// VerifiedCommonName returns the leaf CN of the verified chain only; peer
// certificates that were not verified must never name a client.
func VerifiedCommonName(state tls.ConnectionState) string {
	if len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 || state.VerifiedChains[0][0] == nil {
		return ""
	}
	return state.VerifiedChains[0][0].Subject.CommonName
}

// CanonicalIP renders an address as the backend does (net.ParseIP(s).String()).
// An unparsable address is an error because the backend cannot name an entry by it.
func CanonicalIP(s string) (string, error) {
	ip := net.ParseIP(s)
	if ip == nil {
		return "", fmt.Errorf("invalid IP address %q", s)
	}
	return ip.String(), nil
}

func identifier(s string) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= 255
}

func parseConfigPath(s string) ([]*gnmi.PathElem, int, error) {
	if !utf8.ValidString(s) || s == "" || utf8.RuneCountInString(s) > 4096 {
		return nil, 0, fmt.Errorf("invalid path length or encoding")
	}
	if s == "/" {
		return nil, 0, nil
	}
	var elems []*gnmi.PathElem
	exact := 0
	for s != "" {
		name := configElement.FindString(s)
		if name == "" {
			return nil, 0, fmt.Errorf("invalid path element")
		}
		elem := &gnmi.PathElem{Name: name[1:], Key: map[string]string{}}
		s = s[len(name):]
		previous := ""
		for strings.HasPrefix(s, "[") {
			m := configKey.FindStringSubmatch(s)
			if m == nil || m[1] <= previous || (m[2] != "*" && strings.Contains(m[2], "*")) {
				return nil, 0, fmt.Errorf("invalid or non-canonical path key")
			}
			previous = m[1]
			elem.Key[m[1]] = m[2]
			if m[2] != "*" {
				exact++
			}
			s = s[len(m[0]):]
		}
		elems = append(elems, elem)
	}
	return elems, exact, nil
}

func Compile(rows map[string]map[string]string, principals map[string][]string, normalize func(*gnmi.Path) error) (*Policy, error) {
	p := &Policy{rules: make(map[string][]configRule), enabled: len(rows) != 0, normalize: normalize}
	if !p.enabled {
		return p, nil
	}
	members := make(map[string][]string)
	for cn, roles := range principals {
		if !identifier(cn) || len(roles) == 0 {
			return nil, fmt.Errorf("invalid principal entry")
		}
		for _, role := range roles {
			if !identifier(role) {
				return nil, fmt.Errorf("invalid role entry")
			}
			members[role] = append(members[role], cn)
		}
	}
	for name, row := range rows {
		if !identifier(name) {
			return nil, fmt.Errorf("invalid rule name")
		}
		for field, value := range row {
			switch field {
			case "principal", "role", "target", "origin":
				if !identifier(value) {
					return nil, fmt.Errorf("rule %q: invalid %s", name, field)
				}
			case "path", "mode", "action":
			default:
				return nil, fmt.Errorf("rule %q: unknown field", name)
			}
		}
		subjects := members[row["role"]]
		direct := 0
		if cn := row["principal"]; cn != "" {
			if row["role"] != "" || principals[cn] == nil {
				return nil, fmt.Errorf("rule %q: invalid principal reference", name)
			}
			subjects, direct = []string{cn}, 1
		}
		if len(subjects) == 0 {
			return nil, fmt.Errorf("rule %q: missing subject or unknown role", name)
		}
		elems, exact, err := parseConfigPath(row["path"])
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", name, err)
		}
		if normalize != nil {
			path := &gnmi.Path{Origin: row["origin"], Target: row["target"], Elem: elems}
			if err := normalize(path); err != nil {
				return nil, fmt.Errorf("rule %q: %w", name, err)
			}
			elems = path.GetElem()
		}
		mode := pathz.Mode_MODE_READ
		switch row["mode"] {
		case "READ":
		case "WRITE":
			mode = pathz.Mode_MODE_WRITE
		default:
			return nil, fmt.Errorf("rule %q: invalid mode", name)
		}
		action := row["action"]
		if action != "DENY" && action != "PERMIT" {
			return nil, fmt.Errorf("rule %q: invalid action", name)
		}
		rule := configRule{row["target"], row["origin"], elems, mode, action == "DENY", [3]int{len(elems), exact, direct}}
		for _, cn := range subjects {
			p.rules[cn] = append(p.rules[cn], rule)
		}
	}
	return p, nil
}

func moreSpecific(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func comparePath(rule, request []*gnmi.PathElem) (covers, overlaps bool) {
	covers = len(rule) <= len(request)
	for i := 0; i < min(len(rule), len(request)); i++ {
		if rule[i].GetName() != request[i].GetName() {
			return false, false
		}
		for key, value := range rule[i].GetKey() {
			actual, exists := request[i].GetKey()[key]
			if !exists {
				covers = false
			} else if value != "*" && actual != value {
				return false, false
			}
		}
	}
	return covers, true
}

// A CN without rules keeps existing access.
func (p *Policy) Permits(cn string, prefix *gnmi.Path, paths []*gnmi.Path, mode pathz.Mode) bool {
	if !p.enabled {
		return true
	}
	if cn == "" {
		return false
	}
	rules := p.rules[cn]
	if len(rules) == 0 {
		return true
	}
	if len(paths) == 0 || len(prefix.GetElement()) != 0 {
		return false
	}
	for _, path := range paths {
		if len(path.GetElement()) != 0 || path.GetTarget() != "" ||
			(prefix.GetOrigin() != "" && path.GetOrigin() != "" && prefix.GetOrigin() != path.GetOrigin()) {
			return false
		}
		if p.normalize != nil && len(path.GetElem()) == 0 {
			// Translib does not combine prefix and relative paths in this case.
			return false
		}
		origin := prefix.GetOrigin()
		if origin == "" {
			origin = path.GetOrigin()
		}
		if origin == "" && prefix.GetTarget() == "" {
			origin = "openconfig"
		}
		elems := append(append([]*gnmi.PathElem(nil), prefix.GetElem()...), path.GetElem()...)
		for _, elem := range elems {
			if elem.GetName() == "" || strings.ContainsAny(elem.GetName(), "/*?[]\\") {
				return false
			}
			for _, value := range elem.GetKey() {
				if value == "" || strings.ContainsAny(value, "*?[]\\") {
					return false
				}
			}
		}
		if p.normalize != nil {
			// The backend normalizer updates path elements and keys in place.
			effective := &gnmi.Path{Origin: origin, Target: prefix.GetTarget(), Elem: elems}
			effective = proto.Clone(effective).(*gnmi.Path)
			if err := p.normalize(effective); err != nil {
				return false
			}
			elems = effective.GetElem()
		}
		var best *configRule
		var partialDenies [][3]int
		for i := range rules {
			r := &rules[i]
			if r.mode != mode || (r.origin != "" && r.origin != origin) || (r.target != "" && r.target != prefix.GetTarget()) {
				continue
			}
			covers, overlaps := comparePath(r.path, elems)
			if covers && (best == nil || moreSpecific(r.score, best.score) || (r.score == best.score && r.deny)) {
				best = r
			} else if !covers && overlaps && r.deny {
				partialDenies = append(partialDenies, r.score)
			}
		}
		if best == nil || best.deny {
			return false
		}
		for _, score := range partialDenies {
			if !moreSpecific(best.score, score) {
				return false
			}
		}
	}
	return true
}
