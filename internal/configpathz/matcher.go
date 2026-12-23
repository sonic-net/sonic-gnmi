// Package configpathz authorizes gNMI paths per client certificate CN from
// rules in CONFIG_DB.
package configpathz

import (
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
)

// Rule is the path selector of one GNMI_PATHZ_RULE row.
type Rule struct {
	Target string
	Path   string
}

// Request is a gNMI request after the server has decided where it goes.
// Origin selects the Matcher; Route is meaningful only to that Matcher.
type Request struct {
	Origin string
	Route  string
	Prefix *gnmipb.Path
	Paths  []*gnmipb.Path
	Mode   pathz.Mode
}

// A Matcher handles one kind of path. Rules and requests are compared as
// element lists in which a rule element "*" matches any one element and a
// rule covers every request below it.
type Matcher interface {
	ParseRule(Rule) ([]string, error)
	// Elements returns an error for a path the matcher cannot judge.
	Elements(route string, prefix, path *gnmipb.Path) ([]string, error)
}
