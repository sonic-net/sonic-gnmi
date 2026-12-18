package interceptors

import (
	"context"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/sonic-net/sonic-gnmi/pkg/interceptors/dpuproxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestForwardRequiresAuthorizer(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"x-sonic-ss-target-type", "dpu", "x-sonic-ss-target-index", "0"))
	resolves := 0
	patch := gomonkey.ApplyMethod(reflect.TypeOf(&dpuproxy.DPUResolver{}), "GetDPUInfo",
		func(_ *dpuproxy.DPUResolver, _ context.Context, _ string) (*dpuproxy.DPUInfo, error) {
			resolves++
			return nil, status.Error(codes.NotFound, "isolated resolver")
		})
	defer patch.Reset()
	sc, err := NewServerChain(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	p := sc.chain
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
			err := p.StreamInterceptor()(nil, &accessLogServerStream{ctx: ctx},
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
				authCalls, resolves, probes, forwards := 0, 0, 0, 0
				sc, err := NewServerChain(func(ctx context.Context, write bool) (context.Context, error) {
					authCalls++
					if write != method.write {
						t.Errorf("write access = %v, want %v", write, method.write)
					}
					if code != codes.OK {
						return ctx, status.Error(code, "denied")
					}
					return context.WithValue(ctx, identityKey{}, "authenticated"), nil
				})
				if err != nil {
					t.Fatal(err)
				}
				defer sc.Close()
				chain := sc.chain
				p := chain.interceptors[1].(*dpuproxy.DPUProxy)
				checkContext := func(ctx context.Context) {
					t.Helper()
					if ctx.Value(identityKey{}) != "authenticated" {
						t.Error("authenticated context lost")
					}
				}
				patches.ApplyMethod(reflect.TypeOf(&dpuproxy.DPUResolver{}), "GetDPUInfo",
					func(_ *dpuproxy.DPUResolver, ctx context.Context, _ string) (*dpuproxy.DPUInfo, error) {
						resolves++
						checkContext(ctx)
						return &dpuproxy.DPUInfo{Index: "0", Reachable: true}, nil
					})
				patches.ApplyPrivateMethod(reflect.TypeOf(p), "getConnection",
					func(_ *dpuproxy.DPUProxy, ctx context.Context, _, _ string, _ []string) (*grpc.ClientConn, error) {
						probes++
						checkContext(ctx)
						return nil, nil
					})
				for _, name := range []string{"forwardTimeRequest", "forwardOSVerifyRequest", "forwardOSActivateRequest"} {
					patches.ApplyPrivateMethod(reflect.TypeOf(p), name,
						func(_ *dpuproxy.DPUProxy, ctx context.Context, _ *grpc.ClientConn, _ interface{}) (interface{}, error) {
							forwards++
							checkContext(ctx)
							return nil, nil
						})
				}
				patches.ApplyPrivateMethod(reflect.TypeOf(p), "forwardStream",
					func(_ *dpuproxy.DPUProxy, ctx context.Context, _ *grpc.ClientConn, ss grpc.ServerStream, _ *grpc.StreamServerInfo) error {
						forwards++
						checkContext(ctx)
						checkContext(ss.Context())
						return nil
					})
				if method.stream {
					err = chain.StreamInterceptor()(nil, &accessLogServerStream{ctx: ctx},
						&grpc.StreamServerInfo{FullMethod: method.method},
						func(interface{}, grpc.ServerStream) error {
							t.Error("forwarding reached local stream handler")
							return nil
						})
				} else {
					_, err = chain.UnaryInterceptor()(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method.method},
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

func TestForwardAuthorizationScope(t *testing.T) {
	for _, tt := range []struct {
		name   string
		target string
		method string
		code   codes.Code
	}{
		{"no target", "", "/gnoi.system.System/Time", codes.OK},
		{"NPU target", "npu", "/gnoi.system.System/Time", codes.OK},
		{"non-DPU unknown", "", "/unknown.Service/Method", codes.OK},
		{"DPU unknown", "dpu", "/unknown.Service/Method", codes.Unimplemented},
		{"local reboot", "dpu", "/gnoi.system.System/Reboot", codes.OK},
		{"local transfer", "dpu", "/gnoi.file.File/TransferToRemote", codes.OK},
		{"reflection v1", "dpu", "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo", codes.OK},
		{"reflection alpha", "dpu", "/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo", codes.OK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			authCalls := 0
			sc, err := NewServerChain(func(ctx context.Context, _ bool) (context.Context, error) {
				authCalls++
				return ctx, status.Error(codes.PermissionDenied, "unexpected authorization")
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sc.Close()
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
				dpuproxy.MetadataKeyTargetType, tt.target, dpuproxy.MetadataKeyTargetIndex, "0"))
			handlerCalls := 0
			checkContext := func(got context.Context) {
				t.Helper()
				handlerCalls++
				if got != ctx {
					t.Error("passthrough context changed")
				}
			}
			_, unaryErr := sc.chain.UnaryInterceptor()(ctx, nil,
				&grpc.UnaryServerInfo{FullMethod: tt.method},
				func(got context.Context, _ interface{}) (interface{}, error) {
					checkContext(got)
					return nil, nil
				})
			stream := &accessLogServerStream{ctx: ctx}
			streamErr := sc.chain.StreamInterceptor()(nil, stream,
				&grpc.StreamServerInfo{FullMethod: tt.method},
				func(_ interface{}, ss grpc.ServerStream) error {
					if ss != stream {
						t.Error("passthrough stream changed")
					}
					checkContext(ss.Context())
					return nil
				})
			if status.Code(unaryErr) != tt.code || status.Code(streamErr) != tt.code {
				t.Fatalf("unary/stream = %v/%v, want %v", unaryErr, streamErr, tt.code)
			}
			wantHandlers := 2
			if tt.code != codes.OK {
				wantHandlers = 0
			}
			if authCalls != 0 || handlerCalls != wantHandlers {
				t.Fatalf("auth/handler calls = %d/%d, want 0/%d", authCalls, handlerCalls, wantHandlers)
			}
		})
	}
}
