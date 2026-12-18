package interceptors

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	gnoifile "github.com/openconfig/gnoi/file"
	system "github.com/openconfig/gnoi/system"
	"google.golang.org/grpc"
	"google.golang.org/grpc/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type accessLogServerStream struct {
	ctx context.Context
}

type completionTestAddr struct {
	network string
	address string
}

func (a completionTestAddr) Network() string { return a.network }
func (a completionTestAddr) String() string  { return a.address }

type completionCapture struct {
	mu        sync.Mutex
	lines     []string
	delays    []time.Duration
	callbacks []func()
}

func (c *completionCapture) sink(line string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
	return nil
}

func (c *completionCapture) schedule(delay time.Duration, callback func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.delays = append(c.delays, delay)
	c.callbacks = append(c.callbacks, callback)
}

func (c *completionCapture) snapshot() ([]string, []time.Duration, []func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...),
		append([]time.Duration(nil), c.delays...),
		append([]func(){}, c.callbacks...)
}

func (s *accessLogServerStream) SetHeader(metadata.MD) error  { return nil }
func (s *accessLogServerStream) SendHeader(metadata.MD) error { return nil }
func (s *accessLogServerStream) SetTrailer(metadata.MD)       {}
func (s *accessLogServerStream) Context() context.Context     { return s.ctx }
func (s *accessLogServerStream) SendMsg(interface{}) error    { return nil }
func (s *accessLogServerStream) RecvMsg(interface{}) error    { return nil }

func captureAccessLog(t *testing.T) (lineSink, func() rpcCompletionRecord) {
	t.Helper()

	var lines []string
	sink := func(line string) error {
		lines = append(lines, line)
		return nil
	}
	record := func() rpcCompletionRecord {
		t.Helper()
		if len(lines) != 1 {
			t.Fatalf("got %d log lines, want 1: %v", len(lines), lines)
		}
		return parseAccessLog(t, lines[0])
	}
	return sink, record
}

func parseAccessLog(t *testing.T, line string) rpcCompletionRecord {
	t.Helper()

	const prefix = "RPC_COMPLETION "
	if !strings.HasPrefix(line, prefix) {
		t.Fatalf("log line %q does not start with %q", line, prefix)
	}

	payload := []byte(strings.TrimPrefix(line, prefix))
	var fields map[string]interface{}
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatalf("log line is not valid JSON: %v", err)
	}
	gotFields := make([]string, 0, len(fields))
	for field := range fields {
		gotFields = append(gotFields, field)
	}
	slices.Sort(gotFields)
	wantFields := []string{"auth_type", "code", "duration_ms", "method", "path", "peer", "peer_type", "principal", "suppressed", "type", "v"}
	if !reflect.DeepEqual(gotFields, wantFields) {
		t.Fatalf("log record fields = %v, want %v", gotFields, wantFields)
	}

	var got rpcCompletionRecord
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatalf("cannot decode access log: %v", err)
	}
	if got.Version != 2 {
		t.Fatalf("access log version = %d, want 2", got.Version)
	}
	if got.Principal != "" || got.AuthType != "" || len(got.Path) != 0 {
		t.Fatalf("access defaults = principal %q, auth_type %q, path %v; want empty",
			got.Principal, got.AuthType, got.Path)
	}
	return got
}

func parseAccessLogSummary(t *testing.T, line string) rpcCompletionSummary {
	t.Helper()

	const prefix = "RPC_COMPLETION_SUMMARY "
	if !strings.HasPrefix(line, prefix) {
		t.Fatalf("log line %q does not start with %q", line, prefix)
	}
	payload := []byte(strings.TrimPrefix(line, prefix))
	var fields map[string]interface{}
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatalf("log summary is not valid JSON: %v", err)
	}
	gotFields := make([]string, 0, len(fields))
	for field := range fields {
		gotFields = append(gotFields, field)
	}
	slices.Sort(gotFields)
	wantFields := []string{"code", "method", "suppressed", "v"}
	if !reflect.DeepEqual(gotFields, wantFields) {
		t.Fatalf("log summary fields = %v, want %v", gotFields, wantFields)
	}

	var got rpcCompletionSummary
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatalf("cannot decode access log summary: %v", err)
	}
	return got
}

