package gnmi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/sonic-net/sonic-gnmi/common_utils"
	"github.com/sonic-net/sonic-gnmi/pkg/gnoi/system"
	"github.com/sonic-net/sonic-gnmi/pkg/hostsvc"

	syspb "github.com/openconfig/gnoi/system"
	typespb "github.com/openconfig/gnoi/types"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// testErr is used to test the gNOI API return Code and error string match.
func testErr(err error, code codes.Code, pattern string, t *testing.T) {
	t.Helper()
	if err == nil {
		t.Fatal("Expected error condition.")
	}
	e, _ := status.FromError(err)
	if e.Code() != code {
		t.Error("Error code: expected ", code, ", received ", e.Code())
	}
	res, _ := regexp.MatchString(pattern, e.Message())
	if !res {
		t.Error("Error message: expected ", pattern, ", received ", e.Message())
	}
}

func startRebootBackendResponse(t *testing.T, sc *redis.Client, expectedResponse codes.Code, fvs map[string]string, key string) {
	t.Helper()
	ctx := t.Context()
	sub := sc.Subscribe(ctx, "Reboot_Request_Channel")
	t.Cleanup(func() { sub.Close() })
	// Redis drops requests published before it acknowledges this subscription.
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatalf("Failed to subscribe to reboot requests: %v", err)
	}
	np, err := common_utils.NewNotificationProducer("Reboot_Response_Channel")
	if err != nil {
		t.Fatalf("Failed to create the reboot response producer: %v", err)
	}
	t.Cleanup(np.Close)

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case msg := <-sub.Channel():
			t.Logf("Reboot backend received request: %v", msg)
			if err := np.Send(key, ErrorCodeToSwss(expectedResponse), fvs); err != nil {
				t.Errorf("Failed to send reboot response: %v", err)
			}
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Error("Timed out waiting for reboot request")
		}
	}()
	t.Cleanup(func() { <-finished })
}

