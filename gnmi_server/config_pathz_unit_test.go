package gnmi

import (
	"context"
	"errors"
	"net/url"
	"testing"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"github.com/redis/go-redis/v9"
	"github.com/sonic-net/sonic-gnmi/internal/configpathz"
	"github.com/sonic-net/sonic-gnmi/pathz_authorizer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type closeSource struct{ client *redis.Client }

func (closeSource) Snapshot(context.Context) (*configpathz.Snapshot, error) {
	return &configpathz.Snapshot{}, nil
}

func (s closeSource) Close() error { return s.client.Close() }

func TestNewConfigPathz(t *testing.T) {
	a, err := newConfigPathz()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
}

type fakePathzProcessor struct {
	pathz_authorizer.GnmiAuthzProcessorInterface
	result *pathz_authorizer.Result
	err    error
	calls  int
}

func (f *fakePathzProcessor) AuthorizeWithPrefix(string, *pb.Path, *pb.Path, pathz.Mode) (*pathz_authorizer.Result, error) {
	f.calls++
	return f.result, f.err
}

func spiffeContext(t *testing.T, id string) context.Context {
	t.Helper()
	u, err := url.Parse(id)
	if err != nil {
		t.Fatal(err)
	}
	return peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{SPIFFEID: u}})
}

func TestFilePolicyBehaviorUnchanged(t *testing.T) {
	paths := []*pb.Path{{Elem: []*pb.PathElem{{Name: "interfaces"}}}}
	proc := &fakePathzProcessor{result: &pathz_authorizer.Result{Action: pathz.Action_ACTION_PERMIT}}
	s := &Server{config: &Config{PathzPolicy: true}, gnsiPathz: &GNSIPathzServer{pathzProcessor: proc}}

	if err := s.checkPathAccess(context.Background(), nil, paths, pathz.Mode_MODE_READ); err != nil {
		t.Fatalf("checkPathAccess must not enforce the file policy: %v", err)
	}
	if _, err := s.Get(context.Background(), &pb.GetRequest{Path: paths}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("Get without a user: %v", err)
	}
	ctx := spiffeContext(t, "spiffe://example.org/ns/users/alice")
	if _, err := s.Get(ctx, &pb.GetRequest{Path: paths}); status.Code(err) != codes.PermissionDenied || proc.calls != 1 {
		t.Fatalf("Get with paths: %v, calls=%d", err, proc.calls)
	}
}

func TestConfigPathzClosedOnStop(t *testing.T) {
	for name, stop := range map[string]func(*Server){
		"Stop":      func(s *Server) { s.Stop() },
		"ForceStop": func(s *Server) { s.ForceStop() },
	} {
		t.Run(name, func(t *testing.T) {
			client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
			s := newGNMIHandler(&Config{})
			s.configPathz = configpathz.NewAuthorizer(closeSource{client}, nil)
			stop(s)
			if err := client.Ping(context.Background()).Err(); !errors.Is(err, redis.ErrClosed) {
				t.Fatalf("client still open after %s: %v", name, err)
			}
		})
	}
}

func TestConfigDBPathzConfigurationRejected(t *testing.T) {
	if s, err := NewGNMIHandler(&Config{ConfigDBPathz: true}); err == nil || s != nil {
		t.Fatalf("standalone handler accepted CONFIG_DB Pathz: %v, %v", s, err)
	}
	tlsOpts := []grpc.ServerOption{grpc.MaxRecvMsgSize(1024)}
	for name, tc := range map[string]struct {
		cfg  *Config
		opts []grpc.ServerOption
	}{
		"file Pathz also enabled": {&Config{ConfigDBPathz: true, PathzPolicy: true, Port: 8080}, tlsOpts},
		"no TLS options":          {&Config{ConfigDBPathz: true, Port: 8080}, nil},
		"unix socket":             {&Config{ConfigDBPathz: true, Port: 8080, UnixSocket: "/tmp/gnmi-pathz.sock"}, tlsOpts},
		"unix socket only":        {&Config{ConfigDBPathz: true, Port: -1, UnixSocket: "/tmp/gnmi-pathz.sock"}, tlsOpts},
	} {
		cfg := tc.cfg
		t.Run(name, func(t *testing.T) {
			if s, err := NewServer(cfg, tc.opts, nil); err == nil || s != nil {
				t.Fatalf("NewServer accepted %+v: %v, %v", cfg, s, err)
			}
		})
	}
}

func TestGNSIPathzRotateRejectedWithConfigDBPathz(t *testing.T) {
	srv := &GNSIPathzServer{Server: &Server{config: &Config{ConfigDBPathz: true}}}
	if err := srv.Rotate(nil); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Rotate = %v, want FailedPrecondition", err)
	}
}

type recordingSubscribeServer struct {
	pb.GNMI_SubscribeServer
	sent int
}

func (r *recordingSubscribeServer) Send(*pb.SubscribeResponse) error {
	r.sent++
	return nil
}

func TestPathCheckedStreamSend(t *testing.T) {
	inner := &recordingSubscribeServer{}
	allowed := true
	stream := pathCheckedStream{inner, func() error {
		if allowed {
			return nil
		}
		return status.Error(codes.PermissionDenied, "revoked")
	}}
	if err := stream.Send(&pb.SubscribeResponse{}); err != nil || inner.sent != 1 {
		t.Fatalf("permitted Send: %v, sent=%d", err, inner.sent)
	}
	allowed = false
	err := stream.Send(&pb.SubscribeResponse{})
	var policyErr pathAccessError
	if !errors.As(err, &policyErr) || status.Code(policyErr.error) != codes.PermissionDenied || inner.sent != 1 {
		t.Fatalf("revoked Send: %v, sent=%d", err, inner.sent)
	}
}
