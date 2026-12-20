package gnmi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"net"
	"testing"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"github.com/redis/go-redis/v9"
	"github.com/sonic-net/sonic-gnmi/internal/configpathz"
	"github.com/sonic-net/sonic-gnmi/internal/configpathz/openconfig"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type configPathzTestStream struct {
	grpc.BidiStreamingServer[pb.SubscribeRequest, pb.SubscribeResponse]
	ctx   context.Context
	query *pb.SubscribeRequest
}

func (s configPathzTestStream) Context() context.Context { return s.ctx }
func (s configPathzTestStream) Recv() (*pb.SubscribeRequest, error) {
	return s.query, nil
}

func TestConfigPathzReload(t *testing.T) {
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatal(err)
	}
	db := getConfigDbClient(t, ns)
	defer db.Close()
	srv := newGNMIHandler(&Config{EnableTranslibWrite: true})
	srv.configPathz = configpathz.NewAuthorizer(configpathz.NewRedisSource(db, "|"), openconfig.Normalize)
	ctx := context.Background()
	const rule = "GNMI_PATHZ_RULE|test-config-pathz"
	const principal = "GRPC_AUTHZ_PRINCIPAL|test-config-pathz"
	defer func() {
		if err := db.Del(ctx, rule, principal).Err(); err != nil {
			t.Error(err)
		}
	}()
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: "test-config-pathz"}}
	rpcCtx := peer.NewContext(ctx, &peer.Peer{
		Addr:     &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)},
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}},
	})
	paths := []*pb.Path{{Elem: []*pb.PathElem{
		{Name: "interfaces"}, {Name: "openconfig-interfaces:interface", Key: map[string]string{"name": "Ethernet0"}},
	}}}
	check := func(want codes.Code) {
		t.Helper()
		if err := srv.checkPathAccess(rpcCtx, nil, paths, pathz.Mode_MODE_READ); status.Code(err) != want {
			t.Fatalf("checkPathAccess: %v, want %s", err, want)
		}
	}
	check(codes.OK)
	_, err = db.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.HSet(ctx, principal, "roles@", "pathz-test-role")
		tx.HSet(ctx, rule, "principal", "test-config-pathz", "path", "/openconfig-interfaces:interfaces/interface[name=Ethernet0]", "mode", "READ", "action", "DENY")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	check(codes.PermissionDenied)
	if _, err := srv.Get(rpcCtx, &pb.GetRequest{Path: paths}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("Get with denied READ: %v", err)
	}
	if _, err := srv.Set(rpcCtx, &pb.SetRequest{Delete: paths}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("Set without WRITE permit: %v", err)
	}
	stream := configPathzTestStream{ctx: rpcCtx, query: &pb.SubscribeRequest{
		Request: &pb.SubscribeRequest_Subscribe{Subscribe: &pb.SubscriptionList{
			Subscription: []*pb.Subscription{{Path: paths[0]}},
		}},
	}}
	if err := srv.Subscribe(stream); status.Code(err) != codes.PermissionDenied {
		t.Errorf("Subscribe with denied READ: %v", err)
	}
	if err := db.HSet(ctx, rule, "action", "PERMIT").Err(); err != nil {
		t.Fatal(err)
	}
	check(codes.OK)
	if err := db.HSet(ctx, rule, "action", "invalid").Err(); err != nil {
		t.Fatal(err)
	}
	check(codes.Unavailable)
	if err := db.Del(ctx, rule, principal).Err(); err != nil {
		t.Fatal(err)
	}
	check(codes.OK)
}
