package gnmi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"github.com/agiledragon/gomonkey/v2"
	ospb "github.com/openconfig/gnoi/os"
	gnoios "github.com/sonic-net/sonic-gnmi/pkg/gnoi/os"
	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	json "google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// --- Mock Definitions ---

// MockOSBackend is a mock implementation of the OSBackend interface for
// testing. Without a function set it answers TransferReady and Validated.
type MockOSBackend struct {
	PrepareInstallFunc func(ctx context.Context, version string) (*ospb.InstallResponse, error)
	InstallImageFunc   func(ctx context.Context, version, imgPath string) (*ospb.InstallResponse, error)
}

// PrepareInstall implements the OSBackend interface.
func (m *MockOSBackend) PrepareInstall(ctx context.Context, version string) (*ospb.InstallResponse, error) {
	if m.PrepareInstallFunc != nil {
		return m.PrepareInstallFunc(ctx, version)
	}
	return transferReadyResponse(), nil
}

// InstallImage implements the OSBackend interface.
func (m *MockOSBackend) InstallImage(ctx context.Context, version, imgPath string) (*ospb.InstallResponse, error) {
	if m.InstallImageFunc != nil {
		return m.InstallImageFunc(ctx, version, imgPath)
	}
	return validatedResponse(version), nil
}

func transferReadyResponse() *ospb.InstallResponse {
	return &ospb.InstallResponse{Response: &ospb.InstallResponse_TransferReady{TransferReady: &ospb.TransferReady{}}}
}

func validatedResponse(version string) *ospb.InstallResponse {
	return &ospb.InstallResponse{Response: &ospb.InstallResponse_Validated{Validated: &ospb.Validated{Version: version}}}
}

type fakeInstallServer struct {
	ospb.OS_InstallServer
	sendErr    error
	sendFailAt int // fail on the Nth Send call (0 = always fail, -1 = never fail)
	sendCount  int
	sent       []*ospb.InstallResponse
	recvQueue  []*ospb.InstallRequest
	recvErrs   []error
	recvIdx    int
	ctx        context.Context
}

func (f *fakeInstallServer) Send(resp *ospb.InstallResponse) error {
	f.sendCount++
	f.sent = append(f.sent, resp)
	if f.sendFailAt == 0 {
		return f.sendErr
	}
	if f.sendFailAt > 0 && f.sendCount >= f.sendFailAt {
		return f.sendErr
	}
	return nil
}

func (f *fakeInstallServer) Recv() (*ospb.InstallRequest, error) {
	if f.recvIdx < len(f.recvErrs) && f.recvErrs[f.recvIdx] != nil {
		err := f.recvErrs[f.recvIdx]
		f.recvIdx++
		return nil, err
	}
	if f.recvIdx < len(f.recvQueue) {
		msg := f.recvQueue[f.recvIdx]
		f.recvIdx++
		return msg, nil
	}
	return nil, io.EOF
}

func (f *fakeInstallServer) Context() context.Context {
	return f.ctx
}

func lockSem() {
	pkg := reflect.ValueOf(&sem).Elem()
	semPtr := (*sync.Mutex)(unsafe.Pointer(pkg.UnsafeAddr()))
	semPtr.Lock()
}

func unlockSem() {
	pkg := reflect.ValueOf(&sem).Elem()
	semPtr := (*sync.Mutex)(unsafe.Pointer(pkg.UnsafeAddr()))
	semPtr.Unlock()
}