func TestSystem(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %s failed: %v", targetAddr, err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sc := syspb.NewSystemClient(conn)
	rclient, err := common_utils.GetRedisDBClient()
	if err != nil {
		t.Fatalf("Cannot connect to the redis server: %v.", err.Error())
	}
	defer rclient.Close()

	t.Run("RebootFailsIfRebootMethodIsNotSupported", func(t *testing.T) {
		req := &syspb.RebootRequest{
			Delay:   0,
			Message: "Cold reboot due to ...",
		}

		for _, method := range []syspb.RebootMethod{syspb.RebootMethod_UNKNOWN, syspb.RebootMethod_POWERUP} {
			req.Method = method
			_, err := sc.Reboot(ctx, req)
			testErr(err, codes.InvalidArgument, "reboot method is not supported.", t)
		}
	})
	t.Run("RebootFailsIfItIsDelayed", func(t *testing.T) {
		req := &syspb.RebootRequest{
			Method:  syspb.RebootMethod_COLD,
			Delay:   1,
			Message: "Cold reboot due to ...",
		}

		_, err := sc.Reboot(ctx, req)
		testErr(err, codes.InvalidArgument, "reboot is not immediate.", t)
	})
	t.Run("RebootWithSubcomponents", func(t *testing.T) {
		req := &syspb.RebootRequest{
			Method:  syspb.RebootMethod_COLD,
			Delay:   0,
			Message: "Cold reboot starting ...",
			Subcomponents: []*typespb.Path{
				&typespb.Path{
					Origin: "openconfig",
					Elem: []*typespb.PathElem{
						{
							Name: "components",
						},
						{
							Name: "component",
							Key: map[string]string{
								"name": "Ethernet1234",
							},
						},
					},
				},
			},
		}
		_, err := sc.Reboot(ctx, req)
		if err != nil {
			t.Fatal("Expected success, got error: ", err.Error())
		}
	})
	t.Run("RebootFailsWithTimeout", func(t *testing.T) {
		req := &syspb.RebootRequest{
			Delay:   0,
			Message: "Reboot due to ...",
		}

		for _, method := range []syspb.RebootMethod{syspb.RebootMethod_COLD, syspb.RebootMethod_POWERDOWN, syspb.RebootMethod_WARM, syspb.RebootMethod_NSF} {
			req.Method = method
			_, err := sc.Reboot(ctx, req)
			testErr(err, codes.Internal, "Response Notification timeout from Reboot Backend!", t)
		}
	})
	t.Run("RebootFailsWithWrongKey", func(t *testing.T) {
		fvs := make(map[string]string)
		fvs["MESSAGE"] = "{}"
		req := &syspb.RebootRequest{
			Method:  syspb.RebootMethod_COLD,
			Delay:   0,
			Message: "Cold reboot starting ...",
		}
		startRebootBackendResponse(t, rclient, codes.OK, fvs, "testKey")
		_, err := sc.Reboot(ctx, req)
		testErr(err, codes.Internal, "Op: testKey doesn't match for Reboot!", t)
	})
	t.Run("RebootFailsWithExpectedBackendErrorCodes", func(t *testing.T) {
		for _, code := range []codes.Code{codes.Unavailable, codes.InvalidArgument, codes.DeadlineExceeded, codes.NotFound, codes.AlreadyExists, codes.PermissionDenied, codes.ResourceExhausted, codes.Unimplemented, codes.Internal, codes.FailedPrecondition, codes.Unavailable} {
			fvs := make(map[string]string)
			fvs["MESSAGE"] = "{}"
			startRebootBackendResponse(t, rclient, code, fvs, rebootKey)
			req := &syspb.RebootRequest{
				Method:  syspb.RebootMethod_COLD,
				Delay:   0,
				Message: "Cold reboot starting ...",
			}
			_, err := sc.Reboot(ctx, req)
			testErr(err, code, "Response Notification returned SWSS Error code", t)
		}
	})
	t.Run("RebootFailsWithUnexpectedBackendErrorCode", func(t *testing.T) {
		fvs := make(map[string]string)
		fvs["MESSAGE"] = "{}"
		startRebootBackendResponse(t, rclient, codes.Unauthenticated, fvs, rebootKey)
		req := &syspb.RebootRequest{
			Method:  syspb.RebootMethod_COLD,
			Delay:   0,
			Message: "Cold reboot starting ...",
		}
		_, err := sc.Reboot(ctx, req)
		testErr(err, codes.Internal, "Response Notification returned SWSS Error code: Internal", t)
	})
	t.Run("RebootSucceeds", func(t *testing.T) {
		fvs := make(map[string]string)
		fvs["MESSAGE"] = "{}"
		startRebootBackendResponse(t, rclient, codes.OK, fvs, rebootKey)

		req := &syspb.RebootRequest{
			Method:  syspb.RebootMethod_COLD,
			Delay:   0,
			Message: "Cold reboot starting ...",
		}
		_, err := sc.Reboot(ctx, req)
		if err != nil {
			t.Fatal("Expected success, got error: ", err.Error())
		}
	})
	t.Run("RebootStatusFailsWithTimeout", func(t *testing.T) {
		_, err := sc.RebootStatus(ctx, &syspb.RebootStatusRequest{})
		testErr(err, codes.Internal, "Response Notification timeout from Reboot Backend!", t)
	})
	t.Run("RebootStatusRequestSucceeds", func(t *testing.T) {
		fvs := make(map[string]string)
		fvs["MESSAGE"] = "{\"active\": true, \"method\":\"NSF\",\"status\":{\"status\":\"STATUS_SUCCESS\"}}"
		startRebootBackendResponse(t, rclient, codes.OK, fvs, rebootStatusKey)

		_, err := sc.RebootStatus(ctx, &syspb.RebootStatusRequest{})
		if err != nil {
			t.Fatal("Expected success, got error: ", err.Error())
		}
	})
	t.Run("CancelRebootFailsWithTimeout", func(t *testing.T) {
		req := &syspb.CancelRebootRequest{
			Message: "Cancelling Reboot due to hardware constraints",
		}
		_, err := sc.CancelReboot(ctx, req)
		testErr(err, codes.Internal, "Response Notification timeout from Reboot Backend!", t)
	})
	t.Run("CancelRebootRequestSucceeds", func(t *testing.T) {
		fvs := make(map[string]string)
		fvs["MESSAGE"] = "{}"
		startRebootBackendResponse(t, rclient, codes.OK, fvs, rebootCancelKey)

		req := &syspb.CancelRebootRequest{
			Message: "Cancelling Warm Reboot due to hardware constraints",
		}
		_, err := sc.CancelReboot(ctx, req)
		if err != nil {
			t.Fatal("Expected success, got error: ", err.Error())
		}
	})
	t.Run("PingSucceeds", func(t *testing.T) {
		opt := grpc.EmptyCallOption{}
		_, err := sc.Ping(ctx, &syspb.PingRequest{}, opt)
		if err != nil {
			t.Fatal(err.Error())
		}
	})
	t.Run("TracerouteSucceeds", func(t *testing.T) {
		opt := grpc.EmptyCallOption{}
		_, err := sc.Traceroute(ctx, &syspb.TracerouteRequest{}, opt)
		if err != nil {
			t.Fatal(err.Error())
		}
	})
	t.Run("SetPackageSucceeds", func(t *testing.T) {
		opt := grpc.EmptyCallOption{}
		_, err := sc.SetPackage(ctx, opt)
		if err != nil {
			t.Fatal(err.Error())
		}
	})
	t.Run("SwitchControlProcessorSucceeds", func(t *testing.T) {
		_, err := sc.SwitchControlProcessor(ctx, &syspb.SwitchControlProcessorRequest{})
		if err != nil {
			t.Fatal(err.Error())
		}
	})
	t.Run("SystemTime", func(t *testing.T) {
		resp, err := sc.Time(ctx, &syspb.TimeRequest{})
		if err != nil {
			t.Fatal(err.Error())
		}
		ctime := uint64(time.Now().UnixNano())
		if ctime-resp.Time < 0 || ctime-resp.Time > 1e9 {
			t.Fatalf("Invalid System Time %d", resp.Time)
		}
	})
}