func TestRPCLoggerEndToEnd(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() failed: %v", err)
	}
	defer listener.Close()

	logs := make(chan string, 1)
	logger := newRPCCompletionLogger(func(line string) error {
		logs <- line
		return nil
	})
	server := grpc.NewServer(
		grpc.UnaryInterceptor(logger.UnaryInterceptor()),
		grpc.StreamInterceptor(logger.StreamInterceptor()),
	)
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(server, healthServer)
	go func() {
		if serveErr := server.Serve(listener); serveErr != nil {
			select {
			case logs <- fmt.Sprintf("serve error: %v", serveErr):
			default:
			}
		}
	}()
	t.Cleanup(server.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(),
	)
	if err != nil {
		t.Fatalf("grpc.DialContext() failed: %v", err)
	}
	defer conn.Close()

	response, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("Health.Check() failed: %v", err)
	}
	if response.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("Health.Check() status = %v, want SERVING", response.Status)
	}

	select {
	case line := <-logs:
		got := parseAccessLog(t, line)
		if got.RPCType != "unary" || got.Method != "/grpc.health.v1.Health/Check" ||
			got.PeerType != "tcp" || got.Code != codes.OK.String() {
			t.Fatalf("access log = %+v, want successful TCP Health.Check", got)
		}
		if got.DurationMS < 0 {
			t.Fatalf("duration_ms = %d, want non-negative", got.DurationMS)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for RPC access log")
	}
}

type completionPolicyServer struct {
	gnmipb.UnimplementedGNMIServer
	system.UnimplementedSystemServer
	calls atomic.Int32
}

func (s *completionPolicyServer) Get(context.Context, *gnmipb.GetRequest) (*gnmipb.GetResponse, error) {
	s.calls.Add(1)
	return &gnmipb.GetResponse{}, nil
}

func (s *completionPolicyServer) Set(context.Context, *gnmipb.SetRequest) (*gnmipb.SetResponse, error) {
	s.calls.Add(1)
	return &gnmipb.SetResponse{}, nil
}

func (s *completionPolicyServer) Time(context.Context, *system.TimeRequest) (*system.TimeResponse, error) {
	s.calls.Add(1)
	return &system.TimeResponse{}, nil
}

type completionPolicyFileServer struct {
	gnoifile.UnimplementedFileServer
	calls *atomic.Int32
}

func (s *completionPolicyFileServer) Put(stream gnoifile.File_PutServer) error {
	s.calls.Add(1)
	return stream.SendAndClose(&gnoifile.PutResponse{})
}

