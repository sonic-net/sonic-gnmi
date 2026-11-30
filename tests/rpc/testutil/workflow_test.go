//go:build e2e

package testutil_test

import (
	"context"
	"testing"
	"time"

	"github.com/sonic-net/sonic-gnmi/tests/rpc/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// TestRPCWorkflow is a consumer example: the group owns the environment, while
// each case owns its data, RPC assertions and cleanup of non-Redis service state.
func TestRPCWorkflow(t *testing.T) {
	// 1. Create the group's empty Redis, certificates and business service.
	fixture := testutil.NewFixture(t)
	ca := testutil.NewCertificateAuthority(t)
	service := health.NewServer()

	// 2. Register the service and start a shared mTLS server.
	server := testutil.StartServer(t, ca.ServerTLS(t), func(s *grpc.Server) {
		healthpb.RegisterHealthServer(s, service)
	})

	fixture.Run(t, "temporary maintenance", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// 3. Seed case-owned data and change service state explicitly.
		if err := fixture.DB.Set(ctx, "maintenance", "true", 0).Err(); err != nil {
			t.Fatal(err)
		}
		service.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
		t.Cleanup(func() {
			// Redis rollback cannot restore in-memory service state.
			service.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
		})

		// 4. Create a case-owned client and exercise the real TLS/RPC path.
		conn := testutil.NewClientConn(t, server.Address, ca.ClientTLS(t, "operator"))
		response, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if response.GetStatus() != healthpb.HealthCheckResponse_NOT_SERVING {
			t.Fatalf("health = %v, want NOT_SERVING", response.GetStatus())
		}
		// Case cleanup: connection -> service state -> Redis rollback.
	})

	fixture.Run(t, "next case starts clean", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// 5. Verify isolation while reusing the same Redis and server.
		count, err := fixture.DB.DBSize(ctx).Result()
		if err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("Redis contains %d keys after rollback, want 0", count)
		}
		conn := testutil.NewClientConn(t, server.Address, ca.ClientTLS(t, "reader"))
		response, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if response.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			t.Fatalf("health = %v, want SERVING after cleanup", response.GetStatus())
		}
	})
	// 6. Parent cleanup stops the shared gRPC server, then Redis and temp files.
}
