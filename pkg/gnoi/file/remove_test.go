package file

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	gnoi_file_pb "github.com/openconfig/gnoi/file"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHandleFileRemoveValidation(t *testing.T) {
	tests := []struct {
		name string
		req  *gnoi_file_pb.RemoveRequest
		code codes.Code
	}{
		{name: "nil request", code: codes.InvalidArgument},
		{name: "empty path", req: &gnoi_file_pb.RemoveRequest{}, code: codes.InvalidArgument},
		{name: "persistent path", req: &gnoi_file_pb.RemoveRequest{RemoteFile: "/etc/sonic/config_db.json"}, code: codes.PermissionDenied},
		{name: "traversal", req: &gnoi_file_pb.RemoveRequest{RemoteFile: "/tmp/a/../b"}, code: codes.PermissionDenied},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response, err := HandleFileRemove(context.Background(), test.req)
			if response != nil || status.Code(err) != test.code {
				t.Fatalf("response=%v code=%v, want nil/%v; err=%v", response, status.Code(err), test.code, err)
			}
		})
	}
}

func TestHandleFileRemoveDLDDInbox(t *testing.T) {
	root := setTempHostRoot(t)
	destination := root + dlddRulesInboxPath
	if err := os.MkdirAll(filepath.Dir(destination), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("rules"), dlddRulesInboxMode); err != nil {
		t.Fatal(err)
	}
	response, err := HandleFileRemove(context.Background(), &gnoi_file_pb.RemoveRequest{RemoteFile: dlddRulesInboxPath})
	if response != nil || status.Code(err) != codes.PermissionDenied {
		t.Fatalf("response=%v code=%v, want nil/PermissionDenied; err=%v", response, status.Code(err), err)
	}
	if content, readErr := os.ReadFile(destination); readErr != nil || string(content) != "rules" {
		t.Fatalf("protected inbox changed: content=%q err=%v", content, readErr)
	}
}

func TestHandleFileRemovePrimaryWorkflow(t *testing.T) {
	root := setTempHostRoot(t)
	destination := filepath.Join(root, "tmp", "remove.txt")
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("remove me"), 0644); err != nil {
		t.Fatal(err)
	}
	response, err := HandleFileRemove(context.Background(), &gnoi_file_pb.RemoveRequest{RemoteFile: "/tmp/remove.txt"})
	if err != nil || response == nil {
		t.Fatalf("HandleFileRemove: response=%v err=%v", response, err)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("destination still exists: %v", err)
	}
}

func TestHandleFileRemoveFilesystemFailures(t *testing.T) {
	setTempHostRoot(t)
	response, err := HandleFileRemove(context.Background(), &gnoi_file_pb.RemoveRequest{RemoteFile: "/tmp/file"})
	if response == nil || status.Code(err) != codes.NotFound {
		t.Fatalf("Remove() = %v, %v; want NotFound", response, err)
	}
}

func TestStagingOperationsRejectLinkedParents(t *testing.T) {
	root := setTempHostRoot(t)
	target := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "tmp"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "tmp", "linked")); err != nil {
		t.Fatal(err)
	}
	path := "/tmp/linked/candidate.yaml"
	if err := HandlePut(successfulPut(path, 0644, []byte("candidate"))); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Put with linked parent: %v", err)
	}
	if _, err := HandleFileRemove(context.Background(), &gnoi_file_pb.RemoveRequest{RemoteFile: path}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Remove with linked parent: %v", err)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("staging affected linked directory: %v, %v", entries, err)
	}
}
