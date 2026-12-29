package gnmi

import (
	"context"
	"crypto/tls"
	"fmt"
	"testing"
	"time"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// TestResolveRoute checks the shared Get/Subscribe dispatch order: a supported
// origin always wins over the target, and the legacy SONiC target dispatch is
// only used when there is no supported origin. strict is how Subscribe calls
// it; Get is not strict.
func TestResolveRoute(t *testing.T) {
	ocPath := strToPath("/openconfig-acl:acl/acl-sets")
	ocPathWithOrigin := strToPath("openconfig:/openconfig-acl:acl/acl-sets")
	nativePathWithOrigin := strToPath("sonic-db:/CONFIG_DB/localhost/PORT")
	dbPath := strToPath("/PORT/Ethernet0")

	tests := []struct {
		desc       string
		prefix     *gnmipb.Path
		paths      []*gnmipb.Path
		wantRoute  dataRoute
		wantOrigin string
		wantDb     string
		wantCode   codes.Code
		strict     bool // only check strict (Subscribe) mode
		lenient    bool // only check non-strict (Get) mode
	}{
		// An explicit origin wins over any target.
		{desc: "openconfig origin, no target", prefix: &gnmipb.Path{Origin: "openconfig"}, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl, wantOrigin: "openconfig"},
		{desc: "openconfig origin, DB target", prefix: &gnmipb.Path{Origin: "openconfig", Target: "COUNTERS_DB"}, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl, wantOrigin: "openconfig"},
		{desc: "openconfig origin, OTHERS target", prefix: &gnmipb.Path{Origin: "openconfig", Target: "OTHERS"}, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl, wantOrigin: "openconfig"},
		{desc: "openconfig origin, SHOW target", prefix: &gnmipb.Path{Origin: "openconfig", Target: "SHOW"}, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl, wantOrigin: "openconfig"},
		{desc: "openconfig origin, OPERATIONAL target", prefix: &gnmipb.Path{Origin: "openconfig", Target: "OPERATIONAL"}, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl, wantOrigin: "openconfig"},
		{desc: "openconfig origin in path, DB target", prefix: &gnmipb.Path{Target: "COUNTERS_DB"}, paths: []*gnmipb.Path{ocPathWithOrigin}, wantRoute: routeTransl, wantOrigin: "openconfig"},
		{desc: "sonic-db origin, no target", prefix: &gnmipb.Path{Origin: "sonic-db"}, paths: []*gnmipb.Path{dbPath}, wantRoute: routeMixedDb, wantOrigin: "sonic-db"},
		{desc: "sonic-db origin, DB target", prefix: &gnmipb.Path{Origin: "sonic-db", Target: "CONFIG_DB"}, paths: []*gnmipb.Path{dbPath}, wantRoute: routeMixedDb, wantOrigin: "sonic-db"},
		{desc: "sonic-db origin in path, OTHERS target", prefix: &gnmipb.Path{Target: "OTHERS"}, paths: []*gnmipb.Path{nativePathWithOrigin}, wantRoute: routeMixedDb, wantOrigin: "sonic-db"},

		// Origin conflicts within paths.
		{desc: "path origin conflict", prefix: &gnmipb.Path{}, paths: []*gnmipb.Path{ocPathWithOrigin, nativePathWithOrigin}, wantCode: codes.Unimplemented},
		{desc: "strict: path origin conflict, DB target", strict: true, prefix: &gnmipb.Path{Target: "APPL_DB"}, paths: []*gnmipb.Path{strToPath("PORT_TABLE:/Ethernet0"), strToPath("LAG_TABLE:/PortChannel1")}, wantCode: codes.Unimplemented},
		{desc: "lenient: path origin conflict, DB target (legacy)", lenient: true, prefix: &gnmipb.Path{Target: "APPL_DB"}, paths: []*gnmipb.Path{strToPath("PORT_TABLE:/Ethernet0"), strToPath("LAG_TABLE:/PortChannel1")}, wantRoute: routeDb, wantDb: "APPL_DB"},

		// Subscribe (strict) rejects other origins and prefix/path conflicts.
		{desc: "strict: unsupported origin", strict: true, prefix: &gnmipb.Path{Origin: "openconfig-interfaces"}, paths: []*gnmipb.Path{ocPath}, wantCode: codes.Unimplemented},
		{desc: "strict: unsupported origin, DB target", strict: true, prefix: &gnmipb.Path{Origin: "foo", Target: "COUNTERS_DB"}, paths: []*gnmipb.Path{dbPath}, wantCode: codes.Unimplemented},
		{desc: "strict: prefix and path origin conflict", strict: true, prefix: &gnmipb.Path{Origin: "openconfig"}, paths: []*gnmipb.Path{nativePathWithOrigin}, wantCode: codes.InvalidArgument},

		// Get (non-strict) keeps its existing handling of other origins, such as
		// the YANG module names that gnmi_get sends, and uses the prefix origin.
		{desc: "lenient: module name origin, no target", lenient: true, prefix: &gnmipb.Path{Origin: "openconfig-interfaces"}, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl, wantOrigin: "openconfig-interfaces"},
		{desc: "lenient: other origin, DB target (legacy)", lenient: true, prefix: &gnmipb.Path{Origin: "foo", Target: "COUNTERS_DB"}, paths: []*gnmipb.Path{dbPath}, wantRoute: routeDb, wantOrigin: "foo", wantDb: "COUNTERS_DB"},
		{desc: "lenient: prefix origin used over path origin", lenient: true, prefix: &gnmipb.Path{Origin: "openconfig"}, paths: []*gnmipb.Path{nativePathWithOrigin}, wantRoute: routeTransl, wantOrigin: "openconfig"},

		// No origin: unset origin means openconfig, except for the legacy SONiC targets.
		{desc: "nil prefix", prefix: nil, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl},
		{desc: "no origin, no target", prefix: &gnmipb.Path{}, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl},
		{desc: "no origin, DB target (legacy)", prefix: &gnmipb.Path{Target: "COUNTERS_DB"}, paths: []*gnmipb.Path{dbPath}, wantRoute: routeDb, wantDb: "COUNTERS_DB"},
		{desc: "no origin, OTHERS target (legacy)", prefix: &gnmipb.Path{Target: "OTHERS"}, paths: []*gnmipb.Path{dbPath}, wantRoute: routeNonDb},
		{desc: "no origin, SHOW target (legacy)", prefix: &gnmipb.Path{Target: "SHOW"}, paths: []*gnmipb.Path{dbPath}, wantRoute: routeShow},
		{desc: "no origin, EVENTS target (legacy)", prefix: &gnmipb.Path{Target: "EVENTS"}, paths: []*gnmipb.Path{dbPath}, wantRoute: routeEvents},
		{desc: "no origin, OPERATIONAL target (legacy)", prefix: &gnmipb.Path{Target: "OPERATIONAL"}, paths: []*gnmipb.Path{dbPath}, wantRoute: routeOperational},
		{desc: "no origin, other target", prefix: &gnmipb.Path{Target: "OC_YANG"}, paths: []*gnmipb.Path{ocPath}, wantRoute: routeTransl},
	}

	for _, tt := range tests {
		for _, strict := range []bool{true, false} {
			if (tt.strict && !strict) || (tt.lenient && strict) {
				continue
			}
			t.Run(fmt.Sprintf("%s/strict=%v", tt.desc, strict), func(t *testing.T) {
				route, origin, db, err := resolveRoute(tt.prefix, tt.paths, strict)
				if got := status.Code(err); got != tt.wantCode {
					t.Fatalf("got code %v (err %v), want %v", got, err, tt.wantCode)
				}
				if err != nil {
					return
				}
				if route != tt.wantRoute || origin != tt.wantOrigin || db != tt.wantDb {
					t.Errorf("got (%v, %q, %q), want (%v, %q, %q)", route, origin, db, tt.wantRoute, tt.wantOrigin, tt.wantDb)
				}
			})
		}
	}
}

// TestGetOriginPrecedence checks that Get follows a supported origin instead
// of the target, as Subscribe already does (sonic-net/sonic-gnmi#958).
func TestGetOriginPrecedence(t *testing.T) {
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	conn, err := grpc.Dial(targetAddr, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := gnmipb.NewGNMIClient(conn)

	ocPath := "/openconfig-interfaces:interfaces/interface[name=Ethernet68]/config"

	tests := []struct {
		desc     string
		prefix   *gnmipb.Path
		path     *gnmipb.Path
		wantCode codes.Code
	}{
		{
			desc:     "no origin, DB target keeps legacy DbClient",
			prefix:   &gnmipb.Path{Target: "CONFIG_DB"},
			path:     strToPath("/PORT/Ethernet68"),
			wantCode: codes.OK,
		},
		{
			desc:     "openconfig prefix origin wins over DB target",
			prefix:   &gnmipb.Path{Origin: "openconfig", Target: "CONFIG_DB"},
			path:     strToPath(ocPath),
			wantCode: codes.OK,
		},
		{
			desc:     "openconfig path origin wins over DB target",
			prefix:   &gnmipb.Path{Target: "CONFIG_DB"},
			path:     strToPath("openconfig:" + ocPath),
			wantCode: codes.OK,
		},
		{
			desc:     "sonic-db path origin wins over DB target",
			prefix:   &gnmipb.Path{Target: "CONFIG_DB"},
			path:     strToPath("sonic-db:/CONFIG_DB/localhost/PORT/Ethernet68"),
			wantCode: codes.OK,
		},
		{
			desc:     "module name origin from gnmi_get is still served by translib",
			prefix:   &gnmipb.Path{},
			path:     strToPath("openconfig-interfaces:/interfaces/interface[name=Ethernet68]/config"),
			wantCode: codes.OK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req := &gnmipb.GetRequest{
				Prefix:   tt.prefix,
				Path:     []*gnmipb.Path{tt.path},
				Encoding: gnmipb.Encoding_JSON_IETF,
			}
			_, err := gClient.Get(ctx, req)
			if got := status.Code(err); got != tt.wantCode {
				t.Fatalf("got code %v (err %v), want %v", got, err, tt.wantCode)
			}
		})
	}
}
