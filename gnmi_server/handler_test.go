package gnmi

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	pb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/sonic-net/sonic-gnmi/common_utils"
	"github.com/sonic-net/sonic-gnmi/pkg/ipdenylist"
	sdc "github.com/sonic-net/sonic-gnmi/sonic_data_client"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestSetWriteDenylist(t *testing.T) {
	policy, err := ipdenylist.New([]string{"192.0.2.0/24", "2001:db8::/32"})
	if err != nil {
		t.Fatal(err)
	}
	path := &pb.Path{Elem: []*pb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT"}}}
	requests := map[string]*pb.SetRequest{
		"update":  {Update: []*pb.Update{{Path: path}}},
		"replace": {Replace: []*pb.Update{{Path: path}}},
		"delete":  {Delete: []*pb.Path{path}},
		"native":  {Prefix: &pb.Path{Origin: "sonic-db"}, Update: []*pb.Update{{Path: path}}},
		"empty":   {},
	}
	for _, tt := range []struct {
		name string
		addr net.Addr
		deny bool
	}{
		{"blocked IPv4", &net.TCPAddr{IP: net.ParseIP("192.0.2.1")}, true},
		{"blocked IPv6", &net.TCPAddr{IP: net.ParseIP("2001:db8::1")}, true},
		{"mapped IPv4", &net.TCPAddr{IP: net.ParseIP("::ffff:192.0.2.1")}, true},
		{"allowed IPv4", &net.TCPAddr{IP: net.ParseIP("198.51.100.1")}, false},
		{"allowed IPv6", &net.TCPAddr{IP: net.ParseIP("2001:db9::1")}, false},
		{"Unix socket", &net.UnixAddr{Name: "gnmi.sock", Net: "unix"}, false},
		{"missing peer", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for name, request := range requests {
				t.Run(name, func(t *testing.T) {
					s, err := NewGNMIHandler(&Config{
						EnableTranslibWrite: true,
						EnableNativeWrite:   true,
						WriteDenylist:       policy,
					})
					if err != nil {
						t.Fatal(err)
					}
					called := false
					s.ReqFromMaster = func(*pb.SetRequest, *uint128) error {
						called = true
						return status.Error(codes.FailedPrecondition, "reached arbitration")
					}
					ctx := context.Background()
					if tt.addr != nil {
						ctx = peer.NewContext(ctx, &peer.Peer{Addr: tt.addr})
					}
					response, err := s.Set(ctx, request)
					want := codes.FailedPrecondition
					if tt.deny {
						want = codes.PermissionDenied
					}
					if response != nil || status.Code(err) != want || called == tt.deny {
						t.Fatalf("Set = (%v, %v), arbitration=%t; want code %v, arbitration=%t",
							response, err, called, want, !tt.deny)
					}
				})
			}
		})
	}
}

func TestAuthenticateWriteDenylist(t *testing.T) {
	policy, err := ipdenylist.New([]string{"192.0.2.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	// Valid credentials and a read-write role must not override the denylist.
	credentialChecks := 0
	patch := gomonkey.ApplyFunc(BasicAuthenAndAuthor, func(ctx context.Context) (context.Context, error) {
		credentialChecks++
		rc, ctx := common_utils.GetContext(ctx)
		rc.Auth.User, rc.Auth.Roles = "fixture", []string{"gnoi_readwrite"}
		return ctx, nil
	})
	defer patch.Reset()
	blocked := &net.TCPAddr{IP: net.ParseIP("192.0.2.1")}
	for _, auth := range []AuthTypes{{}, {"password": true}} {
		cfg := &Config{UserAuth: auth, WriteDenylist: policy}
		for _, tt := range []struct {
			name  string
			addr  net.Addr
			write bool
			want  codes.Code
		}{
			{"blocked write", blocked, true, codes.PermissionDenied},
			{"blocked read", blocked, false, codes.OK},
			{"allowed write", &net.TCPAddr{IP: net.ParseIP("198.51.100.1")}, true, codes.OK},
			{"Unix write", &net.UnixAddr{Name: "gnmi.sock", Net: "unix"}, true, codes.OK},
			{"missing peer write", nil, true, codes.PermissionDenied},
		} {
			t.Run(fmt.Sprintf("%s/auth=%v", tt.name, auth.Any()), func(t *testing.T) {
				ctx := context.Background()
				if tt.addr != nil {
					ctx = peer.NewContext(ctx, &peer.Peer{Addr: tt.addr})
				}
				before := credentialChecks
				_, err := authenticate(cfg, ctx, "gnoi", tt.write)
				if status.Code(err) != tt.want {
					t.Fatalf("authenticate = %v, want %v", err, tt.want)
				}
				if tt.want == codes.PermissionDenied && credentialChecks != before {
					t.Fatal("credentials checked before the source denylist")
				}
			})
		}
	}

	// DPU-forwarded gNOI RPCs share the same write classification.
	forward := NewDPUForwardAuthorizer(&Config{UserAuth: AuthTypes{"password": true}, WriteDenylist: policy})
	ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: blocked})
	if _, err := forward(ctx, true); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("forwarded write = %v, want PermissionDenied", err)
	}
	if _, err := forward(ctx, false); err != nil {
		t.Fatalf("forwarded read = %v, want nil", err)
	}
}

