package gnmi

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"github.com/sonic-net/sonic-gnmi/pathz_authorizer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// Outcomes recorded by running this file unchanged on master (a4f1926). It
// uses only code that exists on master so it can regenerate the table there.
const filePathzMasterOutcomes = `get alice no-path: ok
get alice /a/b: PermissionDenied
get alice /x: PermissionDenied
get bob /a/b: PermissionDenied
get no-user /a/b: Unauthenticated
get no-user no-path: ok
set alice delete /a/b: ok
set bob update /x: ok
set no-user delete /a/b: Unauthenticated
set no-user no-paths: Unauthenticated
`

func filePathzCtx(t *testing.T, user string) context.Context {
	if user == "" {
		return context.Background()
	}
	u, err := url.Parse("spiffe://example.org/ns/users/" + user)
	if err != nil {
		t.Fatal(err)
	}
	return peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{SPIFFEID: u}})
}

func filePathzOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	return status.Code(err).String()
}

func filePathzRun(t *testing.T) string {
	policy := &pathz.AuthorizationPolicy{
		Rules: []*pathz.AuthorizationRule{
			{
				Id:        "alice-read-a-b",
				Principal: &pathz.AuthorizationRule_User{User: "alice"},
				Path:      &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "a"}, {Name: "b"}}},
				Action:    pathz.Action_ACTION_PERMIT,
				Mode:      pathz.Mode_MODE_READ,
			},
			{
				Id:        "alice-write-a-b",
				Principal: &pathz.AuthorizationRule_User{User: "alice"},
				Path:      &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "a"}, {Name: "b"}}},
				Action:    pathz.Action_ACTION_PERMIT,
				Mode:      pathz.Mode_MODE_WRITE,
			},
			{
				Id:        "bob-deny-all",
				Principal: &pathz.AuthorizationRule_User{User: "bob"},
				Path:      &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "x"}}},
				Action:    pathz.Action_ACTION_DENY,
				Mode:      pathz.Mode_MODE_READ,
			},
		},
	}
	proc := &pathz_authorizer.GnmiAuthzProcessor{}
	if err := proc.UpdatePolicyFromProto(policy); err != nil {
		t.Fatal(err)
	}
	s := &Server{
		config:        &Config{PathzPolicy: true, EnableTranslibWrite: true},
		gnsiPathz:     &GNSIPathzServer{pathzProcessor: proc},
		ReqFromMaster: ReqFromMasterDisabledMA,
	}
	p := func(names ...string) *gnmipb.Path {
		path := &gnmipb.Path{}
		for _, n := range names {
			path.Elem = append(path.Elem, &gnmipb.PathElem{Name: n})
		}
		return path
	}

	var out strings.Builder
	get := func(user, label string, paths ...*gnmipb.Path) {
		_, err := s.Get(filePathzCtx(t, user), &gnmipb.GetRequest{Path: paths, Encoding: gnmipb.Encoding_JSON_IETF})
		code := filePathzOutcome(err)
		if err != nil {
			if c := status.Code(err); c != codes.PermissionDenied && c != codes.Unauthenticated {
				code = "ok"
			}
		} else {
			code = "ok"
		}
		fmt.Fprintf(&out, "get %s %s: %s\n", orNoUser(user), label, code)
	}
	set := func(user, label string, req *gnmipb.SetRequest) {
		_, err := s.Set(filePathzCtx(t, user), req)
		code := "ok"
		if c := status.Code(err); c == codes.PermissionDenied || c == codes.Unauthenticated {
			code = c.String()
		}
		fmt.Fprintf(&out, "set %s %s: %s\n", orNoUser(user), label, code)
	}
	upd := func(path *gnmipb.Path) *gnmipb.Update {
		return &gnmipb.Update{Path: path, Val: &gnmipb.TypedValue{Value: &gnmipb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`{}`)}}}
	}

	get("alice", "no-path")
	get("alice", "/a/b", p("a", "b"))
	get("alice", "/x", p("x"))
	get("bob", "/a/b", p("a", "b"))
	get("", "/a/b", p("a", "b"))
	get("", "no-path")
	set("alice", "delete /a/b", &gnmipb.SetRequest{Delete: []*gnmipb.Path{p("a", "b")}})
	set("bob", "update /x", &gnmipb.SetRequest{Update: []*gnmipb.Update{upd(p("x"))}})
	set("", "delete /a/b", &gnmipb.SetRequest{Delete: []*gnmipb.Path{p("a", "b")}})
	set("", "no-paths", &gnmipb.SetRequest{})
	return out.String()
}

func orNoUser(u string) string {
	if u == "" {
		return "no-user"
	}
	return u
}

func TestFilePathzMatchesMaster(t *testing.T) {
	got := filePathzRun(t)
	if got != filePathzMasterOutcomes {
		t.Fatalf("file-based pathz outcomes differ from master\n got:\n%s want:\n%s", got, filePathzMasterOutcomes)
	}
}
