package gnmi

// RPC-level tests for the source-address write denylist: they start a TLS gNMI
// server on TCP and check that gNMI Set and gNOI writes are rejected only for
// listed client addresses, while reads still succeed.

import (
	"context"
	"crypto/tls"
	"strings"
	"testing"
	"time"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	gnoi_file_pb "github.com/openconfig/gnoi/file"
	syspb "github.com/openconfig/gnoi/system"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/sonic-net/sonic-gnmi/pkg/ipdenylist"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	testcert "github.com/sonic-net/sonic-gnmi/testdata/tls"
)

func TestWriteDenylistOverTCP(t *testing.T) {
	ns, _ := sdcfg.GetDbDefaultNamespace()
	prepareDb(t, ns)

	nativeSet := &pb.SetRequest{
		Prefix: &pb.Path{Origin: "sonic-db"},
		Update: []*pb.Update{{
			Path: &pb.Path{Elem: []*pb.PathElem{
				{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT"}, {Name: "Ethernet0"}}},
			Val: &pb.TypedValue{Value: &pb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`{"admin_status": "down"}`)}},
		}},
	}
	// Native CONFIG_DB writes need the host D-Bus service, which unit tests lack,
	// so the allowed case sends an empty Set to show the RPC is accepted.
	// File.TransferToRemote needs write access and then reports Unimplemented,
	// so it shows whether a gNOI write passed the denylist without side effects.
	for _, tt := range []struct {
		name     string
		cidrs    []string
		request  *pb.SetRequest
		want     codes.Code
		wantGNOI codes.Code
	}{
		{name: "listed source", cidrs: []string{"127.0.0.0/8", "::1/128"}, request: nativeSet,
			want: codes.PermissionDenied, wantGNOI: codes.PermissionDenied},
		{name: "unlisted source", cidrs: []string{"192.0.2.0/24"}, request: &pb.SetRequest{},
			want: codes.OK, wantGNOI: codes.Unimplemented},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy, err := ipdenylist.New(tt.cidrs)
			if err != nil {
				t.Fatal(err)
			}
			certificate, err := testcert.NewCert()
			if err != nil {
				t.Fatalf("could not load server key pair: %s", err)
			}
			tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(&tls.Config{
				ClientAuth:   tls.RequestClientCert,
				Certificates: []tls.Certificate{certificate},
			}))}
			s, err := NewServer(&Config{
				Port:                8081,
				EnableTranslibWrite: true,
				EnableNativeWrite:   true,
				Threshold:           100,
				ImgDir:              "/tmp",
				WriteDenylist:       policy,
			}, tlsOpts, nil)
			if err != nil {
				t.Fatalf("Failed to create gNMI server: %v", err)
			}
			serveErr := make(chan error, 1)
			go func() { serveErr <- s.Serve() }()
			defer func() {
				s.ForceStop()
				if err := <-serveErr; err != nil {
					t.Errorf("gRPC server err: %v", err)
				}
			}()

			conn, err := grpc.Dial("127.0.0.1:8081",
				grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})))
			if err != nil {
				t.Fatalf("Dialing to 127.0.0.1:8081 failed: %v", err)
			}
			defer conn.Close()
			client := pb.NewGNMIClient(conn)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			_, err = client.Set(ctx, tt.request)
			if got := status.Code(err); got != tt.want {
				t.Fatalf("Set returned %v (err %v), want %v", got, err, tt.want)
			}
			_, gnoiErr := gnoi_file_pb.NewFileClient(conn).TransferToRemote(ctx, &gnoi_file_pb.TransferToRemoteRequest{})
			if got := status.Code(gnoiErr); got != tt.wantGNOI {
				t.Fatalf("File.TransferToRemote returned %v (err %v), want %v", got, gnoiErr, tt.wantGNOI)
			}
			for _, rpcErr := range []error{err, gnoiErr} {
				if msg := status.Convert(rpcErr).Message(); strings.Contains(msg, "127.0.0.") || strings.Contains(msg, "192.0.2.") {
					t.Fatalf("error message leaks policy contents: %q", msg)
				}
			}
			runTestGet(t, ctx, client, "COUNTERS_DB",
				`elem: <name: "COUNTERS" > elem: <name: "Ethernet68" >`, codes.OK, nil, false)
			if _, err := syspb.NewSystemClient(conn).Time(ctx, &syspb.TimeRequest{}); err != nil {
				t.Fatalf("System.Time returned %v, want success", err)
			}
		})
	}
}
