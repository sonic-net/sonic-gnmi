//go:build e2e

package rpc_test

import (
	"context"
	"testing"
	"time"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	gnmi "github.com/sonic-net/sonic-gnmi/gnmi_server"
	"github.com/sonic-net/sonic-gnmi/tests/rpc/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type certificateFixture struct {
	*testutil.Fixture
	ca      *testutil.CertificateAuthority
	address string
}

func newCertificateFixture(t *testing.T) *certificateFixture {
	t.Helper()
	fixture := testutil.NewFixture(t)
	connectNativeRedis(t, fixture)
	ca := testutil.NewCertificateAuthority(t)
	handler, err := gnmi.NewGNMIHandler(&gnmi.Config{
		UserAuth: gnmi.AuthTypes{"cert": true}, ConfigTableName: "GNMI_CLIENT_CERT",
	})
	check(t, err)
	server := testutil.StartServer(t, ca.ServerTLS(t), func(s *grpc.Server) {
		pb.RegisterGNMIServer(s, handler)
	})
	return &certificateFixture{Fixture: fixture, ca: ca, address: server.Address}
}

func (f *certificateFixture) clientForRole(t *testing.T, ctx context.Context, role string) pb.GNMIClient {
	t.Helper()
	// The previous case's role and query data must have been rolled back.
	count, err := f.DB.DBSize(ctx).Result()
	check(t, err)
	if count != 0 {
		t.Fatalf("case starts with %d Redis keys, want 0", count)
	}
	if role != "" {
		check(t, f.DB.HSet(ctx, "GNMI_CLIENT_CERT|reader", "role@", role).Err())
	}
	return pb.NewGNMIClient(testutil.NewClientConn(t, f.address, f.ca.ClientTLS(t, "reader")))
}

func TestCertificateCapabilitiesWorkflow(t *testing.T) {
	fixture := newCertificateFixture(t)
	for _, tc := range []struct {
		name string
		role string
		code codes.Code
	}{
		{"readonly", "gnmi_readonly", codes.OK},
		{"readwrite", "gnmi_readwrite", codes.OK},
		{"noaccess", "gnmi_noaccess", codes.PermissionDenied},
		{"unmapped", "", codes.Unauthenticated},
	} {
		fixture.Run(t, tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := fixture.clientForRole(t, ctx, tc.role)
			response, err := client.Capabilities(ctx, &pb.CapabilityRequest{})
			if status.Code(err) != tc.code {
				t.Fatalf("Capabilities error = %v, want %v", err, tc.code)
			}
			if tc.code != codes.OK {
				if response != nil {
					t.Fatalf("denied Capabilities returned data: %v", response)
				}
				return
			}
			if len(response.GetSupportedModels()) == 0 {
				t.Fatal("Capabilities returned no supported models")
			}
		})
	}
}

func TestCertificateGetWorkflow(t *testing.T) {
	fixture := newCertificateFixture(t)
	request := &pb.GetRequest{
		Prefix: &pb.Path{Target: "CONFIG_DB"}, Encoding: pb.Encoding_JSON_IETF,
		Path: []*pb.Path{{Elem: []*pb.PathElem{
			{Name: "DEVICE_METADATA"}, {Name: "localhost"}, {Name: "cloudtype"},
		}}},
	}
	for _, tc := range []struct {
		name string
		role string
		code codes.Code
	}{
		{"readonly", "gnmi_config_db_readonly", codes.OK},
		{"noaccess", "gnmi_config_db_noaccess", codes.PermissionDenied},
		{"unmapped", "", codes.Unauthenticated},
	} {
		fixture.Run(t, tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := fixture.clientForRole(t, ctx, tc.role)
			check(t, fixture.DB.HSet(ctx, "DEVICE_METADATA|localhost", "cloudtype", "Private").Err())
			response, err := client.Get(ctx, request)
			if status.Code(err) != tc.code {
				t.Fatalf("Get error = %v, want %v", err, tc.code)
			}
			if tc.code != codes.OK {
				if response != nil {
					t.Fatalf("denied Get returned data: %v", response)
				}
				return
			}
			var values []string
			for _, notification := range response.GetNotification() {
				for _, update := range notification.GetUpdate() {
					value, ok := update.GetVal().GetValue().(*pb.TypedValue_StringVal)
					if !ok {
						t.Fatalf("Get returned %T, want StringVal", update.GetVal().GetValue())
					}
					values = append(values, value.StringVal)
				}
			}
			if len(values) != 1 || values[0] != "Private" {
				t.Fatalf("Get returned %q, want [Private]", values)
			}
		})
	}
}
