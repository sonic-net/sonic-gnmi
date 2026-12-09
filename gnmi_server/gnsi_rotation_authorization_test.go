package gnmi

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/openconfig/gnsi/authz"
	"github.com/openconfig/gnsi/certz"
	"github.com/openconfig/gnsi/credentialz"
	"github.com/openconfig/gnsi/pathz"
	"github.com/sonic-net/sonic-gnmi/internal/authentication"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type rotationAccountAuthStream struct {
	credentialz.Credentialz_RotateAccountCredentialsServer
}

func (*rotationAccountAuthStream) Context() context.Context { return context.Background() }

type rotationHostAuthStream struct {
	credentialz.Credentialz_RotateHostParametersServer
}

func (*rotationHostAuthStream) Context() context.Context { return context.Background() }

type rotationCertAuthStream struct{ certz.Certz_RotateServer }

func (*rotationCertAuthStream) Context() context.Context { return context.Background() }

type rotationAuthzAuthStream struct{ authz.Authz_RotateServer }

func (*rotationAuthzAuthStream) Context() context.Context { return context.Background() }

type rotationPathzAuthStream struct{ pathz.Pathz_RotateServer }

func (*rotationPathzAuthStream) Context() context.Context { return context.Background() }

func TestRotationWriteAuthorization(t *testing.T) {
	server := &Server{config: &Config{}}
	handlers := []struct {
		name   string
		target string
		invoke func() error
	}{
		{"Credentialz.RotateAccountCredentials", "gnsi", func() error {
			return (&GNSICredentialzServer{Server: server}).RotateAccountCredentials(&rotationAccountAuthStream{})
		}},
		{"Credentialz.RotateHostParameters", "gnsi", func() error {
			return (&GNSICredentialzServer{Server: server}).RotateHostParameters(&rotationHostAuthStream{})
		}},
		{"Certz.Rotate", "gnoi", func() error {
			return (&GNSICertzServer{Server: server}).Rotate(&rotationCertAuthStream{})
		}},
		{"Authz.Rotate", "gnoi", func() error {
			return (&GNSIAuthzServer{Server: server}).Rotate(&rotationAuthzAuthStream{})
		}},
		{"Pathz.Rotate", "gnoi", func() error {
			return (&GNSIPathzServer{Server: server}).Rotate(&rotationPathzAuthStream{})
		}},
	}
	for _, handler := range handlers {
		t.Run(handler.name, func(t *testing.T) {
			otherTarget := "gnsi"
			if handler.target == otherTarget {
				otherTarget = "gnoi"
			}
			tests := []struct {
				name            string
				roles           []string
				unauthenticated bool
				want            codes.Code
			}{
				{name: "readonly", roles: []string{handler.target + "_readonly"}, want: codes.PermissionDenied},
				{name: "roleless", want: codes.PermissionDenied},
				{name: "wrong namespace", roles: []string{otherTarget + "_readwrite"}, want: codes.PermissionDenied},
				{name: "explicit deny", roles: []string{handler.target + "_noaccess"}, want: codes.PermissionDenied},
				{name: "deny before writer", roles: []string{handler.target + "_noaccess", handler.target + "_readwrite"}, want: codes.PermissionDenied},
				{name: "deny after writer", roles: []string{handler.target + "_readwrite", handler.target + "_noaccess"}, want: codes.PermissionDenied},
				{name: "writer", roles: []string{handler.target + "_readwrite"}, want: codes.Canceled},
				{name: "writer and reader", roles: []string{handler.target + "_readonly", handler.target + "_readwrite"}, want: codes.Canceled},
				{name: "unauthenticated", unauthenticated: true, want: codes.Unauthenticated},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					calls := 0
					check := func(_ *Config, ctx context.Context, target string, write bool) (context.Context, error) {
						calls++
						if target != handler.target {
							t.Fatalf("authorization target = %q, want %q", target, handler.target)
						}
						identity := authentication.AuthInfo{}
						ctx, err := authentication.Authenticate(ctx, &identity, target, write, func(ctx context.Context) (context.Context, error) {
							if tt.unauthenticated {
								return ctx, errors.New("synthetic authentication failure")
							}
							identity.User, identity.Roles = "fixture", tt.roles
							return ctx, nil
						})
						if err != nil {
							return ctx, err
						}
						// Stop permitted requests at the boundary, before any real backend work.
						return ctx, status.Error(codes.Canceled, "authorized test boundary")
					}
					previous := authenticateFunc
					authenticateFunc = check
					defer func() { authenticateFunc = previous }()
					patch := gomonkey.ApplyFunc(authenticate, check)
					defer patch.Reset()

					if err := handler.invoke(); status.Code(err) != tt.want {
						t.Fatalf("rotation error = %v, want %v", err, tt.want)
					}
					if calls != 1 {
						t.Fatalf("authorization calls = %d, want 1", calls)
					}
				})
			}
		})
	}
}
