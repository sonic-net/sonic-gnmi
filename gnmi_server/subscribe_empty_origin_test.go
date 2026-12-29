package gnmi

import (
	"context"
	"crypto/tls"
	"fmt"
	"testing"
	"time"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// TestSubscribeEmptyOriginEmptyTarget checks that a Subscribe with neither an
// origin nor a target is served from the OpenConfig (translib) tree, as the
// gNMI specification (section 2.7.1) says and as Get already does.
func TestSubscribeEmptyOriginEmptyTarget(t *testing.T) {
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	conn, err := grpc.Dial(targetAddr, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	for _, mode := range []gnmipb.SubscriptionList_Mode{gnmipb.SubscriptionList_ONCE, gnmipb.SubscriptionList_POLL} {
		t.Run(mode.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			stream, err := gnmipb.NewGNMIClient(conn).Subscribe(ctx)
			if err != nil {
				t.Fatalf("Subscribe failed: %v", err)
			}
			req := &gnmipb.SubscribeRequest{Request: &gnmipb.SubscribeRequest_Subscribe{
				Subscribe: &gnmipb.SubscriptionList{
					Mode:   mode,
					Prefix: &gnmipb.Path{}, // no origin, no target
					Subscription: []*gnmipb.Subscription{{
						Path: &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "openconfig-acl:acl"}, {Name: "acl-sets"}}},
					}},
				}}}
			if err := stream.Send(req); err != nil {
				t.Fatalf("Send failed: %v", err)
			}

			for {
				resp, err := stream.Recv()
				if err != nil {
					t.Fatalf("expected a sync_response, got error %v (code %v)", err, status.Code(err))
				}
				if resp.GetSyncResponse() {
					break
				}
			}
		})
	}
}