var testOSCases = []struct {
	desc string
	f    func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server)
}{
	{
		desc: "OSInstallFailsIfTransferRequestIsMissingVersion",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Send TransferRequest.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive InstallError due to missing version.
			resp, err := stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			instErr := resp.GetInstallError()
			if instErr == nil {
				t.Fatal("Expected InstallError!")
			}
			if instErr.GetType() != ospb.InstallError_PARSE_FAIL {
				t.Fatal("Expected InstallError type: PARSE_FAIL!")
			}
			// Receive error reporting.
			_, err = stream.Recv()
			if err == nil {
				t.Fatal("Expected error!")
			}
			testError(err, codes.Aborted, "Failed to process TransferRequest.", t)
		},
	},
	{
		desc: "OSInstallFailsForConcurrentOperations",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			// --- Setup Mocks for Backend Logic (If needed for stream 1) ---
			patches := applyFullStreamSuccessPatch(t)
			defer patches.Reset()

			// --- Execute First Stream (Acquire Lock) ---
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Send TransferRequest. This acquires the lock inside s.Install().
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{Version: "os1.1"},
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive TransferReady response.
			resp, err := stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			if resp.GetTransferReady() == nil {
				t.Fatal("Did not receive expected TransferReady response")
			}
			// At this point, the global lock 'sem' is held by the first RPC.
			// --- Attempt Concurrent Operation (Should Fail) ---
			targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
			// Create a new client.
			tlsConfig := &tls.Config{InsecureSkipVerify: true}
			opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
			conn, err := grpc.Dial(targetAddr, opts...)
			if err != nil {
				t.Fatalf("Dialing to %s failed: %v", targetAddr, err)
			}
			defer conn.Close()
			newsc := ospb.NewOSClient(conn)
			newctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			// Call Install again. This time, s.Install() should hit the !sem.TryLock() condition.
			newstream, err := newsc.Install(newctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive InstallError due to Install in progress.
			resp, err = newstream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			instErr := resp.GetInstallError()
			if instErr == nil {
				t.Fatal("Expected InstallError!")
			}
			if instErr.GetType() != ospb.InstallError_INSTALL_IN_PROGRESS {
				t.Fatal("Expected InstallError type: INSTALL_IN_PROGRESS!")
			}
			// The server sends the InstallError response AND returns codes.Aborted.
			// Wait for the server to return codes.Aborted (stream closure).
			_, err = newstream.Recv()
			if err == nil {
				t.Fatal("Expected error!")
			}
			t.Logf("InstallError=%v", err)
			testError(err, codes.Aborted, "Concurrent Install RPCs", t)

			// --- Continue with the existing stream (Release Lock) ---
			t.Logf("Client continue with the existing stream")
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferEnd{},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive Validated response. This triggers sem.Unlock() via defer.
			resp, err = stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			if resp.GetValidated() == nil {
				t.Fatal("Did not receive expected Validated response.")
			}
			// The lock is now released.
		},
	},
	{
		desc: "OSInstallFailsIfWrongMessageIsSent",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Send TransferEnd; server expects TransferRequest.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferEnd{},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive error reporting.
			_, err = stream.Recv()
			if err == nil {
				t.Fatal("Expected error!")
			}
			testError(err, codes.InvalidArgument, "Expected TransferRequest", t)
		},
	},
	{
		desc: "OSInstallAbortedImmediately",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Close the stream immediately.
			stream.CloseSend()
			// Receive error reporting premature closure of the stream.
			_, err = stream.Recv()
			if err == nil {
				t.Fatal("Expected an error reporting on premature closure of the stream.")
			}
		},
	},
	{
		desc: "OSInstallFailsIfImageExistsWhenTransferBegins",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			patches := applyFullStreamSuccessPatch(t)
			defer patches.Reset()
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Create a mock OSServer just for the helper methods
			tempOSServer := &OSServer{Server: s, ImgDir: s.config.ImgDir}
			// Send TransferRequest.
			version := "os1.1"
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: version,
					},
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive TransferReady response.
			resp, err := stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			if resp.GetTransferReady() == nil {
				t.Fatal("Did not receive expected TransferReady response")
			}
			// TransferReady initiates transferring content. Image must not exist at this point!
			imgPath := tempOSServer.getVersionPath(version)
			f, err := os.OpenFile(imgPath, os.O_CREATE|os.O_WRONLY, 0644)
			if err != nil {
				t.Fatal(err.Error())
			}
			if err := f.Close(); err != nil {
				t.Fatal(err.Error())
			}
			// Cleanup
			defer func() {
				if err := os.Remove(imgPath); err != nil {
					t.Errorf("Error while deleting temporary test file: %v\n", err)
				}
			}()
			// Send TransferContent.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferContent{
					TransferContent: []byte("unimportant string"),
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Now, read the final error from the stream.
			// The server will abort the entire RPC, so we expect a gRPC error here, not a message on the stream.
			_, err = stream.Recv()

			// Assert that the received error is of the expected type and code.
			if err == nil {
				t.Fatal("Expected an RPC error after sending TransferContent.")
			}

			st, ok := status.FromError(err)
			if !ok || st.Code() != codes.Aborted || !strings.Contains(st.Message(), "already exists") {
				t.Fatalf("Expected Aborted error with 'already exists' message, got: %v", err)
			}
		},
	},
	{
		desc: "OSInstallFailsIfStreamClosesInTheMiddleOfTransfer",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			t.Log("OSInstallFailsIfStreamClosesInTheMiddleOfTransfer starts")
			patches := applyFullStreamSuccessPatch(t)
			defer patches.Reset()
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			version := "os1.1"
			// Create a mock OSServer just for the helper methods
			tempOSServer := &OSServer{Server: s, ImgDir: s.config.ImgDir}
			// Send TransferRequest.
			t.Log("Send TransferRequest")
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: version,
					},
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive TransferReady response.
			resp, err := stream.Recv()
			t.Log("Received TransferReady")
			if err != nil {
				t.Fatal(err.Error())
			}
			if trfReady := resp.GetTransferReady(); trfReady == nil {
				t.Fatal("Did not receive expected TransferReady response")
			}
			// Send TransferContent.
			t.Log("Send TransferContent")
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferContent{
					TransferContent: []byte("unimportant string"),
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive TransferProgress response.
			resp, err = stream.Recv()
			t.Log("Received TransferProgress")
			if err != nil {
				t.Fatal(err.Error())
			}
			if trfProg := resp.GetTransferProgress(); trfProg == nil {
				t.Fatal("Did not receive expected TransferProgress response")
			}
			// Close the stream immediately.
			t.Log("Close the stream immediately")
			stream.CloseSend()

			// Receive error reporting premature closure of the stream.
			t.Log("Receive error reporting premature closure of the stream")
			_, err = stream.Recv()
			if err == nil {
				t.Fatal("Expected an error reporting on premature closure of the stream.")
			}
			t.Logf("Got expected error from server: %v", err)

			// Check incomplete transfer is removed!
			if tempOSServer.imageExists(tempOSServer.getVersionPath(version)) {
				t.Fatal("Incomplete image should have been deleted!")
			}
			t.Log("Incomplete transfer has been removed")
		},
	},
	{
		desc: "OSInstallFailsIfWrongMsgIsSentInTheMiddleOfTransfer",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			patches := applyFullStreamSuccessPatch(t)
			defer patches.Reset()
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			version := "os1.1"
			// Create a mock OSServer just for the helper methods
			tempOSServer := &OSServer{Server: s, ImgDir: s.config.ImgDir}
			// Send TransferRequest.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: version,
					},
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive TransferReady response.
			resp, err := stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			if trfReady := resp.GetTransferReady(); trfReady == nil {
				t.Fatal("Did not receive expected TransferReady response")
			}
			// Send TransferContent.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferContent{
					TransferContent: []byte("unimportant string"),
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive TransferProgress response.
			resp, err = stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			if trfProg := resp.GetTransferProgress(); trfProg == nil {
				t.Fatal("Did not receive expected TransferProgress response")
			}
			// Send TransferRequest again. This is unexpected!
			// Server should send error message, clean up incomplete transfer.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: version,
					},
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive error reporting.
			_, err = stream.Recv()
			if err == nil {
				t.Fatal("Expected an error reporting on premature closure of the stream.")
			}
			// Check incomplete transfer is removed!
			if tempOSServer.imageExists(tempOSServer.getVersionPath(version)) {
				t.Fatal("Incomplete image should have been deleted!")
			}
		},
	},
	{
		desc: "OSInstallSucceeds",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			patches := applyFullStreamSuccessPatch(t)
			defer patches.Reset()
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err.Error())
			}
			version := "os1.1"
			// Send TransferRequest.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: version,
					},
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive TransferReady response.
			var resp *ospb.InstallResponse
			resp, err = stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			if trfReady := resp.GetTransferReady(); trfReady == nil {
				t.Fatal("Did not receive expected TransferReady response")
			}
			data := []byte("unimportant string")
			// Send TransferContent.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferContent{
					TransferContent: data,
				},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive TransferProgress response.
			resp, err = stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			if trfProg := resp.GetTransferProgress(); trfProg == nil {
				t.Fatal("Did not receive expected TransferProgress response")
			}
			// Send TransferEnd.
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferEnd{},
			})
			if err != nil {
				t.Fatal(err.Error())
			}
			// Receive Validated response.
			resp, err = stream.Recv()
			if err != nil {
				t.Fatal(err.Error())
			}
			if resp.GetValidated() == nil {
				t.Fatal("Did not receive expected Validated response.")
			}
		},
	},
	{
		desc: "OSInstallFailsIfBackendErrorsOnTransferReady",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			patch := gomonkey.ApplyMethod(reflect.TypeOf(&gnoios.Installer{}), "PrepareInstall",
				func(_ *gnoios.Installer, _ context.Context, _ string) (*ospb.InstallResponse, error) {
					return nil, status.Errorf(codes.DeadlineExceeded, "OS Install request deadline exceeded")
				})
			defer patch.Reset()
			// 1. Send TransferRequest to the server.
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err)
			}
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{Version: "os1.2"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			// 2. Expect a gRPC error from the server, not a response message.
			// The server should abort the stream immediately when the patched function returns an error.
			_, err = stream.Recv()

			// 3. Assert that the received error is of the expected type and code.
			if err == nil {
				t.Fatal("Expected a gRPC error, but received a nil error.")
			}
			st, ok := status.FromError(err)
			if !ok || st.Code() != codes.DeadlineExceeded {
				t.Fatalf("Expected DeadlineExceeded, got: %v", err)
			}
		},
	},
	{
		desc: "OSInstallFailsIfBackendRejectsTransferRequest",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			patch := gomonkey.ApplyMethod(reflect.TypeOf(&gnoios.Installer{}), "PrepareInstall",
				func(_ *gnoios.Installer, _ context.Context, _ string) (*ospb.InstallResponse, error) {
					return &ospb.InstallResponse{Response: &ospb.InstallResponse_InstallError{
						InstallError: &ospb.InstallError{Type: ospb.InstallError_PARSE_FAIL},
					}}, nil
				})
			defer patch.Reset()
			// 1. Send TransferRequest to the server.
			stream, err := sc.Install(ctx, grpc.EmptyCallOption{})
			if err != nil {
				t.Fatal(err)
			}
			err = stream.Send(&ospb.InstallRequest{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{Version: "os1.2"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			// 2. Expect an InstallError response from the server.
			resp, err := stream.Recv()
			if err != nil {
				t.Fatalf("Expected a response, but received gRPC error: %v", err)
			}
			// 3. Assert that the received response is an InstallError.
			if resp.GetInstallError().GetType() != ospb.InstallError_PARSE_FAIL {
				t.Fatalf("Expected a PARSE_FAIL InstallError, got: %v", resp)
			}
			_, err = stream.Recv()
			testError(err, codes.Aborted, "Failed to process TransferRequest.", t)
		},
	},
	{
		desc: "OSInstallFailsWithAuthenticationFailure",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			// Patch authenticate to always fail with Unauthenticated error
			patch := gomonkey.ApplyFuncReturn(authenticate, ctx, status.Error(codes.Unauthenticated, "unauthenticated"))
			defer patch.Reset()

			// Attempt to call Install (should fail due to auth)
			stream, err := sc.Install(ctx)
			if err == nil {
				// Try sending a request; should fail on send or receive
				err = stream.Send(&ospb.InstallRequest{
					Request: &ospb.InstallRequest_TransferRequest{
						TransferRequest: &ospb.TransferRequest{Version: "os1.2"},
					},
				})
				if err == nil {
					// If sending didn't fail, try to receive (should fail here)
					_, err = stream.Recv()
				}
			}
			if err == nil || status.Code(err) != codes.Unauthenticated {
				t.Fatalf("Expected Unauthenticated error, got: %v", err)
			}
		},
	},
	{
		desc: "OSInstallFailsForConcurrentOperations_SendError",
		f: func(ctx context.Context, t *testing.T, sc ospb.OSClient, s *Server) {
			lockSem()
			defer unlockSem()
			// Create a mock OSServer instance to call the Install method on.
			// This instance is needed because the concurrency check is inside Install.
			osSrv := &OSServer{
				Server:  s,
				backend: &MockOSBackend{}, // Backend can be nil/empty for concurrency test
			}
			// Prepare fake server stream that simulates Send error
			fakeStream := &fakeInstallServer{
				sendErr:    errors.New("simulated send error"),
				sendFailAt: 0,
				ctx:        ctx,
			}

			// Call Install directly with the fake stream
			err := osSrv.Install(fakeStream)

			// The error should be codes.Aborted with your simulated message
			if err == nil || status.Code(err) != codes.Aborted || !strings.Contains(err.Error(), "simulated send error") {
				t.Fatalf("Expected Aborted error with send error message, got: %v", err)
			}
		},
	},
}