func TestReboot_GetRedisDBClientError(t *testing.T) {
	patches := gomonkey.ApplyFuncReturn(authenticate, nil, nil)
	defer patches.Reset()

	// HandleReboot returns Unimplemented for non-DPU, so Reboot falls through to Redis
	patches.ApplyFuncReturn(system.HandleReboot, nil, status.Error(codes.Unimplemented, "local"))

	// Patch GetRedisDBClient to fail
	patches.ApplyFunc(common_utils.GetRedisDBClient, func() (*redis.Client, error) {
		return nil, errors.New("redis unavailable")
	})

	srv := &Server{config: &Config{}}
	req := &syspb.RebootRequest{
		Method:  syspb.RebootMethod_COLD,
		Message: "test",
	}

	_, err := srv.Reboot(context.Background(), req)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}
	st, _ := status.FromError(err)
	if st.Code() != codes.Internal {
		t.Errorf("Expected Internal, got %v", st.Code())
	}
}

func TestRebootStatus_GetRedisDBClientError(t *testing.T) {
	patches := gomonkey.ApplyFuncReturn(authenticate, nil, nil)
	defer patches.Reset()

	patches.ApplyFunc(common_utils.GetRedisDBClient, func() (*redis.Client, error) {
		return nil, errors.New("redis unavailable")
	})

	srv := &Server{config: &Config{}}
	req := &syspb.RebootStatusRequest{}

	_, err := srv.RebootStatus(context.Background(), req)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}
	st, _ := status.FromError(err)
	if st.Code() != codes.Internal {
		t.Errorf("Expected Internal, got %v", st.Code())
	}
}

