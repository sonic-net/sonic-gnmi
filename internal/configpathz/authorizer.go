package configpathz

import (
	"context"
	"crypto/tls"
	"io"

	log "github.com/golang/glog"
	"github.com/golang/protobuf/proto"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// VerifiedCommonName returns the leaf CN of the verified chain only; peer
// certificates that were not verified must never name a client.
func VerifiedCommonName(state tls.ConnectionState) string {
	if len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 || state.VerifiedChains[0][0] == nil {
		return ""
	}
	return state.VerifiedChains[0][0].Subject.CommonName
}

// The policy is reloaded on every check so rule changes need no restart.
type Authorizer struct {
	source   Source
	matchers map[string]Matcher
}

func NewAuthorizer(source Source, matchers map[string]Matcher) *Authorizer {
	return &Authorizer{source: source, matchers: matchers}
}

// Check returns whether the client is governed by rules. A client that is not
// keeps existing access. Unavailable means the policy could not be loaded and
// the request fails closed.
func (a *Authorizer) Check(ctx context.Context, req Request) (bool, error) {
	policy, err := Load(ctx, a.source, a.matchers)
	if err != nil {
		log.Warningf("CONFIG_DB Pathz policy unavailable: %v", err)
		return true, status.Error(codes.Unavailable, "Path authorization policy unavailable")
	}
	var cn string
	if pr, ok := peer.FromContext(ctx); ok {
		if info, ok := pr.AuthInfo.(credentials.TLSInfo); ok {
			cn = VerifiedCommonName(info.State)
		}
	}
	if !policy.Restricts(cn) {
		return false, nil
	}
	if !policy.Permits(cn, req) {
		return true, status.Error(codes.PermissionDenied, "Request denied by path authorization")
	}
	return true, nil
}

// Bind snapshots the request so later checks are unaffected by in-place path
// changes made by the backends. The returned func rechecks with current policy.
func (a *Authorizer) Bind(ctx context.Context, req Request) func() error {
	bound := req
	if req.Prefix != nil {
		bound.Prefix = proto.Clone(req.Prefix).(*gnmipb.Path)
	}
	bound.Paths = make([]*gnmipb.Path, len(req.Paths))
	for i, path := range req.Paths {
		if path != nil {
			bound.Paths[i] = proto.Clone(path).(*gnmipb.Path)
		}
	}
	return func() error {
		_, err := a.Check(ctx, bound)
		return err
	}
}

func (a *Authorizer) Close() error {
	if c, ok := a.source.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