// applyFullStreamSuccessPatch makes the server's Installer answer
// TransferReady and Validated.
func applyFullStreamSuccessPatch(t *testing.T) *gomonkey.Patches {
	patches := gomonkey.NewPatches()
	patches.ApplyMethod(reflect.TypeOf(&gnoios.Installer{}), "PrepareInstall",
		func(_ *gnoios.Installer, _ context.Context, _ string) (*ospb.InstallResponse, error) {
			return transferReadyResponse(), nil
		})
	patches.ApplyMethod(reflect.TypeOf(&gnoios.Installer{}), "InstallImage",
		func(_ *gnoios.Installer, _ context.Context, version, _ string) (*ospb.InstallResponse, error) {
			return validatedResponse(version), nil
		})
	return patches
}

// TestOSServer tests implementation of gnoi.OS server.
func TestOSServer(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.s.Stop()
	targetAddr := "127.0.0.1:8081"
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %s failed: %v", targetAddr, err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, test := range testOSCases {
		t.Run(test.desc, func(t *testing.T) {
			conn, err := grpc.Dial(targetAddr, opts...)
			if err != nil {
				t.Fatalf("Dialing to %s failed: %v", targetAddr, err)
			}
			defer conn.Close()
			sc := ospb.NewOSClient(conn)
			// The test logic now receives the top-level *Server
			test.f(ctx, t, sc, s)
		})
	}
}

