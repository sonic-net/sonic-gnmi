package gnmi

import (
	"context"
	"crypto/tls"
	"fmt"
	"testing"
	"time"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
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
					Mode:         mode,
					Prefix:       &gnmipb.Path{}, // no origin, no target
					Subscription: []*gnmipb.Subscription{{Path: strToPath("/openconfig-acl:acl/acl-sets")}},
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

func TestSubscribeModuleOrigins(t *testing.T) {
	const module = "openconfig-interfaces"
	const ethernet0MTU = "/openconfig-interfaces:interfaces/interface[name=Ethernet0]/config/mtu"
	const ethernet4MTU = "/openconfig-interfaces:interfaces/interface[name=Ethernet4]/config/mtu"

	s := createServer(t, 0)
	go runServer(t, s)
	t.Cleanup(s.Stop)
	prepareDbTranslib(t)

	tests := []struct {
		name         string
		mode         gnmipb.SubscriptionList_Mode
		prefixOrigin string
		paths        []string
		wantCode     codes.Code
		wantError    string
	}{
		{
			name:         "module origin in prefix",
			mode:         gnmipb.SubscriptionList_ONCE,
			prefixOrigin: module,
			paths:        []string{ethernet0MTU},
		},
		{
			name:  "module origin in path",
			mode:  gnmipb.SubscriptionList_ONCE,
			paths: []string{module + ":" + ethernet0MTU},
		},
		{
			name:         "matching prefix and path origins",
			mode:         gnmipb.SubscriptionList_ONCE,
			prefixOrigin: module,
			paths:        []string{module + ":" + ethernet0MTU},
		},
		{
			name:  "canonical and module origins among paths",
			mode:  gnmipb.SubscriptionList_ONCE,
			paths: []string{"openconfig:" + ethernet0MTU, module + ":" + ethernet4MTU},
		},
		{
			name:         "conflicting prefix and path origins",
			mode:         gnmipb.SubscriptionList_ONCE,
			prefixOrigin: module,
			paths:        []string{"sonic-db:" + ethernet0MTU},
			wantCode:     codes.InvalidArgument,
			wantError:    "Origin conflict between prefix and paths",
		},
		{
			name:      "conflicting path origins",
			mode:      gnmipb.SubscriptionList_ONCE,
			paths:     []string{module + ":" + ethernet0MTU, "sonic-db:" + ethernet4MTU},
			wantCode:  codes.Unimplemented,
			wantError: "Origin conflict in path",
		},
		{
			name:  "POLL with module origin in path",
			mode:  gnmipb.SubscriptionList_POLL,
			paths: []string{module + ":" + ethernet0MTU},
		},
		{
			name:  "STREAM SAMPLE with module origin in path",
			mode:  gnmipb.SubscriptionList_STREAM,
			paths: []string{module + ":" + ethernet0MTU},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			timeout := 10 * time.Second
			if tc.mode == gnmipb.SubscriptionList_STREAM {
				// The server selects the sample interval, which defaults to 20 seconds.
				timeout = 45 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			client := gnmipb.NewGNMIClient(createClient(t, int(s.config.Port)))
			stream, err := client.Subscribe(ctx)
			if err != nil {
				t.Fatalf("Subscribe failed: %v", err)
			}
			subscribe := &gnmipb.SubscriptionList{
				Mode:     tc.mode,
				Encoding: gnmipb.Encoding_PROTO,
			}
			if tc.prefixOrigin != "" {
				subscribe.Prefix = &gnmipb.Path{Origin: tc.prefixOrigin}
			}
			for _, path := range tc.paths {
				sub := &gnmipb.Subscription{Path: strToPath(path)}
				if tc.mode == gnmipb.SubscriptionList_STREAM {
					sub.Mode = gnmipb.SubscriptionMode_SAMPLE
				}
				subscribe.Subscription = append(subscribe.Subscription, sub)
			}
			req := &gnmipb.SubscribeRequest{Request: &gnmipb.SubscribeRequest_Subscribe{Subscribe: subscribe}}
			if err := stream.Send(req); err != nil {
				t.Fatalf("Send failed: %v", err)
			}
			if tc.wantCode != codes.OK {
				_, err := stream.Recv()
				if got := status.Convert(err); got.Code() != tc.wantCode || got.Message() != tc.wantError {
					t.Fatalf("Recv returned %v, want %v: %s", err, tc.wantCode, tc.wantError)
				}
				return
			}

			verifyMTUSnapshot(t, stream, len(tc.paths))

			switch tc.mode {
			case gnmipb.SubscriptionList_POLL:
				poll := &gnmipb.SubscribeRequest{Request: &gnmipb.SubscribeRequest_Poll{Poll: &gnmipb.Poll{}}}
				if err := stream.Send(poll); err != nil {
					t.Fatalf("sending Poll request: %v", err)
				}
				verifyMTUSnapshot(t, stream, len(tc.paths))
			case gnmipb.SubscriptionList_STREAM:
				if updates, sync := receiveMTUUpdates(t, stream); updates != 1 || sync {
					t.Fatalf("expected one MTU sample after initial sync, got %d updates and sync_response=%t", updates, sync)
				}
			}
		})
	}
}

func verifyMTUSnapshot(t *testing.T, stream gnmipb.GNMI_SubscribeClient, wantUpdates int) {
	t.Helper()
	updates := 0
	for {
		n, sync := receiveMTUUpdates(t, stream)
		updates += n
		if sync {
			break
		}
	}
	if updates != wantUpdates {
		t.Fatalf("received %d MTU updates before sync_response, want %d", updates, wantUpdates)
	}
}

func receiveMTUUpdates(t *testing.T, stream gnmipb.GNMI_SubscribeClient) (int, bool) {
	t.Helper()
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("receiving Subscribe response: %v", err)
	}
	updates := resp.GetUpdate().GetUpdate()
	for _, update := range updates {
		if update.GetVal().GetUintVal() != 9100 {
			t.Fatalf("expected MTU 9100, got %v", update.GetVal())
		}
	}
	return len(updates), resp.GetSyncResponse()
}
