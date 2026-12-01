package file

import (
	"bytes"
	"context"
	"crypto/md5"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/openconfig/gnoi/file"
	"github.com/openconfig/gnoi/types"
	"github.com/sonic-net/sonic-gnmi/gnoi_client/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type putTestServer struct {
	pb.UnimplementedFileServer
	requests chan []*pb.PutRequest
}

func (server *putTestServer) Put(stream pb.File_PutServer) error {
	var requests []*pb.PutRequest
	for {
		request, err := stream.Recv()
		if err == io.EOF {
			server.requests <- requests
			return stream.SendAndClose(&pb.PutResponse{})
		}
		if err != nil {
			return err
		}
		requests = append(requests, request)
	}
}

func TestPutSendsProtocolChunksAndMD5(t *testing.T) {
	payload := bytes.Repeat([]byte("abcd"), 33*1024)
	inputFile := filepath.Join(t.TempDir(), "candidate.yaml")
	if err := os.WriteFile(inputFile, payload, 0600); err != nil {
		t.Fatal(err)
	}
	const remotePath = "/tmp/candidate.yaml"
	const permissions = 0640
	oldArgs, oldInputFile := *config.Args, *config.InputFile
	*config.Args = `{"remote_file":"/tmp/candidate.yaml","permissions":416}`
	*config.InputFile = inputFile
	t.Cleanup(func() { *config.Args, *config.InputFile = oldArgs, oldInputFile })

	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	t.Cleanup(server.Stop)
	testServer := &putTestServer{requests: make(chan []*pb.PutRequest, 1)}
	pb.RegisterFileServer(server, testServer)
	go server.Serve(listener)

	conn, err := grpc.NewClient("passthrough:///file-put-test", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	Put(conn, ctx)
	requests := <-testServer.requests

	if len(requests) != 5 {
		t.Fatalf("received %d requests, want open, three chunks, and hash", len(requests))
	}
	if open := requests[0].GetOpen(); open.GetRemoteFile() != remotePath || open.GetPermissions() != permissions {
		t.Fatalf("unexpected open request %v", open)
	}
	const maxChunk = 64 * 1024
	remaining := payload
	for i, request := range requests[1:4] {
		want := remaining[:min(maxChunk, len(remaining))]
		if !bytes.Equal(request.GetContents(), want) {
			t.Fatalf("chunk %d differs from input or exceeds %d bytes", i+1, maxChunk)
		}
		remaining = remaining[len(want):]
	}
	want := md5.Sum(payload)
	if hash := requests[4].GetHash(); hash.GetMethod() != types.HashType_MD5 || !bytes.Equal(hash.GetHash(), want[:]) {
		t.Fatalf("received hash %v, want MD5 %x", hash, want)
	}
}