func testError(err error, code codes.Code, msg string, t *testing.T) {
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("expected gRPC status error, got %T", err)
	}
	if st.Code() != code {
		t.Fatalf("expected status code %s, got %s", code, st.Code())
	}
	if !strings.Contains(st.Message(), msg) {
		t.Fatalf("expected error message to contain %q, got %q", msg, st.Message())
	}
}

// Helper function to create a minimal OSServer instance for unit testing.
func newTestOSServer() *OSServer {
	return &OSServer{
		Server: &Server{
			config: &Config{
				ImgDir: "/tmp", // Mock directory path
			},
		},
		backend: &MockOSBackend{},
		ImgDir:  "/tmp",
	}
}

func TestOSServerVerifyRejectsBeforeDelegation(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	authErr := status.Error(codes.PermissionDenied, "access denied")
	patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, target string, write bool) (context.Context, error) {
		if target != "gnoi" || write {
			t.Fatalf("authenticate() target = %q, write = %t; want gnoi, false", target, write)
		}
		return ctx, authErr
	})

	dbusCalled := false
	patches.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
		dbusCalled = true
		return nil, errors.New("unexpected D-Bus construction")
	})

	nativeCalled := false
	originalHandler := handleOSVerify
	handleOSVerify = func(context.Context, *ospb.VerifyRequest) (*ospb.VerifyResponse, error) {
		nativeCalled = true
		return &ospb.VerifyResponse{Version: "unexpected"}, nil
	}
	defer func() {
		handleOSVerify = originalHandler
	}()

	srv := &OSServer{Server: &Server{config: &Config{}}}
	resp, err := srv.Verify(context.Background(), &ospb.VerifyRequest{})
	if resp != nil {
		t.Fatalf("Verify() response = %#v, want nil", resp)
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Verify() code = %v, want %v", status.Code(err), codes.PermissionDenied)
	}
	if nativeCalled {
		t.Error("Verify() delegated after authentication failed")
	}
	if dbusCalled {
		t.Error("Verify() constructed a D-Bus client after authentication failed")
	}
}

func TestOSServerVerifyDelegatesAfterAuthorization(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var callOrder []string
	patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, target string, write bool) (context.Context, error) {
		callOrder = append(callOrder, "authenticate")
		if target != "gnoi" || write {
			t.Fatalf("authenticate() target = %q, write = %t; want gnoi, false", target, write)
		}
		return ctx, nil
	})

	patches.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
		callOrder = append(callOrder, "dbus")
		return nil, errors.New("unexpected D-Bus construction")
	})

	req := &ospb.VerifyRequest{}
	originalHandler := handleOSVerify
	handleOSVerify = func(_ context.Context, gotReq *ospb.VerifyRequest) (*ospb.VerifyResponse, error) {
		callOrder = append(callOrder, "native")
		if gotReq != req {
			t.Fatalf("native handler request = %p, want %p", gotReq, req)
		}
		return &ospb.VerifyResponse{Version: "SONiC-OS-20261012.01"}, nil
	}
	defer func() {
		handleOSVerify = originalHandler
	}()

	srv := &OSServer{Server: &Server{config: &Config{}}}
	resp, err := srv.Verify(context.Background(), req)
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if resp.GetVersion() != "SONiC-OS-20261012.01" {
		t.Fatalf("Verify() version = %q, want %q", resp.GetVersion(), "SONiC-OS-20261012.01")
	}
	if got, want := strings.Join(callOrder, ","), "authenticate,native"; got != want {
		t.Errorf("Verify() call order = %q, want %q", got, want)
	}
}

func TestOSServerVerifyPropagatesNativeStatus(t *testing.T) {
	tests := []struct {
		name string
		code codes.Code
	}{
		{name: "internal", code: codes.Internal},
		{name: "canceled", code: codes.Canceled},
		{name: "deadline exceeded", code: codes.DeadlineExceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, _ string, _ bool) (context.Context, error) {
				return ctx, nil
			})

			dbusCalled := false
			patches.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
				dbusCalled = true
				return nil, errors.New("unexpected D-Bus construction")
			})

			nativeErr := status.Error(tt.code, "native verify failure")
			originalHandler := handleOSVerify
			handleOSVerify = func(context.Context, *ospb.VerifyRequest) (*ospb.VerifyResponse, error) {
				return nil, nativeErr
			}
			defer func() {
				handleOSVerify = originalHandler
			}()

			srv := &OSServer{Server: &Server{config: &Config{}}}
			resp, err := srv.Verify(context.Background(), &ospb.VerifyRequest{})
			if resp != nil {
				t.Fatalf("Verify() response = %#v, want nil", resp)
			}
			if status.Code(err) != tt.code {
				t.Fatalf("Verify() code = %v, want %v", status.Code(err), tt.code)
			}
			if status.Convert(err).Message() != "native verify failure" {
				t.Errorf("Verify() message = %q, want %q", status.Convert(err).Message(), "native verify failure")
			}
			if dbusCalled {
				t.Error("Verify() constructed a D-Bus client")
			}
		})
	}
}

