package dpuproxy

import (
	"context"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func allowTestForward(ctx context.Context, _ bool) (context.Context, error) {
	return ctx, nil
}

func TestForwardRequiresAuthorizer(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"x-sonic-ss-target-type", "dpu", "x-sonic-ss-target-index", "0"))
	resolves := 0
	patch := gomonkey.ApplyMethod(reflect.TypeOf(&DPUResolver{}), "GetDPUInfo",
		func(_ *DPUResolver, _ context.Context, _ string) (*DPUInfo, error) {
			resolves++
			return nil, status.Error(codes.NotFound, "isolated resolver")
		})
	defer patch.Reset()
	p := NewDPUProxy(&DPUResolver{})
	for _, method := range []string{
		"/gnoi.system.System/Time", "/gnoi.os.OS/Verify", "/gnoi.os.OS/Activate",
	} {
		t.Run(method, func(t *testing.T) {
			_, err := p.UnaryInterceptor()(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method},
				func(context.Context, interface{}) (interface{}, error) { return nil, nil })
			if status.Code(err) != codes.Unauthenticated {
				t.Fatalf("got %v, want Unauthenticated", err)
			}
		})
	}
	for _, method := range []string{"/gnoi.file.File/Put", "/gnoi.system.System/SetPackage"} {
		t.Run(method, func(t *testing.T) {
			err := p.StreamInterceptor()(nil, &mockServerStream{ctx: ctx},
				&grpc.StreamServerInfo{FullMethod: method},
				func(interface{}, grpc.ServerStream) error { return nil })
			if status.Code(err) != codes.Unauthenticated {
				t.Fatalf("got %v, want Unauthenticated", err)
			}
		})
	}
	if resolves != 0 {
		t.Fatalf("missing authorizer allowed %d resolver calls", resolves)
	}
}

func TestForwardAuthorization(t *testing.T) {
	methods := []struct {
		method string
		write  bool
		stream bool
	}{
		{"/gnoi.system.System/Time", false, false},
		{"/gnoi.os.OS/Verify", false, false},
		{"/gnoi.os.OS/Activate", true, false},
		{"/gnoi.file.File/Put", true, true},
		{"/gnoi.system.System/SetPackage", true, true},
	}
	type identityKey struct{}
	for _, method := range methods {
		for _, code := range []codes.Code{codes.Unauthenticated, codes.PermissionDenied, codes.OK} {
			t.Run(method.method+"/"+code.String(), func(t *testing.T) {
				patches := gomonkey.NewPatches()
				defer patches.Reset()
				ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
					"x-sonic-ss-target-type", "dpu", "x-sonic-ss-target-index", "0"))
				resolver := &DPUResolver{}
				p := NewDPUProxy(resolver)
				authCalls, resolves, probes, forwards := 0, 0, 0, 0
				p.AuthorizeForward = func(ctx context.Context, write bool) (context.Context, error) {
					authCalls++
					if write != method.write {
						t.Errorf("write access = %v, want %v", write, method.write)
					}
					if code != codes.OK {
						return ctx, status.Error(code, "denied")
					}
					return context.WithValue(ctx, identityKey{}, "authenticated"), nil
				}
				checkContext := func(ctx context.Context) {
					t.Helper()
					if ctx.Value(identityKey{}) != "authenticated" {
						t.Error("authenticated context lost")
					}
				}
				patches.ApplyMethod(reflect.TypeOf(resolver), "GetDPUInfo",
					func(_ *DPUResolver, ctx context.Context, _ string) (*DPUInfo, error) {
						resolves++
						checkContext(ctx)
						return &DPUInfo{Index: "0", Reachable: true}, nil
					})
				patches.ApplyPrivateMethod(reflect.TypeOf(p), "getConnection",
					func(_ *DPUProxy, ctx context.Context, _, _ string, _ []string) (*grpc.ClientConn, error) {
						probes++
						checkContext(ctx)
						return nil, nil
					})
				for _, name := range []string{"forwardTimeRequest", "forwardOSVerifyRequest", "forwardOSActivateRequest"} {
					patches.ApplyPrivateMethod(reflect.TypeOf(p), name,
						func(_ *DPUProxy, ctx context.Context, _ *grpc.ClientConn, _ interface{}) (interface{}, error) {
							forwards++
							checkContext(ctx)
							return nil, nil
						})
				}
				patches.ApplyPrivateMethod(reflect.TypeOf(p), "forwardStream",
					func(_ *DPUProxy, ctx context.Context, _ *grpc.ClientConn, ss grpc.ServerStream, _ *grpc.StreamServerInfo) error {
						forwards++
						checkContext(ctx)
						checkContext(ss.Context())
						return nil
					})
				var err error
				if method.stream {
					err = p.StreamInterceptor()(nil, &mockServerStream{ctx: ctx},
						&grpc.StreamServerInfo{FullMethod: method.method},
						func(interface{}, grpc.ServerStream) error {
							t.Error("forwarding reached local stream handler")
							return nil
						})
				} else {
					_, err = p.UnaryInterceptor()(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method.method},
						func(context.Context, interface{}) (interface{}, error) {
							t.Error("forwarding reached local handler")
							return nil, nil
						})
				}
				if status.Code(err) != code {
					t.Fatalf("got %v, want %v", err, code)
				}
				want := 0
				if code == codes.OK {
					want = 1
				}
				if authCalls != 1 || resolves != want || probes != want || forwards != want {
					t.Fatalf("calls auth/resolve/probe/backend = %d/%d/%d/%d; want 1/%d/%d/%d",
						authCalls, resolves, probes, forwards, want, want, want)
				}
			})
		}
	}
}