func TestServerChainLogsGlobalPolicyResults(t *testing.T) {
	for _, policyMode := range []string{"deny", "allow", "disabled"} {
		for _, rpc := range []struct {
			method    string
			stream    bool
			forwarded bool
			invoke    func(context.Context, *grpc.ClientConn) error
		}{
			{method: "/gnmi.gNMI/Get", invoke: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := gnmipb.NewGNMIClient(conn).Get(ctx, &gnmipb.GetRequest{})
				return err
			}},
			{method: "/gnmi.gNMI/Set", invoke: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := gnmipb.NewGNMIClient(conn).Set(ctx, &gnmipb.SetRequest{})
				return err
			}},
			{method: "/gnoi.system.System/Time", invoke: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := system.NewSystemClient(conn).Time(ctx, &system.TimeRequest{})
				return err
			}},
			{method: "/gnoi.file.File/Put", stream: true, invoke: func(ctx context.Context, conn *grpc.ClientConn) error {
				stream, err := gnoifile.NewFileClient(conn).Put(ctx)
				if err != nil {
					return err
				}
				_, err = stream.CloseAndRecv()
				return err
			}},
			{method: "/gnoi.system.System/Time", forwarded: true, invoke: func(ctx context.Context, conn *grpc.ClientConn) error {
				_, err := system.NewSystemClient(conn).Time(ctx, &system.TimeRequest{})
				return err
			}},
			{method: "/gnoi.file.File/Put", stream: true, forwarded: true, invoke: func(ctx context.Context, conn *grpc.ClientConn) error {
				stream, err := gnoifile.NewFileClient(conn).Put(ctx)
				if err != nil {
					return err
				}
				_, err = stream.CloseAndRecv()
				return err
			}},
		} {
			name := policyMode + rpc.method
			if rpc.forwarded {
				name += "/forwarded"
			}
			t.Run(name, func(t *testing.T) {
				var authCalls atomic.Int32
				serverChain, err := NewServerChain(func(ctx context.Context, _ bool) (context.Context, error) {
					authCalls.Add(1)
					// Never resolve a DPU or contact a backend in this audit test.
					return ctx, status.Error(codes.PermissionDenied, "forward authorization denied")
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { serverChain.Close() })
				// Each case gets fresh method/code buckets, including Time and Put.
				capture := &completionCapture{}
				serverChain.logger.sink = capture.sink
				var proxyCalls []string
				serverChain.chain.interceptors = append([]Interceptor{
					&mockInterceptor{name: "proxy", calls: &proxyCalls},
				}, serverChain.chain.interceptors...)
				var opts []grpc.ServerOption
				if policyMode != "disabled" {
					path := "*"
					if policyMode == "deny" {
						path = "/unrelated.Service/*"
					}
					policy, err := authz.NewStatic(fmt.Sprintf(
						`{"name":"audit","allow_rules":[{"name":"allowed","request":{"paths":[%q]}}]}`, path))
					if err != nil {
						t.Fatal(err)
					}
					// Match NewServer: global policy options precede ServerChain options.
					opts = append(opts, grpc.ChainUnaryInterceptor(policy.UnaryInterceptor),
						grpc.ChainStreamInterceptor(policy.StreamInterceptor))
				}
				opts = append(opts, serverChain.GetServerOptions()...)
				server := grpc.NewServer(opts...)
				backend := &completionPolicyServer{}
				gnmipb.RegisterGNMIServer(server, backend)
				system.RegisterSystemServer(server, backend)
				gnoifile.RegisterFileServer(server, &completionPolicyFileServer{calls: &backend.calls})
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				go server.Serve(listener)
				t.Cleanup(server.Stop)
				conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if rpc.forwarded {
					ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(
						"x-sonic-ss-target-type", "dpu", "x-sonic-ss-target-index", "0"))
				}
				wantCode := codes.OK
				var wantProxy, wantAuth, wantBackend int32
				if policyMode == "deny" {
					wantCode = codes.PermissionDenied
				} else {
					wantProxy = 1
					if rpc.forwarded {
						wantCode = codes.PermissionDenied
						wantAuth = 1
					} else {
						wantBackend = 1
					}
				}
				if err := rpc.invoke(ctx, conn); status.Code(err) != wantCode {
					t.Fatalf("RPC error = %v, want %v", err, wantCode)
				}
				lines, _, _ := capture.snapshot()
				if len(proxyCalls) != int(wantProxy) || authCalls.Load() != wantAuth || backend.calls.Load() != wantBackend {
					t.Errorf("proxy/auth/backend calls = %d/%d/%d, want %d/%d/%d",
						len(proxyCalls), authCalls.Load(), backend.calls.Load(), wantProxy, wantAuth, wantBackend)
				}
				if len(lines) != 1 {
					t.Fatalf("got %d completion records, want exactly one: %v", len(lines), lines)
				}
				got := parseAccessLog(t, lines[0])
				wantType := "unary"
				if rpc.stream {
					wantType = "stream"
				}
				if got.Method != rpc.method || got.Code != wantCode.String() || got.RPCType != wantType {
					t.Errorf("completion = %+v, want %s %s %s", got, rpc.method, wantCode, wantType)
				}
			})
		}
	}
}

