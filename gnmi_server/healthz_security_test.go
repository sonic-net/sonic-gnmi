package gnmi

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/openconfig/gnoi/healthz"
	"github.com/sonic-net/sonic-gnmi/internal/authentication"
	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type healthzAckSecurityBackend struct {
	ssc.FakeClient
	calls int
}

func (backend *healthzAckSecurityBackend) HealthzAck(string) (string, error) {
	backend.calls++
	return "", nil
}

func TestHealthzAcknowledgeWriteAuthorization(t *testing.T) {
	for _, tt := range []struct {
		name  string
		roles []string
		want  codes.Code
		calls int
	}{
		{name: "reader", roles: []string{"gnoi_readonly"}, want: codes.PermissionDenied},
		{name: "roleless", want: codes.PermissionDenied},
		{name: "wrong namespace", roles: []string{"gnsi_readwrite"}, want: codes.PermissionDenied},
		{name: "deny wins", roles: []string{"gnoi_readwrite", "gnoi_noaccess"}, want: codes.PermissionDenied},
		{name: "writer", roles: []string{"gnoi_readwrite"}, calls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(authenticate, func(_ *Config, ctx context.Context, target string, write bool) (context.Context, error) {
				identity := authentication.AuthInfo{}
				return authentication.Authenticate(ctx, &identity, target, write, func(ctx context.Context) (context.Context, error) {
					identity.User, identity.Roles = "fixture", tt.roles
					return ctx, nil
				})
			})
			backend := &healthzAckSecurityBackend{}
			connections := 0
			patches.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
				connections++
				return backend, nil
			})
			server := newHealthzArtifactTestServer()
			_, err := server.Acknowledge(context.Background(), &healthz.AcknowledgeRequest{Id: "/tmp/dump/fixture"})
			if status.Code(err) != tt.want {
				t.Fatalf("Acknowledge error = %v, want %v", err, tt.want)
			}
			if backend.calls != tt.calls || connections != tt.calls {
				t.Fatalf("backend calls = %d, connections = %d, want %d", backend.calls, connections, tt.calls)
			}
		})
	}
}

func TestHealthzArtifactContainment(t *testing.T) {
	previous := healthzHostRoot
	healthzHostRoot = t.TempDir()
	t.Cleanup(func() { healthzHostRoot = previous })
	root := healthzArtifactPath("/tmp/dump")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"/tmp/dump/fixture", "/tmp/dump-sibling/fixture", "/tmp/retained"} {
		path := healthzArtifactPath(id)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("inert fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../retained", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		id   string
		ok   bool
	}{
		{name: "artifact", id: "/tmp/dump/fixture", ok: true},
		{name: "sibling", id: "/tmp/dump-sibling/fixture"},
		{name: "parent", id: "/tmp/dump/../retained"},
		{name: "symlink", id: "/tmp/dump/link"},
		{name: "root directory", id: "/tmp/dump"},
		{name: "relative", id: "tmp/dump/fixture"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stream := &healthzArtifactTestStream{ctx: context.Background()}
			err := newHealthzArtifactTestServer().Artifact(&healthz.ArtifactRequest{Id: tt.id}, stream)
			if tt.ok {
				if err != nil || len(stream.responses) != 3 {
					t.Fatalf("valid artifact: responses=%d, error=%v", len(stream.responses), err)
				}
				if got := string(stream.responses[1].GetBytes()); got != "inert fixture" {
					t.Fatalf("artifact contents = %q", got)
				}
			} else if err == nil || len(stream.responses) != 0 {
				t.Fatalf("invalid artifact: responses=%d, error=%v", len(stream.responses), err)
			}
		})
	}
}

func TestHealthzArtifactRejectsUnsafeRoot(t *testing.T) {
	for _, kind := range []string{"symlink", "writable", "substituted"} {
		t.Run(kind, func(t *testing.T) {
			previous := healthzHostRoot
			healthzHostRoot = t.TempDir()
			t.Cleanup(func() { healthzHostRoot = previous })
			directory := healthzArtifactPath("/tmp/dump")
			if err := os.MkdirAll(filepath.Dir(directory), 0700); err != nil {
				t.Fatal(err)
			}
			target := t.TempDir()
			if err := os.WriteFile(filepath.Join(target, "fixture"), []byte("retained"), 0600); err != nil {
				t.Fatal(err)
			}
			if kind == "symlink" {
				if err := os.Symlink(target, directory); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(directory, 0700); err != nil {
					t.Fatal(err)
				}
				if kind == "writable" {
					if err := os.Chmod(directory, 0777); err != nil {
						t.Fatal(err)
					}
				} else {
					other, err := os.OpenRoot(target)
					if err != nil {
						t.Fatal(err)
					}
					defer other.Close()
					patches := gomonkey.ApplyFunc(os.OpenRoot, func(string) (*os.Root, error) {
						return other, nil
					})
					defer patches.Reset()
				}
			}
			stream := &healthzArtifactTestStream{ctx: context.Background()}
			err := newHealthzArtifactTestServer().Artifact(&healthz.ArtifactRequest{Id: "/tmp/dump/fixture"}, stream)
			if status.Code(err) != codes.PermissionDenied || len(stream.responses) != 0 {
				t.Fatalf("unsafe directory: responses=%d, error=%v", len(stream.responses), err)
			}
		})
	}
}
