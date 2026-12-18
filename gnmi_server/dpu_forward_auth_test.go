package gnmi

import (
	"context"
	"net"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	gnoifile "github.com/openconfig/gnoi/file"
	gnoios "github.com/openconfig/gnoi/os"
	system "github.com/openconfig/gnoi/system"
	"github.com/sonic-net/sonic-gnmi/common_utils"
	"github.com/sonic-net/sonic-gnmi/pkg/interceptors"
	"github.com/sonic-net/sonic-gnmi/pkg/interceptors/dpuproxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestDPUForwardAuthorizer(t *testing.T) {
	tcp := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{}})
	uds := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.UnixAddr{Net: "unix"}})
	for _, write := range []bool{false, true} {
		if _, err := NewDPUForwardAuthorizer(nil)(tcp, write); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("missing config: %v", err)
		}
		if _, err := NewDPUForwardAuthorizer(&Config{})(tcp, write); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("no-auth TCP: %v", err)
		}
		if _, err := NewDPUForwardAuthorizer(&Config{})(uds, write); err != nil {
			t.Fatalf("UDS: %v", err)
		}
		if _, err := NewDPUForwardAuthorizer(&Config{UserAuth: AuthTypes{"password": true}})(tcp, write); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("missing credentials: %v", err)
		}
	}

	for _, tt := range []struct {
		name  string
		roles []string
		read  codes.Code
		write codes.Code
	}{
		{"missing roles", nil, codes.PermissionDenied, codes.PermissionDenied},
		{"unrelated role", []string{"gnmi_readwrite"}, codes.PermissionDenied, codes.PermissionDenied},
		{"read only", []string{"gnoi_readonly"}, codes.OK, codes.PermissionDenied},
		{"read write", []string{"gnoi_readwrite"}, codes.OK, codes.OK},
		{"explicit deny", []string{"gnoi_readwrite", "gnoi_noaccess"}, codes.PermissionDenied, codes.PermissionDenied},
	} {
		t.Run(tt.name, func(t *testing.T) {
			patch := gomonkey.ApplyFunc(authenticate,
				func(_ *Config, ctx context.Context, target string, _ bool) (context.Context, error) {
					if target != "gnoi" {
						t.Errorf("target = %q", target)
					}
					rc, ctx := common_utils.GetContext(ctx)
					rc.Auth = common_utils.AuthInfo{User: "fixture", AuthEnabled: true, Roles: tt.roles}
					return ctx, nil
				})
			defer patch.Reset()
			for _, write := range []bool{false, true} {
				want := tt.read
				if write {
					want = tt.write
				}
				ctx, err := NewDPUForwardAuthorizer(&Config{})(tcp, write)
				if status.Code(err) != want {
					t.Fatalf("write=%v: got %v, want %v", write, err, want)
				}
				if err == nil {
					rc, _ := common_utils.GetContext(ctx)
					if rc.Auth.User != "fixture" {
						t.Fatal("authenticated context lost")
					}
				}
			}
		})
	}
}

func TestDPUForwardGlobalPolicyPrecedesProxy(t *testing.T) {
	// Server construction normally initializes shared counters and publishes
	// gNSI metadata. Keep this policy-ordering regression entirely local.
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(common_utils.InitCounters, func() {})
	patches.ApplyFuncReturn(NewGNSIAuthzServer, &GNSIAuthzServer{})
	patches.ApplyFuncReturn(NewGNSIPathzServer, &GNSIPathzServer{})
	patches.ApplyFuncReturn(NewGNSICertzServer, &GNSICertzServer{})
	patches.ApplyFuncReturn(NewGNSICredentialzServer, &GNSICredentialzServer{})
	var resolves atomic.Int32
	patches.ApplyMethod(reflect.TypeOf(&dpuproxy.DPUResolver{}), "GetDPUInfo",
		func(_ *dpuproxy.DPUResolver, _ context.Context, _ string) (*dpuproxy.DPUInfo, error) {
			resolves.Add(1)
			return nil, status.Error(codes.NotFound, "isolated resolver")
		})
	policy, err := os.CreateTemp(".", "v034-policy-*.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(policy.Name()) })
	if _, err := policy.WriteString(`{"name":"v034","allow_rules":[{"name":"unrelated","request":{"paths":["/not.forwarded.Service/*"]}}]}`); err != nil {
		policy.Close()
		t.Fatal(err)
	}
	if err := policy.Close(); err != nil {
		t.Fatal(err)
	}
	var authCalls atomic.Int32
	chain, err := interceptors.NewServerChain(func(ctx context.Context, _ bool) (context.Context, error) {
		authCalls.Add(1)
		// If ordering regresses, stop before resolver or backend access.
		return ctx, status.Error(codes.Unauthenticated, "unexpected proxy authorization")
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { chain.Close() })
	srv, err := NewServer(&Config{
		BindAddress: "127.0.0.1", AuthzPolicy: true, AuthzPolicyFile: policy.Name(),
		EnableNativeWrite: true,
	}, nil, chain.GetServerOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.ForceStop)
	if srv.authzWatcher != nil {
		t.Cleanup(srv.authzWatcher.Close)
	}
	go srv.s.Serve(srv.lis)
	conn, err := grpc.NewClient(srv.Address(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(
		"x-sonic-ss-target-type", "dpu", "x-sonic-ss-target-index", "0"))
	_, timeErr := system.NewSystemClient(conn).Time(ctx, &system.TimeRequest{})
	_, verifyErr := gnoios.NewOSClient(conn).Verify(ctx, &gnoios.VerifyRequest{})
	_, activateErr := gnoios.NewOSClient(conn).Activate(ctx, &gnoios.ActivateRequest{})
	put, putErr := gnoifile.NewFileClient(conn).Put(ctx)
	if putErr == nil {
		_, putErr = put.CloseAndRecv()
	}
	pkg, pkgErr := system.NewSystemClient(conn).SetPackage(ctx)
	if pkgErr == nil {
		_, pkgErr = pkg.CloseAndRecv()
	}
	for method, err := range map[string]error{
		"Time": timeErr, "Verify": verifyErr, "Activate": activateErr, "Put": putErr, "SetPackage": pkgErr,
	} {
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: got %v, want policy PermissionDenied", method, err)
		}
	}
	if calls := authCalls.Load(); calls != 0 {
		t.Fatalf("policy-denied requests reached proxy authorizer %d times", calls)
	}
	if calls := resolves.Load(); calls != 0 {
		t.Fatalf("policy-denied requests reached resolver %d times", calls)
	}
}