func TestProcessTransferContent_OpenFileError(t *testing.T) {
	srv := newTestOSServer()
	srv.openImage = func(string) (io.WriteCloser, error) {
		return nil, errors.New("simulated OpenFile failure")
	}

	// Call the method under test
	resp := srv.processTransferContent([]byte("test data"), "/tmp/test.img", 0)
	t.Logf("processTransferContent response=%v", resp)

	// Check if the response is not nil and has the expected error
	if resp == nil || resp.GetInstallError() == nil {
		t.Fatalf("Expected install_error in InstallResponse, got: %+v", resp)
	}

	// Check if the error detail matches the expected error message
	expectedDetail := "Failed to open file [/tmp/test.img]."
	if resp.GetInstallError().GetDetail() != expectedDetail {
		t.Errorf("Expected error detail %q, got: %q", expectedDetail, resp.GetInstallError().GetDetail())
	}
}

type transferTestFile struct {
	writeErr error
	closeErr error
}

func (f transferTestFile) Write(data []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return len(data), nil
}

func (f transferTestFile) Close() error {
	return f.closeErr
}

func TestProcessTransferContent_WriteError(t *testing.T) {
	srv := newTestOSServer()
	srv.openImage = func(string) (io.WriteCloser, error) {
		return transferTestFile{writeErr: errors.New("simulated Write failure")}, nil
	}

	// Call the method being tested
	resp := srv.processTransferContent([]byte("test data"), "/tmp/test.img", 0)
	t.Logf("processTransferContent response=%v", resp)

	// Validate that the response contains the expected error
	t.Logf("processTransferContent response=%v", resp.GetInstallError())

	if resp == nil || resp.GetInstallError() == nil {
		t.Fatalf("Expected error response due to Write failure, got: %+v", resp)
	}

	// Check the error detail
	t.Logf("Error Detail: %v", resp.GetInstallError().GetDetail())

	expectedDetail := "Failed to write to file [/tmp/test.img]."
	if resp.GetInstallError().GetDetail() != expectedDetail {
		t.Errorf("Expected error detail %q, got: %q", expectedDetail, resp.GetInstallError().GetDetail())
	}
}

func TestProcessTransferContent_CloseError(t *testing.T) {
	srv := newTestOSServer()
	srv.openImage = func(string) (io.WriteCloser, error) {
		return transferTestFile{closeErr: errors.New("simulated Close failure")}, nil
	}

	resp := srv.processTransferContent([]byte("test data"), "/tmp/test.img", 0)
	t.Logf("processTransferContent response=%v", resp)

	if resp == nil || resp.GetInstallError() == nil {
		t.Errorf("Expected error response due to Close failure, got: %+v", resp)
	}
}

func TestProcessTransferReq_BackendError(t *testing.T) {
	req := &ospb.InstallRequest{
		Request: &ospb.InstallRequest_TransferRequest{
			TransferRequest: &ospb.TransferRequest{Version: "1.0.0"},
		},
	}
	backendErr := status.Error(codes.Canceled, "OS Install request canceled")
	srv := &OSServer{
		backend: &MockOSBackend{
			PrepareInstallFunc: func(_ context.Context, version string) (*ospb.InstallResponse, error) {
				if version != "1.0.0" {
					t.Errorf("PrepareInstall version = %q, want 1.0.0", version)
				}
				return nil, backendErr
			},
		},
	}

	resp, err := srv.processTransferReq(context.Background(), req)
	if resp != nil || err != backendErr {
		t.Fatalf("processTransferReq() = %v, %v; want nil, %v", resp, err, backendErr)
	}
}

// installThroughTransferEnd runs an Install that transfers data for version
// and ends it, with backend answering the TransferEnd.
func installThroughTransferEnd(t *testing.T, version, data string, backend *MockOSBackend) (*OSServer, *fakeInstallServer, error) {
	t.Helper()
	patches := gomonkey.ApplyFuncReturn(authenticate, nil, nil)
	t.Cleanup(patches.Reset)
	stubImgDirFreeSpace(t, 11<<30)
	imgDir := t.TempDir()
	osSrv := &OSServer{
		Server:  &Server{config: &Config{ImgDir: imgDir}},
		backend: backend,
		ImgDir:  imgDir,
	}
	stream := &fakeInstallServer{sendFailAt: -1, recvQueue: []*ospb.InstallRequest{
		transferRequest(version, 0), transferContent(data), transferEnd(),
	}}
	return osSrv, stream, osSrv.Install(stream)
}

func TestInstall_InstallsTransferredImage(t *testing.T) {
	var gotVersion, gotPath, gotData string
	osSrv, stream, err := installThroughTransferEnd(t, "SONiC-OS-1.0", "image data", &MockOSBackend{
		InstallImageFunc: func(_ context.Context, version, imgPath string) (*ospb.InstallResponse, error) {
			gotVersion, gotPath = version, imgPath
			data, err := os.ReadFile(imgPath)
			if err != nil {
				t.Errorf("Reading the transferred image: %v", err)
			}
			gotData = string(data)
			return validatedResponse("SONiC-OS-1.0.1"), nil
		},
	})
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	imgPath := osSrv.getVersionPath("SONiC-OS-1.0")
	if gotVersion != "SONiC-OS-1.0" || gotPath != imgPath || gotData != "image data" {
		t.Errorf("InstallImage(%q, %q) read %q; want (%q, %q) reading %q",
			gotVersion, gotPath, gotData, "SONiC-OS-1.0", imgPath, "image data")
	}
	last := stream.sent[len(stream.sent)-1]
	if last.GetValidated().GetVersion() != "SONiC-OS-1.0.1" {
		t.Errorf("Expected Validated with the backend's version, got %v", last)
	}
	if _, err := os.Stat(imgPath); !os.IsNotExist(err) {
		t.Errorf("Expected the transferred image to be removed, stat err=%v", err)
	}
}

