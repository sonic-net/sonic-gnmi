package configpathz

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"testing"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func tlsPeer(cn string, verified bool) context.Context {
	state := tls.ConnectionState{}
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: cn}}
	if verified {
		state.VerifiedChains = [][]*x509.Certificate{{cert}}
	} else {
		state.PeerCertificates = []*x509.Certificate{cert}
	}
	return peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{State: state}})
}

func newSource() *fakeSource {
	return &fakeSource{snapshot: &Snapshot{
		Principals: map[string]map[string]string{"alice": {"roles@": "ops"}},
		Rules: map[string]map[string]string{"r": {"role": "ops", "origin": OriginSonicDB, "target": "CONFIG_DB",
			"path": "/PORT[key=Ethernet0]", "mode": "READ", "action": "PERMIT"}},
	}}
}

func TestAuthorizerCheck(t *testing.T) {
	src := newSource()
	a := NewAuthorizer(src, testMatchers())
	allowed := req(RouteTarget, "CONFIG_DB", pathz.Mode_MODE_READ, elems("PORT", "Ethernet0"))
	for name, tc := range map[string]struct {
		ctx        context.Context
		req        Request
		restricted bool
		want       codes.Code
	}{
		"permitted":                {tlsPeer("alice", true), allowed, true, codes.OK},
		"other path":               {tlsPeer("alice", true), req(RouteTarget, "CONFIG_DB", pathz.Mode_MODE_READ, elems("PORT", "Ethernet4")), true, codes.PermissionDenied},
		"no route":                 {tlsPeer("alice", true), Request{Paths: allowed.Paths, Mode: allowed.Mode}, true, codes.PermissionDenied},
		"client without rules":     {tlsPeer("bob", true), Request{}, false, codes.OK},
		"unverified certificate":   {tlsPeer("bob", false), allowed, true, codes.PermissionDenied},
		"unverified named in rule": {tlsPeer("alice", false), allowed, true, codes.PermissionDenied},
		"no peer":                  {context.Background(), allowed, true, codes.PermissionDenied},
		"peer without TLS":         {peer.NewContext(context.Background(), &peer.Peer{}), allowed, true, codes.PermissionDenied},
	} {
		restricted, err := a.Check(tc.ctx, tc.req)
		if status.Code(err) != tc.want || restricted != tc.restricted {
			t.Errorf("%s: restricted=%v err=%v, want %v %s", name, restricted, err, tc.restricted, tc.want)
		}
	}

	src.err = errors.New("down")
	if _, err := a.Check(tlsPeer("bob", true), allowed); status.Code(err) != codes.Unavailable {
		t.Errorf("unavailable source: %v", err)
	}
	src.err = nil
	src.snapshot.Rules["r"]["action"] = "invalid"
	if _, err := a.Check(tlsPeer("bob", true), allowed); status.Code(err) != codes.Unavailable {
		t.Errorf("invalid policy: %v", err)
	}
}

func TestAuthorizerBindSnapshotsRequest(t *testing.T) {
	src := newSource()
	paths := []*gnmipb.Path{elems("PORT", "Ethernet0")}
	check := NewAuthorizer(src, testMatchers()).Bind(tlsPeer("alice", true), req(RouteTarget, "CONFIG_DB", pathz.Mode_MODE_READ, paths...))
	if err := check(); err != nil {
		t.Fatalf("permitted request: %v", err)
	}
	paths[0].Elem[1].Name = "Ethernet4"
	if err := check(); err != nil {
		t.Fatalf("bound request must not follow caller mutation: %v", err)
	}
	src.snapshot.Rules["r"]["action"] = "DENY"
	if err := check(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("recheck after policy change: %v", err)
	}
}

func TestAuthorizerClose(t *testing.T) {
	src := &fakeSource{}
	if err := NewAuthorizer(src, nil).Close(); err != nil || !src.closed {
		t.Fatalf("Close: %v, closed=%v", err, src.closed)
	}
}
