package configpathz

import (
	"context"
	"io"

	log "github.com/golang/glog"
	"github.com/golang/protobuf/proto"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// The policy is reloaded on every check so rule changes need no restart.
type Authorizer struct {
	source    Source
	normalize func(*gnmipb.Path) error
}

func NewAuthorizer(source Source, normalize func(*gnmipb.Path) error) *Authorizer {
	return &Authorizer{source: source, normalize: normalize}
}

// Unavailable means the policy could not be loaded and the request fails closed.
func (a *Authorizer) Check(ctx context.Context, prefix *gnmipb.Path, paths []*gnmipb.Path, mode pathz.Mode) error {
	policy, err := Load(ctx, a.source, a.normalize)
	if err != nil {
		log.Warningf("CONFIG_DB Pathz policy unavailable: %v", err)
		return status.Error(codes.Unavailable, "Path authorization policy unavailable")
	}
	var cn string
	if pr, ok := peer.FromContext(ctx); ok {
		if info, ok := pr.AuthInfo.(credentials.TLSInfo); ok {
			cn = VerifiedCommonName(info.State)
		}
	}
	if !policy.Permits(cn, prefix, paths, mode) {
		return status.Error(codes.PermissionDenied, "Request denied by path authorization")
	}
	return nil
}

// Bind snapshots the request so later checks are unaffected by in-place path
// changes made by the backends. The returned func rechecks with current policy.
func (a *Authorizer) Bind(ctx context.Context, prefix *gnmipb.Path, paths []*gnmipb.Path, mode pathz.Mode) func() error {
	var boundPrefix *gnmipb.Path
	if prefix != nil {
		boundPrefix = proto.Clone(prefix).(*gnmipb.Path)
	}
	boundPaths := make([]*gnmipb.Path, len(paths))
	for i, path := range paths {
		if path != nil {
			boundPaths[i] = proto.Clone(path).(*gnmipb.Path)
		}
	}
	return func() error { return a.Check(ctx, boundPrefix, boundPaths, mode) }
}

func (a *Authorizer) Close() error {
	if c, ok := a.source.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
