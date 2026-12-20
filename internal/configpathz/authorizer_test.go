package configpathz

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"testing"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestAuthorizerCheck(t *testing.T) {
	src := &fakeSource{snapshot: &Snapshot{
		Principals: map[string]map[string]string{"alice": {"roles@": "ops"}},
		Rules:      map[string]map[string]string{"r": {"role": "ops", "path": "/interfaces", "mode": "READ", "action": "PERMIT"}},
	}}
	a := NewAuthorizer(src, nil)
	paths := []*pb.Path{{Elem: []*pb.PathElem{{Name: "interfaces"}}}}
	tlsPeer := func(cn string) context.Context {
		cert := &x509.Certificate{Subject: pkix.Name{CommonName: cn}}
		return peer.NewContext(context.Background(), &peer.Peer{
			AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}},
		})
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		mode pathz.Mode
		want codes.Code
	}{
		"enrolled with permit":    {tlsPeer("alice"), pathz.Mode_MODE_READ, codes.OK},
		"enrolled without WRITE":  {tlsPeer("alice"), pathz.Mode_MODE_WRITE, codes.PermissionDenied},
		"unenrolled keeps access": {tlsPeer("bob"), pathz.Mode_MODE_WRITE, codes.OK},
		"no peer":                 {context.Background(), pathz.Mode_MODE_READ, codes.PermissionDenied},
		"peer without TLS":        {peer.NewContext(context.Background(), &peer.Peer{}), pathz.Mode_MODE_READ, codes.PermissionDenied},
	} {
		if err := a.Check(tc.ctx, nil, paths, tc.mode); status.Code(err) != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}

	src.err = errors.New("down")
	if err := a.Check(tlsPeer("bob"), nil, paths, pathz.Mode_MODE_READ); status.Code(err) != codes.Unavailable {
		t.Errorf("unavailable source: %v", err)
	}
	src.err = nil
	src.snapshot.Rules["r"]["action"] = "invalid"
	if err := a.Check(tlsPeer("bob"), nil, paths, pathz.Mode_MODE_READ); status.Code(err) != codes.Unavailable {
		t.Errorf("invalid policy: %v", err)
	}
}

func TestAuthorizerBindSnapshotsRequest(t *testing.T) {
	src := &fakeSource{snapshot: &Snapshot{
		Principals: map[string]map[string]string{"alice": {"roles@": "ops"}},
		Rules:      map[string]map[string]string{"r": {"role": "ops", "path": "/interfaces", "mode": "READ", "action": "PERMIT"}},
	}}
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: "alice"}}
	ctx := peer.NewContext(context.Background(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}},
	})
	paths := []*pb.Path{{Elem: []*pb.PathElem{{Name: "interfaces"}}}}
	check := NewAuthorizer(src, nil).Bind(ctx, nil, paths, pathz.Mode_MODE_READ)
	if err := check(); err != nil {
		t.Fatalf("permitted request: %v", err)
	}
	paths[0].Elem[0].Name = "system"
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
