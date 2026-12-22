package configpathz

import (
	"fmt"
	"unicode/utf8"

	pathz "github.com/openconfig/gnsi/pathz"
)

// Policy holds the compiled rules per client certificate CN.
type Policy struct {
	rules    map[string][]rule
	enabled  bool
	matchers map[string]Matcher
}

type rule struct {
	origin   string
	elements []string
	mode     pathz.Mode
	deny     bool
}

func identifier(s string) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= 255
}

// Compile builds a policy from GNMI_PATHZ_RULE rows and the roles of
// GRPC_AUTHZ_PRINCIPAL rows. Any invalid row invalidates the whole policy
// because skipping a DENY rule would fail open. Rules are enforced only when
// at least one row exists.
func Compile(rows map[string]map[string]string, principals map[string][]string, matchers map[string]Matcher) (*Policy, error) {
	p := &Policy{rules: make(map[string][]rule), enabled: len(rows) != 0, matchers: matchers}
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
		if cn := row["principal"]; cn != "" {
			if row["role"] != "" {
				return nil, fmt.Errorf("rule %q: both principal and role", name)
			}
			subjects = []string{cn}
		}
		if len(subjects) == 0 {
			return nil, fmt.Errorf("rule %q: missing subject or unknown role", name)
		}
		matcher := matchers[row["origin"]]
		if matcher == nil {
			return nil, fmt.Errorf("rule %q: unsupported origin %q", name, row["origin"])
		}
		elements, err := matcher.ParseRule(Rule{Target: row["target"], Path: row["path"]})
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", name, err)
		}
		r := rule{origin: row["origin"], elements: elements}
		switch row["mode"] {
		case "READ":
			r.mode = pathz.Mode_MODE_READ
		case "WRITE":
			r.mode = pathz.Mode_MODE_WRITE
		default:
			return nil, fmt.Errorf("rule %q: invalid mode", name)
		}
		switch row["action"] {
		case "PERMIT":
		case "DENY":
			r.deny = true
		default:
			return nil, fmt.Errorf("rule %q: invalid action", name)
		}
		for _, cn := range subjects {
			p.rules[cn] = append(p.rules[cn], r)
		}
	}
	return p, nil
}

// Restricts reports whether rules govern the client. A client without a
// verified CN is always governed. Other clients keep existing access.
func (p *Policy) Restricts(cn string) bool {
	return p.enabled && (cn == "" || len(p.rules[cn]) != 0)
}

// Permits requires a PERMIT rule covering every path and no DENY rule that
// covers or lies below any of them.
func (p *Policy) Permits(cn string, req Request) bool {
	matcher := p.matchers[req.Origin]
	if matcher == nil || len(req.Paths) == 0 {
		return false
	}
	for _, path := range req.Paths {
		elements, err := matcher.Elements(req.Route, req.Prefix, path)
		if err != nil {
			return false
		}
		permitted := false
		for _, r := range p.rules[cn] {
			if r.origin != req.Origin || r.mode != req.Mode {
				continue
			}
			switch {
			case r.deny && overlaps(r.elements, elements):
				return false
			case !r.deny && covers(r.elements, elements):
				permitted = true
			}
		}
		if !permitted {
			return false
		}
	}
	return true
}

func covers(rule, request []string) bool {
	if len(rule) > len(request) {
		return false
	}
	for i, element := range rule {
		if element != "*" && element != request[i] {
			return false
		}
	}
	return true
}

// A request element "*" stands for any element, so it overlaps every rule
// element.
func overlaps(rule, request []string) bool {
	for i := 0; i < len(rule) && i < len(request); i++ {
		if rule[i] != "*" && request[i] != "*" && rule[i] != request[i] {
			return false
		}
	}
	return true
}