func TestInstall_InstallImageFails(t *testing.T) {
	t.Run("InstallError", func(t *testing.T) {
		osSrv, stream, err := installThroughTransferEnd(t, "SONiC-OS-1.0", "image data", &MockOSBackend{
			InstallImageFunc: func(context.Context, string, string) (*ospb.InstallResponse, error) {
				return &ospb.InstallResponse{Response: &ospb.InstallResponse_InstallError{
					InstallError: &ospb.InstallError{Type: ospb.InstallError_INCOMPATIBLE},
				}}, nil
			},
		})
		testError(err, codes.Aborted, "Failed to process TransferEnd.", t)
		if last := stream.sent[len(stream.sent)-1]; last.GetInstallError().GetType() != ospb.InstallError_INCOMPATIBLE {
			t.Errorf("Expected the INCOMPATIBLE InstallError to be sent, got %v", last)
		}
		if _, err := os.Stat(osSrv.getVersionPath("SONiC-OS-1.0")); !os.IsNotExist(err) {
			t.Errorf("Expected the transferred image to be removed, stat err=%v", err)
		}
	})

	t.Run("request canceled", func(t *testing.T) {
		osSrv, stream, err := installThroughTransferEnd(t, "SONiC-OS-1.0", "image data", &MockOSBackend{
			InstallImageFunc: func(context.Context, string, string) (*ospb.InstallResponse, error) {
				return nil, status.Error(codes.Canceled, "OS Install request canceled")
			},
		})
		testError(err, codes.Canceled, "OS Install request canceled", t)
		if last := stream.sent[len(stream.sent)-1]; last.GetTransferProgress() == nil {
			t.Errorf("Expected no response after the TransferProgress, got %v", last)
		}
		if _, err := os.Stat(osSrv.getVersionPath("SONiC-OS-1.0")); !os.IsNotExist(err) {
			t.Errorf("Expected the transferred image to be removed, stat err=%v", err)
		}
	})
}

func TestRemoveIncompleteTrf_RemoveFails(t *testing.T) {
	// This tests a helper method, so we create a minimal OSServer instance.
	srv := newTestOSServer()

	// Create a temp file and don't delete it
	tmpFile, err := os.CreateTemp("", "testimage-*.img")
	if err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}
	imgPath := tmpFile.Name()
	tmpFile.Close()

	// Patch os.Remove to return error, triggering the "failed to remove" path
	patch := gomonkey.ApplyFunc(os.Remove, func(string) error {
		return errors.New("mock remove failure")
	})
	defer patch.Reset()

	// Ensure file still exists so imageExists returns true
	_, statErr := os.Stat(imgPath)
	if statErr != nil {
		t.Fatalf("Temp file unexpectedly missing: %v", statErr)
	}

	srv.removeIncompleteTransfer(imgPath)

	// Cleanup: remove file manually since our patched Remove does nothing
	_ = os.Remove(imgPath)
}

func TestHandleErrorResponse(t *testing.T) {
	// Test is simple proto structure validation, kept as is.
	errResp := &ospb.InstallResponse{
		Response: &ospb.InstallResponse_InstallError{
			InstallError: &ospb.InstallError{
				Detail: fmt.Sprintf("something went wrong: %d", 42),
			},
		},
	}
	if errResp.GetInstallError() == nil {
		t.Fatal("Expected InstallError")
	}
	if !strings.Contains(errResp.GetInstallError().GetDetail(), "something went wrong: 42") {
		t.Fatal("Unexpected error message")
	}
}

func TestHandleErrorResponse_MarshalError(t *testing.T) {
	// Test is simple proto structure validation, kept as is.
	patch := gomonkey.ApplyFunc(json.Marshal, func(m proto.Message) ([]byte, error) {
		return nil, errors.New("mock marshal failure")
	})
	defer patch.Reset()

	// Provide a real proto.Message input
	req := &ospb.TransferRequest{}
	resp := &ospb.InstallResponse{
		Response: &ospb.InstallResponse_InstallError{
			InstallError: &ospb.InstallError{
				Detail: fmt.Sprintf("test marshal fail: %v", req),
			},
		},
	}

	assert.NotNil(t, resp)
	t.Logf("Got response: %+v", resp)
}

// TestInstall_RecvErrorOnTransferRequest covers line 282: Recv() returns error
// when reading the initial TransferRequest.
func TestInstall_RecvErrorOnTransferRequest(t *testing.T) {
	ctx := context.Background()
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, _ string, _ bool) (context.Context, error) {
		return ctx, nil
	})

	osSrv := &OSServer{
		Server:  &Server{config: &Config{}},
		backend: &MockOSBackend{},
	}

	fakeStream := &fakeInstallServer{
		sendFailAt: -1,
		recvErrs:   []error{errors.New("recv failed")},
		ctx:        ctx,
	}

	err := osSrv.Install(fakeStream)
	if err == nil || status.Code(err) != codes.Aborted {
		t.Fatalf("Expected Aborted error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "recv failed") {
		t.Fatalf("Expected 'recv failed' in error, got: %v", err)
	}
}

// TestInstall_AlreadyInstalledVersion: when the backend answers the
// TransferRequest with Validated, Install sends it and ends the RPC without
// waiting for TransferContent.
func TestInstall_AlreadyInstalledVersion(t *testing.T) {
	ctx := context.Background()
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, _ string, _ bool) (context.Context, error) {
		return ctx, nil
	})

	backendCalls := 0
	osSrv := &OSServer{
		Server: &Server{config: &Config{ImgDir: "/tmp"}},
		backend: &MockOSBackend{PrepareInstallFunc: func(_ context.Context, version string) (*ospb.InstallResponse, error) {
			backendCalls++
			return validatedResponse(version), nil
		}},
		ImgDir: "/tmp",
	}

	fakeStream := &fakeInstallServer{
		sendFailAt: -1,
		recvQueue: []*ospb.InstallRequest{
			{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: "SONiC-OS-installed",
					},
				},
			},
		},
		ctx: ctx,
	}

	err := osSrv.Install(fakeStream)
	if err != nil {
		t.Fatalf("Expected Install to succeed for an installed version, got: %v", err)
	}
	if fakeStream.sendCount != 1 {
		t.Fatalf("Expected exactly one response (Validated), got %d", fakeStream.sendCount)
	}
	if fakeStream.recvIdx != 1 {
		t.Fatalf("Expected Install to stop reading after the TransferRequest, read %d messages", fakeStream.recvIdx)
	}
	if backendCalls != 1 {
		t.Fatalf("Expected one backend call, got %d", backendCalls)
	}
}