func TestNewGNMIHandler(t *testing.T) {
	// Occupied transport endpoints must not be opened, removed or replaced.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	socket := filepath.Join(t.TempDir(), "existing.sock")
	if err := os.WriteFile(socket, []byte("owned by caller"), 0600); err != nil {
		t.Fatal(err)
	}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(newFileServer, func(*Config) *FileServer { t.Fatal("constructed File service"); return nil })
	patches.ApplyFunc(NewGNSIAuthzServer, func(*Server) *GNSIAuthzServer { t.Fatal("constructed Authz"); return nil })
	patches.ApplyFunc(NewGNSIPathzServer, func(*Server) *GNSIPathzServer { t.Fatal("constructed Pathz"); return nil })
	patches.ApplyFunc(NewGNSICertzServer, func(*Server) *GNSICertzServer { t.Fatal("constructed Certz"); return nil })
	patches.ApplyFunc(NewGNSICredentialzServer, func(*Server) *GNSICredentialzServer { t.Fatal("constructed Credentialz"); return nil })
	patches.ApplyFunc(NewDbJournal, func(string) (*DbJournal, error) { t.Fatal("constructed DB journal"); return nil, nil })
	oldJournal := *enableConfigDbJournal
	*enableConfigDbJournal = true
	t.Cleanup(func() { *enableConfigDbJournal = oldJournal })
	cfg := &Config{Port: int64(listener.Addr().(*net.TCPAddr).Port), UnixSocket: socket}
	s, err := NewGNMIHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if s.s != nil || s.udsServer != nil || s.lis != nil || s.udsListener != nil || s.Address() != "" {
		t.Fatal("handler owns a transport")
	}
	if s.gnsiAuthz != nil || s.gnsiPathz != nil || s.gnsiCertz != nil || s.gnsiCredentialz != nil || s.configDbJournal != nil {
		t.Fatal("handler constructed an unrelated service")
	}
	if s.clients == nil || s.SaveStartupConfig == nil || s.ReqFromMaster == nil {
		t.Fatal("handler state is incomplete")
	}
	if err := s.SaveStartupConfig(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(context.Background(), &pb.SetRequest{}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("read-only Set = %v", err)
	}
	if err := s.Serve(); err == nil {
		t.Fatal("handler unexpectedly serves a transport")
	}
	s.Stop()
	s.ForceStop()
	s.Cleanup()
	if data, err := os.ReadFile(socket); err != nil || string(data) != "owned by caller" {
		t.Fatalf("handler Stop changed caller's socket path: %q, %v", data, err)
	}
}

func TestNewGNMIHandlerRejectsUnsupportedPolicy(t *testing.T) {
	for _, cfg := range []*Config{nil, {PathzPolicy: true}, {AuthzPolicy: true}} {
		if s, err := NewGNMIHandler(cfg); err == nil || s != nil {
			t.Fatalf("NewGNMIHandler(%+v) = %v, %v; want rejection", cfg, s, err)
		}
	}
	t.Setenv("SONIC_GNMI_SHM_KEY", "invalid")
	if s, err := NewGNMIHandler(&Config{}); err == nil || s != nil {
		t.Fatalf("invalid shared memory configuration accepted: %v, %v", s, err)
	}
}

// Host the original *Server directly; no forwarding or per-RPC wrappers.
func handlerClient(t *testing.T, cfg *Config) (*Server, pb.GNMIClient) {
	t.Helper()
	s, err := NewGNMIHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1024 * 1024)
	host := grpc.NewServer()
	pb.RegisterGNMIServer(host, s)
	if services := host.GetServiceInfo(); len(services) != 1 {
		t.Fatalf("unexpected registered services: %v", services)
	}
	done := make(chan error, 1)
	go func() { done <- host.Serve(listener) }()
	t.Cleanup(func() {
		host.Stop()
		listener.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("host Serve: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("host did not stop")
		}
	})
	conn, err := grpc.Dial("passthrough:///handler", grpc.WithInsecure(), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		return listener.Dial()
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return s, pb.NewGNMIClient(conn)
}

func TestGNMIHandlerRPCs(t *testing.T) {
	ns, _ := sdcfg.GetDbDefaultNamespace()
	prepareDb(t, ns)
	for _, tt := range []struct {
		name string
		auth bool
		deny bool
	}{
		{name: "allowed"},
		{name: "unauthenticated", auth: true},
		{name: "writes denied", deny: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			auth := tt.auth
			cfg := &Config{EnableTranslibWrite: true, Threshold: 100, UserAuth: AuthTypes{"jwt": auth}}
			if tt.deny {
				var err error
				cfg.WriteDenylist, err = ipdenylist.New([]string{"192.0.2.0/24"})
				if err != nil {
					t.Fatal(err)
				}
			}
			s, client := handlerClient(t, cfg)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			path := &pb.Path{Elem: []*pb.PathElem{{Name: "COUNTERS"}, {Name: "Ethernet68"}}}
			prefix := &pb.Path{Target: "COUNTERS_DB"}
			want := codes.OK
			if auth {
				want = codes.Unauthenticated
			}
			response, err := client.Get(ctx, &pb.GetRequest{Prefix: prefix, Path: []*pb.Path{path}, Encoding: pb.Encoding_JSON_IETF})
			if status.Code(err) != want {
				t.Fatalf("Get = %v, want %v", err, want)
			}
			if !auth && (len(response.GetNotification()) == 0 || len(response.GetNotification()[0].GetUpdate()) == 0) {
				t.Fatal("Get returned no data")
			}
			// Exercise Set policy and its success callback without changing configuration.
			saved := make(chan struct{}, 1)
			s.SaveStartupConfig = func() error { saved <- struct{}{}; return nil }
			setWant := want
			if tt.deny {
				// bufconn has no IP address and is denied by an enabled policy.
				setWant = codes.PermissionDenied
			}
			if _, err := client.Set(ctx, &pb.SetRequest{}); status.Code(err) != setWant {
				t.Fatalf("Set = %v, want %v", err, setWant)
			}
			if !auth && !tt.deny {
				select {
				case <-saved:
				default:
					t.Fatal("successful Set did not save startup configuration")
				}
			} else if len(saved) != 0 {
				t.Fatal("rejected Set saved startup configuration")
			}
			if !auth && !tt.deny {
				// A failed save after an applied Set reaches the client.
				s.SaveStartupConfig = func() error { return status.Error(codes.Unavailable, "config is busy, retry later") }
				if _, err := client.Set(ctx, &pb.SetRequest{}); status.Code(err) != codes.Unavailable {
					t.Fatalf("Set with busy save = %v, want Unavailable", err)
				}
			}
			subCtx, subCancel := context.WithCancel(ctx)
			defer subCancel()
			stream, err := client.Subscribe(subCtx)
			if err != nil {
				t.Fatal(err)
			}
			if err := stream.Send(&pb.SubscribeRequest{Request: &pb.SubscribeRequest_Subscribe{Subscribe: &pb.SubscriptionList{
				Prefix: prefix, Subscription: []*pb.Subscription{{Path: path}}, Mode: pb.SubscriptionList_ONCE,
			}}}); err != nil {
				t.Fatal(err)
			}
			updates, synced := 0, false
			if auth {
				response, err := stream.Recv()
				if status.Code(err) != codes.Unauthenticated || response != nil {
					t.Fatalf("unauthenticated Subscribe = (%v, %v), want no response and Unauthenticated", response, err)
				}
			} else {
				for {
					response, err := stream.Recv()
					if err != nil {
						t.Fatalf("Subscribe = %v, want data and sync", err)
					}
					updates += len(response.GetUpdate().GetUpdate())
					synced = synced || response.GetSyncResponse()
					if synced {
						break
					}
				}
			}
			if !auth && (updates == 0 || !synced) {
				t.Fatalf("Subscribe updates=%d, synced=%t", updates, synced)
			}
			subCancel()
			deadline := time.Now().Add(time.Second)
			for {
				s.cMu.Lock()
				remaining := len(s.clients)
				s.cMu.Unlock()
				if remaining == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("Subscribe leaked %d clients", remaining)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

type savedClient struct {
	sdc.Client
	saved bool
}

func (c savedClient) Saved() bool { return c.saved }

func TestSaveAfterSet(t *testing.T) {
	busy := status.Error(codes.Unavailable, "config is busy, retry later")
	for _, tc := range []struct {
		name    string
		dc      sdc.Client
		wantErr error
		calls   int
	}{
		{"saved by data client skips callback", savedClient{saved: true}, nil, 0},
		{"not saved runs callback and returns its error", savedClient{saved: false}, busy, 1},
		{"client without Saved runs callback", nil, busy, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := &Server{SaveStartupConfig: func() error { calls++; return busy }}
			if err := s.saveAfterSet(tc.dc); err != tc.wantErr || calls != tc.calls {
				t.Fatalf("err = %v, calls = %d; want %v, %d", err, calls, tc.wantErr, tc.calls)
			}
		})
	}
}
