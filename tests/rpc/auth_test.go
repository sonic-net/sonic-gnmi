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

// TestCertificateGetWorkflow exercises production certificate authentication,
// Redis role lookup and Get on one shared server, with fresh data in each case.
func TestCertificateGetWorkflow(t *testing.T) {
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
			// The previous case's role and query data must have been rolled back.
			count, err := fixture.DB.DBSize(ctx).Result()
			check(t, err)
			if count != 0 {
				t.Fatalf("case starts with %d Redis keys, want 0", count)
			}
			check(t, fixture.DB.HSet(ctx, "DEVICE_METADATA|localhost", "cloudtype", "Private").Err())
			if tc.role != "" {
				check(t, fixture.DB.HSet(ctx, "GNMI_CLIENT_CERT|reader", "role@", tc.role).Err())
			}
			client := pb.NewGNMIClient(testutil.NewClientConn(t, server.Address, ca.ClientTLS(t, "reader")))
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