func TestRPCLoggerRateLimitsEachMethodAndCode(t *testing.T) {
	now := time.Date(2026, time.July, 27, 0, 0, 0, 0, time.UTC)
	var lines []string
	logger := newRPCCompletionLoggerWithClockAndScheduler(func(line string) error {
		lines = append(lines, line)
		return nil
	}, func() time.Time { return now }, func(time.Duration, func()) {})
	interceptor := logger.UnaryInterceptor()

	call := func(method string, wantErr error) {
		t.Helper()
		_, err := interceptor(context.Background(), nil,
			&grpc.UnaryServerInfo{FullMethod: method},
			func(context.Context, interface{}) (interface{}, error) { return nil, wantErr })
		if err != wantErr {
			t.Fatalf("UnaryInterceptor() error = %v, want %v", err, wantErr)
		}
	}

	call("/test.Service/Get", nil)
	call("/test.Service/Get", nil)
	call("/test.Service/Get", nil)
	if len(lines) != 1 {
		t.Fatalf("same-key calls produced %d log lines, want 1: %v", len(lines), lines)
	}

	permissionDenied := status.Error(codes.PermissionDenied, "not allowed")
	call("/test.Service/Get", permissionDenied)
	call("/test.Service/Set", nil)
	if len(lines) != 3 {
		t.Fatalf("distinct-key calls produced %d log lines, want 3: %v", len(lines), lines)
	}

	now = now.Add(10 * time.Second)
	call("/test.Service/Get", nil)
	if len(lines) != 4 {
		t.Fatalf("call after interval produced %d log lines, want 4: %v", len(lines), lines)
	}
	got := parseAccessLog(t, lines[3])
	if got.Method != "/test.Service/Get" || got.Code != codes.OK.String() ||
		got.Suppressed != 2 {
		t.Fatalf("access log = %+v, want Get/OK with 2 suppressed calls", got)
	}
}

func TestRPCLoggerReportsSuppressionAfterTrafficStops(t *testing.T) {
	now := time.Date(2026, time.July, 27, 0, 0, 0, 0, time.UTC)
	var lines []string
	var scheduled func()
	logger := newRPCCompletionLoggerWithClockAndScheduler(func(line string) error {
		lines = append(lines, line)
		return nil
	}, func() time.Time { return now }, func(delay time.Duration, f func()) {
		if delay != 10*time.Second {
			t.Fatalf("summary delay = %v, want 10s", delay)
		}
		scheduled = f
	})
	interceptor := logger.UnaryInterceptor()
	call := func() {
		_, _ = interceptor(context.Background(), nil,
			&grpc.UnaryServerInfo{FullMethod: "/test.Service/Get"},
			func(context.Context, interface{}) (interface{}, error) { return nil, nil })
	}

	call()
	call()
	call()
	if scheduled == nil {
		t.Fatal("suppression summary was not scheduled")
	}
	now = now.Add(10 * time.Second)
	scheduled()

	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want access and summary: %v", len(lines), lines)
	}
	got := parseAccessLogSummary(t, lines[1])
	if got.Version != 1 || got.Method != "/test.Service/Get" ||
		got.Code != codes.OK.String() || got.Suppressed != 2 {
		t.Fatalf("access log summary = %+v, want Get/OK with 2 suppressed calls", got)
	}
	call()
	if len(lines) != 2 {
		t.Fatalf("call after summary produced %d log lines, want shared rate limit", len(lines))
	}
}