func TestRebootStatus_UnmarshalError(t *testing.T) {
	patches := gomonkey.ApplyFuncReturn(authenticate, nil, nil)
	defer patches.Reset()

	patches.ApplyFunc(common_utils.GetRedisDBClient, func() (*redis.Client, error) {
		return redis.NewClient(&redis.Options{}), nil
	})

	patches.ApplyFuncReturn(sendRebootReqOnNotifCh,
		&syspb.RebootStatusResponse{}, nil, "not valid json")

	srv := &Server{config: &Config{}}
	req := &syspb.RebootStatusRequest{}

	_, err := srv.RebootStatus(context.Background(), req)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}
	st, _ := status.FromError(err)
	if st.Code() != codes.Internal {
		t.Errorf("Expected Internal, got %v", st.Code())
	}
}

func TestCancelReboot_GetRedisDBClientError(t *testing.T) {
	patches := gomonkey.ApplyFuncReturn(authenticate, nil, nil)
	defer patches.Reset()

	patches.ApplyFunc(common_utils.GetRedisDBClient, func() (*redis.Client, error) {
		return nil, errors.New("redis unavailable")
	})

	srv := &Server{config: &Config{}}
	req := &syspb.CancelRebootRequest{}

	_, err := srv.CancelReboot(context.Background(), req)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}
	st, _ := status.FromError(err)
	if st.Code() != codes.Internal {
		t.Errorf("Expected Internal, got %v", st.Code())
	}
}

func TestKillProcessRejectsUnauthenticatedWrite(t *testing.T) {
	srv := &Server{config: &Config{}}
	req := &syspb.KillProcessRequest{
		Name:   "snmp",
		Signal: syspb.KillProcessRequest_SIGNAL_TERM,
	}

	_, err := srv.KillProcess(context.Background(), req)
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("KillProcess without authentication: got %v, want %v", status.Code(err), codes.Unauthenticated)
	}
}

func TestKillProcessAllowsUnixSocketPeer(t *testing.T) {
	ctx, cancel := createUDSCtx()
	defer cancel()

	srv := &Server{config: &Config{}, host: hostsvc.Services{ServiceController: &fakeServiceController{}}}
	req := &syspb.KillProcessRequest{
		Name:   "snmp",
		Signal: syspb.KillProcessRequest_SIGNAL_TERM,
	}

	if _, err := srv.KillProcess(ctx, req); err != nil {
		t.Errorf("KillProcess over the protected Unix socket should succeed: %v", err)
	}
}

// fakeServiceController implements hostsvc.ServiceController for tests.
type fakeServiceController struct {
	err   error
	calls []string
}

func (f *fakeServiceController) StopService(service string) error {
	f.calls = append(f.calls, "stop:"+service)
	return f.err
}

func (f *fakeServiceController) RestartService(service string) error {
	f.calls = append(f.calls, "restart:"+service)
	return f.err
}

func TestKillOrRestartProcess(t *testing.T) {
	failErr := errors.New("Fail Send")
	tests := []struct {
		name    string
		restart bool
		err     error
		want    string
	}{
		{"stop", false, nil, "stop:snmp"},
		{"restart", true, nil, "restart:snmp"},
		{"stop error", false, failErr, "stop:snmp"},
		{"restart error", true, failErr, "restart:snmp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeServiceController{err: tt.err}
			if err := killOrRestartProcess(fake, tt.restart, "snmp"); err != tt.err {
				t.Errorf("error = %v, want %v", err, tt.err)
			}
			if len(fake.calls) != 1 || fake.calls[0] != tt.want {
				t.Errorf("calls = %v, want [%s]", fake.calls, tt.want)
			}
		})
	}
}