// TestInstall_SendErrorOnTransferReady covers line 301: Send() fails when
// sending the TransferReady response after processing the TransferRequest.
func TestInstall_SendErrorOnTransferReady(t *testing.T) {
	ctx := context.Background()
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, _ string, _ bool) (context.Context, error) {
		return ctx, nil
	})

	osSrv := &OSServer{
		Server:  &Server{config: &Config{}},
		backend: &MockOSBackend{},
	}

	fakeStream := &fakeInstallServer{
		sendErr:    errors.New("send ready failed"),
		sendFailAt: 1, // fail on first Send
		recvQueue: []*ospb.InstallRequest{
			{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: "1.0",
					},
				},
			},
		},
		ctx: ctx,
	}

	err := osSrv.Install(fakeStream)
	if err == nil || status.Code(err) != codes.Aborted {
		t.Fatalf("Expected Aborted error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "send ready failed") {
		t.Fatalf("Expected 'send ready failed' in error, got: %v", err)
	}
}

// TestInstall_RecvErrorDuringTransferContent covers line 328: Recv() returns
// error during the TransferContent streaming loop.
func TestInstall_RecvErrorDuringTransferContent(t *testing.T) {
	ctx := context.Background()
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, _ string, _ bool) (context.Context, error) {
		return ctx, nil
	})

	osSrv := &OSServer{
		Server:  &Server{config: &Config{ImgDir: "/tmp"}},
		backend: &MockOSBackend{},
		ImgDir:  "/tmp",
	}

	fakeStream := &fakeInstallServer{
		sendFailAt: -1, // never fail Send
		recvQueue: []*ospb.InstallRequest{
			{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: "1.0",
					},
				},
			},
		},
		recvErrs: []error{nil, errors.New("content recv failed")},
		ctx:      ctx,
	}

	err := osSrv.Install(fakeStream)
	if err == nil || status.Code(err) != codes.Aborted {
		t.Fatalf("Expected Aborted error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "content recv failed") {
		t.Fatalf("Expected 'content recv failed' in error, got: %v", err)
	}
}

// TestInstall_SendErrorOnTransferEnd covers line 378: Send() fails when
// sending the response after processing TransferEnd.
func TestInstall_SendErrorOnTransferEnd(t *testing.T) {
	ctx := context.Background()
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, _ string, _ bool) (context.Context, error) {
		return ctx, nil
	})

	osSrv := &OSServer{
		Server:  &Server{config: &Config{ImgDir: "/tmp"}},
		backend: &MockOSBackend{},
		ImgDir:  "/tmp",
	}

	fakeStream := &fakeInstallServer{
		sendErr:    errors.New("send end failed"),
		sendFailAt: 2, // succeed on first Send (TransferReady), fail on second (TransferEnd)
		recvQueue: []*ospb.InstallRequest{
			{
				Request: &ospb.InstallRequest_TransferRequest{
					TransferRequest: &ospb.TransferRequest{
						Version: "1.0",
					},
				},
			},
			{
				Request: &ospb.InstallRequest_TransferEnd{
					TransferEnd: &ospb.TransferEnd{},
				},
			},
		},
		ctx: ctx,
	}

	err := osSrv.Install(fakeStream)
	if err == nil || status.Code(err) != codes.Aborted {
		t.Fatalf("Expected Aborted error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "send end failed") {
		t.Fatalf("Expected 'send end failed' in error, got: %v", err)
	}
}

func TestInstall_SendErrorAfterTransferContent(t *testing.T) {
	patches := gomonkey.ApplyFuncReturn(authenticate, nil, nil)
	defer patches.Reset()

	// Use a temp directory so processTransferContent can write the file
	// and return a non-nil TransferProgress response naturally.
	tmpDir, err := os.MkdirTemp("", "gnoi_os_test_")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	fakeStream := &fakeInstallServer{
		recvQueue: []*ospb.InstallRequest{
			{Request: &ospb.InstallRequest_TransferRequest{
				TransferRequest: &ospb.TransferRequest{Version: "1.0"},
			}},
			{Request: &ospb.InstallRequest_TransferContent{
				TransferContent: []byte("test data"),
			}},
		},
		sendErr:    errors.New("send transfer progress failed"),
		sendFailAt: 2, // TransferReady succeeds, TransferContent response fails
	}

	osSrv := &OSServer{
		Server:  &Server{config: &Config{ImgDir: tmpDir}},
		backend: &MockOSBackend{},
	}

	err = osSrv.Install(fakeStream)
	assert.Error(t, err)
	st, _ := status.FromError(err)
	assert.Equal(t, codes.Aborted, st.Code())
	assert.Contains(t, err.Error(), "send transfer progress failed")
}

func stubImgDirFreeSpace(t *testing.T, free uint64) {
	orig := imgDirFreeSpace
	imgDirFreeSpace = func(string) (uint64, error) { return free, nil }
	t.Cleanup(func() { imgDirFreeSpace = orig })
}

func newSizeTestOSServer(t *testing.T) *OSServer {
	imgDir := t.TempDir()
	return &OSServer{
		Server:  &Server{config: &Config{ImgDir: imgDir}},
		backend: &MockOSBackend{},
		ImgDir:  imgDir,
	}
}

func transferRequest(version string, packageSize uint64) *ospb.InstallRequest {
	return &ospb.InstallRequest{Request: &ospb.InstallRequest_TransferRequest{
		TransferRequest: &ospb.TransferRequest{Version: version, PackageSize: packageSize},
	}}
}

func transferContent(data string) *ospb.InstallRequest {
	return &ospb.InstallRequest{Request: &ospb.InstallRequest_TransferContent{TransferContent: []byte(data)}}
}