func TestRPCLoggerRetriesSummaryWhenAccessRecordWinsInterval(t *testing.T) {
	now := time.Date(2026, time.July, 27, 0, 0, 0, 0, time.UTC)
	var lines []string
	var scheduled []func()
	logger := newRPCCompletionLoggerWithClockAndScheduler(func(line string) error {
		lines = append(lines, line)
		return nil
	}, func() time.Time { return now }, func(delay time.Duration, f func()) {
		if delay != 10*time.Second {
			t.Fatalf("summary delay = %v, want 10s", delay)
		}
		scheduled = append(scheduled, f)
	})
	interceptor := logger.UnaryInterceptor()
	call := func() {
		_, _ = interceptor(context.Background(), nil,
			&grpc.UnaryServerInfo{FullMethod: "/test.Service/Get"},
			func(context.Context, interface{}) (interface{}, error) { return nil, nil })
	}

	call()
	call()
	now = now.Add(10 * time.Second)
	call()
	call()
	scheduled[0]()
	if len(scheduled) != 2 {
		t.Fatalf("scheduled callbacks = %d, want summary retry", len(scheduled))
	}
	if len(lines) != 2 {
		t.Fatalf("got %d log lines before retry, want 2: %v", len(lines), lines)
	}

	now = now.Add(10 * time.Second)
	scheduled[1]()
	if len(lines) != 3 {
		t.Fatalf("got %d log lines after retry, want 3: %v", len(lines), lines)
	}
	if got := parseAccessLogSummary(t, lines[2]); got.Suppressed != 1 {
		t.Fatalf("suppressed = %d, want 1 since last access record", got.Suppressed)
	}
}

func TestRPCLoggerRateLimitIsConcurrent(t *testing.T) {
	now := time.Date(2026, time.July, 27, 0, 0, 0, 0, time.UTC)
	var lines []string
	var linesMu sync.Mutex
	logger := newRPCCompletionLoggerWithClockAndScheduler(func(line string) error {
		linesMu.Lock()
		defer linesMu.Unlock()
		lines = append(lines, line)
		return nil
	}, func() time.Time { return now }, func(time.Duration, func()) {})
	interceptor := logger.UnaryInterceptor()

	const calls = 100
	var wg sync.WaitGroup
	wg.Add(calls)
	for range calls {
		go func() {
			defer wg.Done()
			_, _ = interceptor(context.Background(), nil,
				&grpc.UnaryServerInfo{FullMethod: "/test.Service/Get"},
				func(context.Context, interface{}) (interface{}, error) { return nil, nil })
		}()
	}
	wg.Wait()

	if len(lines) != 1 {
		t.Fatalf("concurrent calls produced %d log lines, want 1", len(lines))
	}
	now = now.Add(10 * time.Second)
	_, _ = interceptor(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/test.Service/Get"},
		func(context.Context, interface{}) (interface{}, error) { return nil, nil })
	if got := parseAccessLog(t, lines[1]); got.Suppressed != calls-1 {
		t.Fatalf("suppressed = %d, want %d", got.Suppressed, calls-1)
	}
}

func TestRPCLoggerSchedulerMayRunSynchronously(t *testing.T) {
	now := time.Date(2026, time.July, 27, 0, 0, 0, 0, time.UTC)
	var lines []string
	scheduleCalls := 0
	logger := newRPCCompletionLoggerWithClockAndScheduler(func(line string) error {
		lines = append(lines, line)
		return nil
	}, func() time.Time { return now }, func(delay time.Duration, f func()) {
		scheduleCalls++
		now = now.Add(delay)
		f()
	})
	interceptor := logger.UnaryInterceptor()

	for range 2 {
		_, _ = interceptor(context.Background(), nil,
			&grpc.UnaryServerInfo{FullMethod: "/test.Service/Get"},
			func(context.Context, interface{}) (interface{}, error) { return nil, nil })
	}

	if scheduleCalls != 1 || len(lines) != 2 {
		t.Fatalf("synchronous scheduler = %d calls, %d lines; want 1 call and access+summary", scheduleCalls, len(lines))
	}
	if got := parseAccessLogSummary(t, lines[1]); got.Suppressed != 1 {
		t.Fatalf("suppressed = %d, want 1", got.Suppressed)
	}
}

