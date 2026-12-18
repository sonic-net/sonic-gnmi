package interceptors

import (
	"context"

	"github.com/sonic-net/sonic-gnmi/pkg/interceptors/dpuproxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DPUForwardAuth authenticates and authorizes DPU-forwarded RPCs before routing.
// Local handlers retain responsibility for their existing authentication checks.
type DPUForwardAuth struct {
	AuthorizeForward func(context.Context, bool) (context.Context, error)
}

// NewDPUForwardAuth creates the forward authorization stage. A nil callback
// rejects DPU-forwarded methods, including when server authentication is disabled.
func NewDPUForwardAuth(authorizeForward func(context.Context, bool) (context.Context, error)) *DPUForwardAuth {
	return &DPUForwardAuth{AuthorizeForward: authorizeForward}
}

func (a *DPUForwardAuth) authorizeForward(ctx context.Context, method string) (context.Context, bool, error) {
	if !dpuproxy.ExtractTargetMetadata(ctx).IsDPUTarget() {
		return ctx, false, nil
	}
	entry, found := dpuproxy.LookupForwardableMethod(method)
	if !found || entry.Mode != dpuproxy.ForwardToDPU {
		// Unknown DPU methods are rejected by the router, as before.
		return ctx, false, nil
	}
	if a.AuthorizeForward == nil {
		return ctx, true, status.Error(codes.Unauthenticated, "DPU forwarding requires an authorizer")
	}
	ctx, err := a.AuthorizeForward(ctx, entry.WriteAccess)
	return ctx, true, err
}

// UnaryInterceptor authorizes forwarded unary RPCs before invoking the router.
func (a *DPUForwardAuth) UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		ctx, _, err := a.authorizeForward(ctx, info.FullMethod)
		if err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

type authorizedServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *authorizedServerStream) Context() context.Context { return s.ctx }

// StreamInterceptor preserves the authenticated context for the router and backend.
func (a *DPUForwardAuth) StreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		ctx, forwarded, err := a.authorizeForward(ss.Context(), info.FullMethod)
		if err != nil {
			return err
		}
		if forwarded {
			ss = &authorizedServerStream{ServerStream: ss, ctx: ctx}
		}
		return handler(srv, ss)
	}
}