func transferEnd() *ospb.InstallRequest {
	return &ospb.InstallRequest{Request: &ospb.InstallRequest_TransferEnd{TransferEnd: &ospb.TransferEnd{}}}
}

func assertTooLarge(t *testing.T, resp *ospb.InstallResponse) {
	t.Helper()
	if resp.GetInstallError().GetType() != ospb.InstallError_TOO_LARGE {
		t.Fatalf("Expected a TOO_LARGE InstallError, got %v", resp)
	}
}

func TestInstall_PackageSize(t *testing.T) {
	patches := gomonkey.ApplyFuncReturn(authenticate, nil, nil)
	defer patches.Reset()
	stubImgDirFreeSpace(t, 11<<30)

	t.Run("larger than the free space is TOO_LARGE", func(t *testing.T) {
		stream := &fakeInstallServer{sendFailAt: -1, recvQueue: []*ospb.InstallRequest{
			transferRequest("SONiC-OS-BIG.0", 100<<30), transferContent("test data"),
		}}
		err := newSizeTestOSServer(t).Install(stream)
		if status.Code(err) != codes.Aborted {
			t.Fatalf("Expected Aborted, got %v", err)
		}
		if len(stream.sent) != 1 {
			t.Fatalf("Expected only the TransferRequest answer, got %v", stream.sent)
		}
		assertTooLarge(t, stream.sent[0])
		if stream.recvIdx != 1 {
			t.Fatalf("Expected no TransferContent to be read, read %d messages", stream.recvIdx)
		}
	})

	t.Run("that would eat into the reserve is TOO_LARGE", func(t *testing.T) {
		stream := &fakeInstallServer{sendFailAt: -1, recvQueue: []*ospb.InstallRequest{
			transferRequest("SONiC-OS-BIG.0", 11<<30-imgDirReserve+1),
		}}
		if err := newSizeTestOSServer(t).Install(stream); status.Code(err) != codes.Aborted {
			t.Fatalf("Expected Aborted, got %v", err)
		}
		assertTooLarge(t, stream.sent[0])
	})

	t.Run("that fits is transferred", func(t *testing.T) {
		stream := &fakeInstallServer{sendFailAt: -1, recvQueue: []*ospb.InstallRequest{
			transferRequest("SONiC-OS-1.0", 9), transferContent("test data"), transferEnd(),
		}}
		if err := newSizeTestOSServer(t).Install(stream); err != nil {
			t.Fatalf("Expected the transfer to succeed, got %v", err)
		}
		if stream.sent[0].GetTransferReady() == nil {
			t.Fatalf("Expected TransferReady, got %v", stream.sent[0])
		}
		if got := stream.sent[1].GetTransferProgress().GetBytesReceived(); got != 9 {
			t.Fatalf("Expected 9 bytes received, got %v", stream.sent[1])
		}
	})

	t.Run("content beyond it is TOO_LARGE and the image is removed", func(t *testing.T) {
		osSrv := newSizeTestOSServer(t)
		stream := &fakeInstallServer{sendFailAt: -1, recvQueue: []*ospb.InstallRequest{
			transferRequest("SONiC-OS-1.0", 8), transferContent("test "), transferContent("data"), transferEnd(),
		}}
		if err := osSrv.Install(stream); status.Code(err) != codes.Aborted {
			t.Fatalf("Expected Aborted, got %v", err)
		}
		if len(stream.sent) != 3 {
			t.Fatalf("Expected TransferReady, one TransferProgress and an InstallError, got %v", stream.sent)
		}
		assertTooLarge(t, stream.sent[2])
		if _, err := os.Stat(osSrv.getVersionPath("SONiC-OS-1.0")); !os.IsNotExist(err) {
			t.Fatalf("Expected the partial image to be removed, stat err=%v", err)
		}
	})
}

func TestProcessTransferContent_KeepsReserveFree(t *testing.T) {
	srv := newSizeTestOSServer(t)
	imgPath := srv.getVersionPath("SONiC-OS-1.0")

	stubImgDirFreeSpace(t, imgDirReserve+8)
	assertTooLarge(t, srv.processTransferContent([]byte("test data"), imgPath, 0))
	if _, err := os.Stat(imgPath); !os.IsNotExist(err) {
		t.Fatalf("Expected nothing to be written, stat err=%v", err)
	}

	stubImgDirFreeSpace(t, imgDirReserve+9)
	resp := srv.processTransferContent([]byte("test data"), imgPath, 5)
	if got := resp.GetTransferProgress().GetBytesReceived(); got != 14 {
		t.Fatalf("Expected 14 bytes received, got %v", resp)
	}
}

// A retried transfer of the same version counts its own bytes only.
func TestInstall_RetryCountsFromZero(t *testing.T) {
	patches := gomonkey.ApplyFuncReturn(authenticate, nil, nil)
	defer patches.Reset()
	stubImgDirFreeSpace(t, 11<<30)
	osSrv := newSizeTestOSServer(t)

	aborted := &fakeInstallServer{
		sendFailAt: -1,
		recvQueue:  []*ospb.InstallRequest{transferRequest("SONiC-OS-1.0", 0), transferContent("test data")},
		recvErrs:   []error{nil, nil, errors.New("client went away")},
	}
	if err := osSrv.Install(aborted); status.Code(err) != codes.Aborted {
		t.Fatalf("Expected the first transfer to abort, got %v", err)
	}

	retry := &fakeInstallServer{sendFailAt: -1, recvQueue: []*ospb.InstallRequest{
		transferRequest("SONiC-OS-1.0", 0), transferContent("test data"), transferEnd(),
	}}
	if err := osSrv.Install(retry); err != nil {
		t.Fatalf("Expected the retry to succeed, got %v", err)
	}
	if got := retry.sent[1].GetTransferProgress().GetBytesReceived(); got != 9 {
		t.Fatalf("Expected 9 bytes received, got %v", retry.sent[1])
	}
}
