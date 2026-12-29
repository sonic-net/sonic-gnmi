package gnmi

import (
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	sdc "github.com/sonic-net/sonic-gnmi/sonic_data_client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// dataRoute names the data client that serves a Get or Subscribe request.
type dataRoute int

const (
	// routeTransl serves OpenConfig paths through translib.
	routeTransl dataRoute = iota
	// routeMixedDb serves origin "sonic-db" paths.
	routeMixedDb
	// The routes below are the legacy SONiC target based dispatch, used only
	// when the request has no origin (see sonic-net/sonic-gnmi#958).
	routeDb          // target is a DB name, e.g. COUNTERS_DB
	routeNonDb       // target OTHERS
	routeShow        // target SHOW
	routeEvents      // target EVENTS
	routeOperational // target OPERATIONAL
)

func (r dataRoute) String() string {
	switch r {
	case routeTransl:
		return "transl"
	case routeMixedDb:
		return "mixeddb"
	case routeDb:
		return "db"
	case routeNonDb:
		return "nondb"
	case routeShow:
		return "show"
	case routeEvents:
		return "events"
	case routeOperational:
		return "operational"
	}
	return "unknown"
}

// resolveOrigin returns the origin of a request: the prefix origin, or the
// origin shared by all paths when the prefix has none.
//
// When strict is true (Subscribe), paths with different origins, and a path
// origin that differs from the prefix origin, are rejected. When strict is
// false (Get), the prefix origin is used as is, and a conflict between path
// origins is returned as pathErr instead, because Get only rejects it when the
// request does not go to a legacy SONiC target.
func resolveOrigin(prefix *gnmipb.Path, paths []*gnmipb.Path, strict bool) (origin string, pathErr error, err error) {
	origin = prefix.GetOrigin()
	if origin != "" && !strict {
		return origin, nil, nil
	}
	o, perr := ParseOrigin(paths)
	if perr != nil {
		if strict {
			return "", nil, perr // origin conflict within paths
		}
		return "", perr, nil
	}
	if origin == "" {
		return o, nil, nil
	}
	if o != "" && o != origin {
		return "", nil, status.Error(codes.InvalidArgument, "Origin conflict between prefix and paths")
	}
	return origin, nil, nil
}

// resolveRoute picks the data client for a Get or Subscribe request. Both
// RPCs use it so that their dispatch rules cannot drift apart.
//
// Per the gNMI specification the origin selects the schema (2.7.1) and the
// target only names the data tree (2.2.2.1), so a supported origin always
// wins over the target:
//
//  1. origin "openconfig"           -> translib
//  2. origin "sonic-db"             -> MixedDbClient
//  3. any other non-empty origin    -> Unimplemented when strict (Subscribe);
//     otherwise handled as if there were no origin (Get)
//  4. no origin and no target       -> translib (unset origin means openconfig)
//  5. no origin with a SONiC target -> legacy target based dispatch
//  6. no origin, any other target   -> translib
//
// Get is not strict because SONiC tools (gnmi_get, via the patched gnxi
// xpath parser) send a YANG module name such as "openconfig-interfaces" as
// the origin, and translib serves those paths today.
//
// Step 5 is kept for backward compatibility until MixedDbClient can serve
// everything DbClient does (sonic-net/sonic-gnmi#958).
//
// It returns the route, the resolved origin and, for routeDb, the target DB name.
func resolveRoute(prefix *gnmipb.Path, paths []*gnmipb.Path, strict bool) (dataRoute, string, string, error) {
	origin, pathErr, err := resolveOrigin(prefix, paths, strict)
	if err != nil {
		return routeTransl, "", "", err
	}

	switch {
	case origin == "openconfig":
		return routeTransl, origin, "", nil
	case IsNativeOrigin(origin):
		return routeMixedDb, origin, "", nil
	case origin != "" && strict:
		return routeTransl, origin, "", status.Errorf(codes.Unimplemented, "Unsupported origin: %s", origin)
	}

	route, targetDbName := legacyTargetRoute(prefix.GetTarget())
	if route == routeTransl && pathErr != nil {
		return routeTransl, "", "", pathErr
	}
	return route, origin, targetDbName, nil
}

// legacyTargetRoute is the SONiC target based dispatch used when a request has
// no supported origin. It returns routeTransl when the target is not a SONiC
// target, and the DB name for routeDb.
func legacyTargetRoute(target string) (dataRoute, string) {
	switch target {
	case "":
		return routeTransl, ""
	case "OTHERS":
		return routeNonDb, ""
	case "SHOW":
		return routeShow, ""
	case "EVENTS":
		return routeEvents, ""
	case "OPERATIONAL":
		return routeOperational, ""
	}
	if targetDbName, ok, _, _ := sdc.IsTargetDb(target); ok {
		return routeDb, targetDbName
	}
	return routeTransl, ""
}