func TestRPCLoggerUnaryError(t *testing.T) {
	sink, capturedRecord := captureAccessLog(t)
	logger := newRPCCompletionLogger(sink)
	info := &grpc.UnaryServerInfo{FullMethod: "/test.Service/Set"}
	wantErr := status.Error(codes.PermissionDenied, "not allowed")

	response, err := logger.UnaryInterceptor()(context.Background(), "secret request", info,
		func(context.Context, interface{}) (interface{}, error) {
			return nil, wantErr
		})
	if err != wantErr {
		t.Fatalf("UnaryInterceptor() error = %v, want original error %v", err, wantErr)
	}
	if response != nil {
		t.Fatalf("UnaryInterceptor() response = %v, want nil", response)
	}

	got := capturedRecord()
	if got.Code != codes.PermissionDenied.String() {
		t.Fatalf("access log code = %q, want %q", got.Code, codes.PermissionDenied)
	}
}

func TestRPCLoggerUnaryContextErrorUsesGRPCCode(t *testing.T) {
	sink, capturedRecord := captureAccessLog(t)
	logger := newRPCCompletionLogger(sink)

	_, err := logger.UnaryInterceptor()(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/test.Service/Get"},
		func(context.Context, interface{}) (interface{}, error) {
			return nil, context.DeadlineExceeded
		})
	if err != context.DeadlineExceeded {
		t.Fatalf("UnaryInterceptor() error = %v, want original context error", err)
	}
	if got := capturedRecord(); got.Code != codes.DeadlineExceeded.String() {
		t.Fatalf("access log code = %q, want %q", got.Code, codes.DeadlineExceeded)
	}
}

func TestRPCLoggerStreamError(t *testing.T) {
	sink, capturedRecord := captureAccessLog(t)
	logger := newRPCCompletionLogger(sink)
	ctx := peer.NewContext(context.Background(), &peer.Peer{
		Addr: &net.UnixAddr{Name: "/var/run/gnmi/gnmi.sock", Net: "unix"},
	})
	stream := &accessLogServerStream{ctx: ctx}
	info := &grpc.StreamServerInfo{FullMethod: "/gnmi.gNMI/Subscribe"}
	wantErr := status.Error(codes.Canceled, "client closed stream")

	err := logger.StreamInterceptor()(nil, stream, info,
		func(interface{}, grpc.ServerStream) error {
			return wantErr
		})
	if err != wantErr {
		t.Fatalf("StreamInterceptor() error = %v, want original error %v", err, wantErr)
	}

	got := capturedRecord()
	want := rpcCompletionRecord{
		Version:  2,
		RPCType:  "stream",
		Method:   "/gnmi.gNMI/Subscribe",
		PeerType: "unix",
		Peer:     "/var/run/gnmi/gnmi.sock",
		Code:     codes.Canceled.String(),
	}
	if got.Version != want.Version || got.RPCType != want.RPCType || got.Method != want.Method ||
		got.PeerType != want.PeerType || got.Peer != want.Peer || got.Code != want.Code {
		t.Fatalf("access log = %+v, want %+v", got, want)
	}
}

func TestRPCLoggerDoesNotPropagateLoggingPanic(t *testing.T) {
	logger := newRPCCompletionLogger(func(string) error { panic("log sink failure") })

	response, err := logger.UnaryInterceptor()(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/test.Service/Get"},
		func(context.Context, interface{}) (interface{}, error) { return "response", nil })
	if err != nil || response != "response" {
		t.Fatalf("UnaryInterceptor() = %v, %v; want response, nil", response, err)
	}
}

func TestRPCLoggerRecordsInnerShortCircuit(t *testing.T) {
	sink, capturedRecord := captureAccessLog(t)
	logger := newRPCCompletionLogger(sink)
	calls := []string{}
	shortCircuit := &mockInterceptor{name: "short-circuit", calls: &calls, shouldReplace: true}
	chain := NewChain(logger, shortCircuit)

	response, err := chain.UnaryInterceptor()(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/gnoi.os.OS/Activate"},
		func(context.Context, interface{}) (interface{}, error) {
			t.Fatal("handler called after inner interceptor short-circuited")
			return nil, nil
		})
	if err != nil {
		t.Fatalf("UnaryInterceptor() returned error: %v", err)
	}
	if response != "short-circuit response" {
		t.Fatalf("UnaryInterceptor() response = %v, want short-circuit response", response)
	}
	if got := capturedRecord(); got.Method != "/gnoi.os.OS/Activate" || got.Code != codes.OK.String() {
		t.Fatalf("access log = %+v, want short-circuited RPC with OK status", got)
	}
}

func TestDeriveRequestFields(t *testing.T) {
	getPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "get"}}}
	ctx := peer.NewContext(context.Background(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 1234},
		AuthInfo: credentials.TLSInfo{
			State: tls.ConnectionState{
				PeerCertificates: []*x509.Certificate{{
					Subject: pkix.Name{CommonName: "client-cn"},
				}},
				VerifiedChains: [][]*x509.Certificate{{{
					Subject: pkix.Name{CommonName: "client-cn"},
				}}},
			},
		},
	})

	got := deriveRequestFields(ctx, &gnmipb.GetRequest{Path: []*gnmipb.Path{getPath}})
	if got.peerType != "tcp" || got.address != "10.0.0.1:1234" ||
		got.principal != "client-cn" || got.authType != "tls" ||
		!reflect.DeepEqual(got.paths, []string{"/get"}) {
		t.Fatalf("deriveRequestFields() = %+v", got)
	}

	unverifiedCtx := peer.NewContext(context.Background(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "spoofed-cn"}}},
		}},
	})
	if got := deriveRequestFields(unverifiedCtx, nil); got.principal != "" {
		t.Fatalf("unverified certificate principal = %q, want empty", got.principal)
	}

	empty := deriveRequestFields(context.Background(), nil)
	if empty.peerType != "unknown" || empty.address != "" ||
		empty.principal != "" || empty.authType != "" || len(empty.paths) != 0 {
		t.Fatalf("deriveRequestFields() defaults = %+v", empty)
	}
}

func TestRPCLoggerRedactsPathKeysWithoutMutatingRequest(t *testing.T) {
	newPath := func(name, secret string) *gnmipb.Path {
		return &gnmipb.Path{
			Element: []string{"legacy-" + secret},
			Origin:  "openconfig",
			Target:  "CONFIG_DB",
			Elem: []*gnmipb.PathElem{{
				Name: name,
				Key:  map[string]string{"name": secret},
			}},
		}
	}

	getPath := newPath("interface", "Ethernet0")
	deletePath := newPath("delete", "delete-secret")
	replacePath := newPath("replace", "replace-secret")
	updatePath := newPath("update", "update-secret")
	tests := []struct {
		name        string
		method      string
		req         interface{}
		sourcePaths []*gnmipb.Path
	}{
		{
			name:        "Get",
			method:      gnmiGetMethod,
			req:         &gnmipb.GetRequest{Path: []*gnmipb.Path{getPath}},
			sourcePaths: []*gnmipb.Path{getPath},
		},
		{
			name:   "Set",
			method: gnmiSetMethod,
			req: &gnmipb.SetRequest{
				Delete:  []*gnmipb.Path{deletePath},
				Replace: []*gnmipb.Update{{Path: replacePath}},
				Update:  []*gnmipb.Update{{Path: updatePath}},
			},
			sourcePaths: []*gnmipb.Path{deletePath, replacePath, updatePath},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var line string
			logger := newRPCCompletionLogger(func(got string) error {
				line = got
				return nil
			})
			_, err := logger.UnaryInterceptor()(context.Background(), test.req,
				&grpc.UnaryServerInfo{FullMethod: test.method},
				func(context.Context, interface{}) (interface{}, error) { return nil, nil })
			if err != nil {
				t.Fatalf("UnaryInterceptor() failed: %v", err)
			}

			var record rpcCompletionRecord
			payload := strings.TrimPrefix(line, rpcCompletionLogPrefix+" ")
			if err := json.Unmarshal([]byte(payload), &record); err != nil {
				t.Fatalf("cannot decode completion record: %v", err)
			}
			if len(record.Path) != len(test.sourcePaths) {
				t.Fatalf("logged paths = %v, want %d paths", record.Path, len(test.sourcePaths))
			}
			for i, loggedPath := range record.Path {
				sourcePath := test.sourcePaths[i]
				wantPath := "/" + sourcePath.GetElem()[0].GetName()
				if loggedPath != wantPath {
					t.Fatalf("logged path[%d] = %q, want %q", i, loggedPath, wantPath)
				}
				if got := sourcePath.GetElem()[0].GetKey()["name"]; got == "" {
					t.Fatalf("source path[%d] key was mutated", i)
				}
				if strings.Contains(line, sourcePath.GetElem()[0].GetKey()["name"]) ||
					strings.Contains(line, sourcePath.GetElement()[0]) {
					t.Fatalf("completion record leaked path key: %s", line)
				}
			}
		})
	}
}

func TestFormatRequestPathFormatsSONiCPath(t *testing.T) {
	path := &gnmipb.Path{Elem: []*gnmipb.PathElem{
		{Name: "PORT"},
		{Name: "Ethernet0"},
		{Name: "admin_status"},
	}}
	if got := formatRequestPath(path); got != "/PORT/Ethernet0/admin_status" {
		t.Fatalf("formatRequestPath() = %q, want /PORT/Ethernet0/admin_status", got)
	}
}

func TestFormatRequestPathMarksInvalidPaths(t *testing.T) {
	for _, path := range []*gnmipb.Path{
		nil,
		{Elem: []*gnmipb.PathElem{nil}},
		{Elem: []*gnmipb.PathElem{{}}},
	} {
		if got := formatRequestPath(path); got != "<invalid>" {
			t.Fatalf("formatRequestPath() = %q, want <invalid>", got)
		}
	}
}

func TestGNMIGetPolicyAndSummary(t *testing.T) {
	now := time.Date(2026, time.August, 5, 0, 0, 0, 0, time.UTC)
	capture := &completionCapture{}
	logger := newRPCCompletionLoggerWithClockAndScheduler(
		capture.sink,
		func() time.Time { return now },
		capture.schedule,
	)
	interceptor := logger.UnaryInterceptor()
	policy := rpcLogPolicyForMethod(gnmiGetMethod)

	const calls = 100
	for range calls {
		_, _ = interceptor(context.Background(), nil,
			&grpc.UnaryServerInfo{FullMethod: gnmiGetMethod},
			func(context.Context, interface{}) (interface{}, error) { return nil, nil })
	}

	lines, delays, callbacks := capture.snapshot()
	if len(lines) != policy.burst ||
		!reflect.DeepEqual(delays, []time.Duration{policy.summaryInterval}) ||
		len(callbacks) != 1 {
		t.Fatalf("Get policy output = lines %d delays %v callbacks %d",
			len(lines), delays, len(callbacks))
	}

	now = now.Add(policy.summaryInterval)
	callbacks[0]()
	lines, _, _ = capture.snapshot()
	if len(lines) != policy.burst+1 {
		t.Fatalf("Get lines after summary = %d, want %d", len(lines), policy.burst+1)
	}
	summary := parseAccessLogSummary(t, lines[len(lines)-1])
	if summary.Method != gnmiGetMethod || summary.Code != codes.OK.String() ||
		summary.Suppressed != uint64(calls-policy.burst) {
		t.Fatalf("Get summary = %+v", summary)
	}
}

func TestGNMISetPolicyIsUnlimited(t *testing.T) {
	capture := &completionCapture{}
	logger := newRPCCompletionLoggerWithClockAndScheduler(
		capture.sink, time.Now, capture.schedule)
	interceptor := logger.UnaryInterceptor()

	const calls = 100
	for range calls {
		_, _ = interceptor(context.Background(), nil,
			&grpc.UnaryServerInfo{FullMethod: gnmiSetMethod},
			func(context.Context, interface{}) (interface{}, error) { return nil, nil })
	}

	lines, delays, callbacks := capture.snapshot()
	if len(lines) != calls || len(delays) != 0 || len(callbacks) != 0 {
		t.Fatalf("Set policy output = lines %d delays %v callbacks %d",
			len(lines), delays, len(callbacks))
	}
}
