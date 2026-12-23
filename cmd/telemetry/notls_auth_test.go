package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	jwt "github.com/dgrijalva/jwt-go"
	gnmi_pb "github.com/openconfig/gnmi/proto/gnmi"
	gnoi_file_pb "github.com/openconfig/gnoi/file"
	"github.com/redis/go-redis/v9"
	"github.com/sonic-net/sonic-gnmi/common_utils"
	gnmi "github.com/sonic-net/sonic-gnmi/gnmi_server"
	"github.com/sonic-net/sonic-gnmi/pkg/interceptors"
	spb_jwt "github.com/sonic-net/sonic-gnmi/proto/gnoi/jwt"
	testcert "github.com/sonic-net/sonic-gnmi/testdata/tls"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func setupNoTLSAuthTest(t *testing.T, extraArgs ...string) (*TelemetryConfig, *gnmi.Config, error) {
	t.Helper()
	return setupAuthenticationTest(t, append([]string{"-noTLS"}, extraArgs...)...)
}

func setupAuthenticationTest(t *testing.T, extraArgs ...string) (*TelemetryConfig, *gnmi.Config, error) {
	t.Helper()
	originalArgs := os.Args
	originalRefresh := gnmi.JwtRefreshInt
	originalValid := gnmi.JwtValidInt
	originalCRL := gnmi.GetCrlExpireDuration()
	t.Cleanup(func() {
		os.Args = originalArgs
		gnmi.JwtRefreshInt = originalRefresh
		gnmi.JwtValidInt = originalValid
		gnmi.SetCrlExpireDuration(originalCRL)
	})
	os.Args = append([]string{"test", "-port", "8080", "-unix_socket", "",
		"-bind_address", "127.0.0.1", "-gnmi_translib_write=false",
		"-gnmi_native_write=false"}, extraArgs...)
	return setupFlags(flag.NewFlagSet(t.Name(), flag.ContinueOnError))
}

// newFastTestCert returns a throwaway self-signed ECDSA certificate that is cheap
// to generate even under -race, unlike the 4096-bit RSA key from testcert.NewCert.
func newFastTestCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestNoTLSAuthenticationConfiguration(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want gnmi.AuthTypes
		err  bool
	}{
		{"password", []string{"-client_auth", "password"}, gnmi.AuthTypes{"password": true}, false},
		{"jwt", []string{"-client_auth", "jwt"}, gnmi.AuthTypes{"jwt": true}, false},
		{"password and jwt", []string{"-client_auth", "password,jwt"}, gnmi.AuthTypes{"password": true, "jwt": true}, false},
		{"certificate only", []string{"-client_auth", "cert"}, gnmi.AuthTypes{"cert": true}, false},
		{"certificate only with CA", []string{"-client_auth", "cert", "-ca_crt", "unused.pem"}, gnmi.AuthTypes{"cert": true}, false},
		{"mixed certificate and password", []string{"-client_auth", "cert,password"}, gnmi.AuthTypes{"cert": true, "password": true}, false},
		{"mixed with CA", []string{"-client_auth", "cert,jwt", "-ca_crt", "unused.pem"}, gnmi.AuthTypes{"cert": true, "jwt": true}, false},
		{"explicit none", []string{"-client_auth", "none"}, gnmi.AuthTypes{}, false},
		{"readonly default", nil, gnmi.AuthTypes{}, false},
		{"translib write default", []string{"-gnmi_translib_write=true"}, gnmi.AuthTypes{"password": true, "jwt": true}, false},
		{"native write default", []string{"-gnmi_native_write=true"}, gnmi.AuthTypes{"password": true, "jwt": true}, false},
		{"UDS only", []string{"-port", "0", "-unix_socket", "/tmp/test.sock", "-client_auth", "cert"}, gnmi.AuthTypes{"cert": true}, false},
		{"UDS only negative port", []string{"-port", "-1", "-unix_socket", "/tmp/test.sock", "-client_auth", "cert"}, gnmi.AuthTypes{"cert": true}, false},
		{"dual listener certificate only", []string{"-unix_socket", "/tmp/test.sock", "-client_auth", "cert"}, gnmi.AuthTypes{"cert": true}, false},
		{"TLS certificate", []string{"-noTLS=false", "-insecure", "-ca_crt", "unused.pem", "-client_auth", "cert"}, gnmi.AuthTypes{"cert": true}, false},
		{"TLS without CA rejected", []string{"-noTLS=false", "-insecure", "-client_auth", "cert"}, nil, true},
		{"TLS without CA optional client certificate rejected", []string{"-noTLS=false", "-insecure", "-allow_no_client_auth", "-client_auth", "cert"}, nil, true},
		{"TLS certificate-only write mode without CA rejected", []string{"-noTLS=false", "-insecure", "-gnmi_native_write=true", "-client_auth", "cert"}, nil, true},
		{"TLS mixed without CA", []string{"-noTLS=false", "-insecure", "-client_auth", "cert,password"}, gnmi.AuthTypes{"password": true}, false},
		{"TLS certificate and jwt without CA", []string{"-noTLS=false", "-insecure", "-client_auth", "cert,jwt"}, gnmi.AuthTypes{"jwt": true}, false},
		{"TLS all modes without CA", []string{"-noTLS=false", "-insecure", "-client_auth", "cert,password,jwt"}, gnmi.AuthTypes{"password": true, "jwt": true}, false},
		{"TLS mixed with CA", []string{"-noTLS=false", "-insecure", "-ca_crt", "unused.pem", "-client_auth", "cert,password,jwt"}, gnmi.AuthTypes{"cert": true, "password": true, "jwt": true}, false},
		{"TLS explicit none without CA", []string{"-noTLS=false", "-insecure", "-client_auth", "none"}, gnmi.AuthTypes{}, false},
		{"invalid authentication mode", []string{"-client_auth", "invalid"}, nil, true},
		{"malformed boolean", []string{"-noTLS=invalid"}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			telemetryCfg, cfg, err := setupNoTLSAuthTest(t, tt.args...)
			if tt.err {
				if err == nil || telemetryCfg != nil || cfg != nil {
					t.Fatalf("invalid configuration returned (%v, %v, %v)", telemetryCfg, cfg, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{"cert", "password", "jwt"} {
				if cfg.UserAuth.Enabled(mode) != tt.want.Enabled(mode) {
					t.Errorf("server authentication %q = %v, want %v", mode, cfg.UserAuth.Enabled(mode), tt.want.Enabled(mode))
				}
			}
			if cfg.UserAuth.Any() != tt.want.Any() {
				t.Errorf("server authentication enabled = %v, want %v", cfg.UserAuth.Any(), tt.want.Any())
			}
		})
	}
}

func TestTLSAuthenticationListenerConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name string
		port string
		uds  bool
		err  bool
	}{
		{"UDS only zero port", "0", true, false},
		{"UDS only negative port", "-1", true, false},
		{"TCP only", "8080", false, true},
		{"TCP and UDS", "8080", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"-port", tt.port, "-insecure", "-client_auth", "cert"}
			if tt.uds {
				args = append(args, "-unix_socket", filepath.Join(t.TempDir(), "gnmi.sock"))
			}
			telemetryCfg, cfg, err := setupAuthenticationTest(t, args...)
			if tt.err {
				if err == nil || !strings.Contains(err.Error(), "ca_crt") || telemetryCfg != nil || cfg != nil {
					t.Fatalf("TCP certificate-only configuration without CA returned (%v, %v, %v), want ca_crt error", telemetryCfg, cfg, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.UserAuth.Any() {
				t.Fatalf("UDS-only authentication = %v, want existing empty-CA behavior", cfg.UserAuth)
			}
		})
	}
}

func TestNoTLSFileRPCAuthentication(t *testing.T) {
	for _, mode := range []string{"cert", "password", "jwt", "cert,password", "cert,jwt", "native-default", "none", "tls-no-ca", "uds-only", "uds-only-default-tls"} {
		t.Run(mode, func(t *testing.T) {
			if os.Getenv("SONIC_GNMI_NOTLS_RPC_TEST") != mode {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				// Under the declared Trixie loader, argv[0] preserves the test launcher.
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNoTLSFileRPCAuthentication/"+mode+"$", "-test.v", "-logtostderr")
				cmd.Env = append(os.Environ(), "SONIC_GNMI_NOTLS_RPC_TEST="+mode)
				output, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("isolated RPC test failed: %v\n%s", err, output)
				}
				if mode == "cert" && !strings.Contains(string(output), "Keeping cert mode enabled") {
					t.Fatalf("missing certificate-only noTLS warning:\n%s", output)
				}
				t.Logf("%s", output)
				return
			}
			extraArgs := []string{"-client_auth", mode}
			socket := filepath.Join(t.TempDir(), "gnmi.sock")
			udsOnly := mode == "uds-only" || mode == "uds-only-default-tls"
			switch mode {
			case "native-default":
				extraArgs = []string{"-gnmi_native_write=true"}
			case "tls-no-ca":
				extraArgs = []string{"-noTLS=false", "-insecure", "-allow_no_client_auth", "-client_auth", "cert"}
			case "uds-only", "uds-only-default-tls":
				extraArgs = []string{"-port", "0", "-unix_socket", socket, "-client_auth", "cert"}
				if mode == "uds-only-default-tls" {
					extraArgs = append(extraArgs, "-insecure")
				}
			}
			if mode != "uds-only-default-tls" {
				extraArgs = append([]string{"-noTLS"}, extraArgs...)
			}
			telemetryCfg, cfg, err := setupAuthenticationTest(t, extraArgs...)
			if mode == "tls-no-ca" {
				if err == nil || !strings.Contains(err.Error(), "ca_crt") || telemetryCfg != nil || cfg != nil {
					t.Fatalf("TLS certificate-only configuration without CA returned (%v, %v, %v), want ca_crt error", telemetryCfg, cfg, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg.EnableTranslibWrite = mode != "native-default"
			cfg.EnableNativeWrite = true
			if !udsOnly {
				cfg.Port = 0 // Let the real server allocate an isolated TCP port.
			}

			patches := gomonkey.ApplyFunc(interceptors.NewServerChain, func() (*interceptors.ServerChain, error) {
				return &interceptors.ServerChain{}, nil
			})
			t.Cleanup(patches.Reset)
			// -insecure generates a 4096-bit RSA key, which can outlast the listener wait
			// below under -race and coverage on a loaded CI agent.
			var certGenerated atomic.Bool
			fastCert := newFastTestCert(t)
			patches.ApplyFunc(testcert.NewCert, func() (tls.Certificate, error) {
				certGenerated.Store(true)
				return fastCert, nil
			})
			db := miniredis.RunT(t)
			var dbClients []*redis.Client
			var dbMu sync.Mutex
			t.Cleanup(func() {
				for _, client := range dbClients {
					if err := client.Close(); err != nil && !errors.Is(err, redis.ErrClosed) {
						t.Error(err)
					}
				}
			})
			patches.ApplyFunc(common_utils.GetRedisDBClient, func() (*redis.Client, error) {
				client := redis.NewClient(&redis.Options{Addr: db.Addr()})
				dbMu.Lock()
				dbClients = append(dbClients, client)
				dbMu.Unlock()
				return client, nil
			})
			patches.ApplyMethod(reflect.TypeOf(&interceptors.ServerChain{}), "GetServerOptions",
				func(*interceptors.ServerChain) []grpc.ServerOption { return nil })
			patches.ApplyFunc(gnmi.UserPwAuth, func(username, password string) (bool, error) {
				if (username == "fixture" || username == "denied" || username == "unprivileged") && password == "fixture-password" {
					return true, nil
				}
				return false, errors.New("invalid fixture credentials")
			})
			patches.ApplyFunc(user.Lookup, func(username string) (*user.User, error) {
				if username != "fixture" && username != "denied" && username != "unprivileged" {
					return nil, errors.New("unknown fixture user")
				}
				return &user.User{Username: username}, nil
			})
			patches.ApplyFunc(gnmi.GetUserRoles, func(usr *user.User) ([]string, error) {
				if usr.Username == "denied" {
					return []string{"gnoi_noaccess"}, nil
				}
				if usr.Username == "unprivileged" {
					return []string{"sonic_linux"}, nil
				}
				return []string{"gnoi_readonly"}, nil
			})
			ready := make(chan string, 1)
			patches.ApplyMethod(reflect.TypeOf(&gnmi.Server{}), "Address", func(*gnmi.Server) string {
				address := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
				if udsOnly {
					address = "unix:" + socket
				}
				select {
				case ready <- address:
				default:
				}
				return address
			})
			stop := make(chan ServerControlValue, 1)
			signalStop := make(chan bool, 1)
			var wg sync.WaitGroup
			wg.Add(1)
			go startGNMIServer(telemetryCfg, cfg, stop, signalStop, &wg)
			t.Cleanup(func() {
				stop <- ServerStop
				done := make(chan struct{})
				go func() { wg.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("server did not stop")
				}
			})
			var address string
			select {
			case address = <-ready:
			case <-time.After(10 * time.Second):
				t.Fatal("server did not create a listener")
			}
			if mode == "uds-only-default-tls" && !certGenerated.Load() {
				t.Fatal("default TLS server did not generate its -insecure certificate")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := grpc.DialContext(ctx, address, grpc.WithBlock(),
				grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			client := gnoi_file_pb.NewFileClient(conn)
			check := func(ctx context.Context, code codes.Code) {
				t.Helper()
				_, err := client.Stat(ctx, &gnoi_file_pb.StatRequest{})
				if status.Code(err) != code {
					t.Fatalf("Stat returned %v, want %v", err, code)
				}
				stream, err := client.Get(ctx, &gnoi_file_pb.GetRequest{})
				if err == nil {
					_, err = stream.Recv()
				}
				if status.Code(err) != code {
					t.Fatalf("Get returned %v, want %v", err, code)
				}
			}

			if mode == "cert" {
				check(ctx, codes.Unauthenticated)
				check(metadata.NewOutgoingContext(ctx, metadata.Pairs("username", "fixture", "password", "fixture-password")), codes.Unauthenticated)
				_, err := gnmi_pb.NewGNMIClient(conn).Capabilities(ctx, &gnmi_pb.CapabilityRequest{})
				if status.Code(err) != codes.Unauthenticated {
					t.Fatalf("Capabilities returned %v, want Unauthenticated", err)
				}
				return
			}
			if udsOnly {
				check(ctx, codes.InvalidArgument)
				return
			}
			if mode == "none" {
				check(ctx, codes.Unauthenticated)
				return
			}
			check(ctx, codes.Unauthenticated)
			if mode == "password" || mode == "cert,password" || mode == "native-default" {
				check(metadata.NewOutgoingContext(ctx, metadata.Pairs("username", "fixture", "password", "wrong")), codes.Unauthenticated)
				check(metadata.NewOutgoingContext(ctx, metadata.Pairs("username", "fixture", "password", "fixture-password")), codes.InvalidArgument)
				check(metadata.NewOutgoingContext(ctx, metadata.Pairs("username", "denied", "password", "fixture-password")), codes.PermissionDenied)
				check(metadata.NewOutgoingContext(ctx, metadata.Pairs("username", "unprivileged", "password", "fixture-password")), codes.PermissionDenied)
				if mode != "native-default" {
					return
				}
			}
			authClient := spb_jwt.NewSonicJwtServiceClient(conn)
			token, err := authClient.Authenticate(ctx, &spb_jwt.AuthenticateRequest{Username: "fixture", Password: "fixture-password"})
			if err != nil {
				t.Fatal(err)
			}
			check(metadata.NewOutgoingContext(ctx, metadata.Pairs("access_token", "invalid")), codes.Unauthenticated)
			check(metadata.NewOutgoingContext(ctx, metadata.Pairs("access_token", token.Token.AccessToken)), codes.InvalidArgument)
			for _, username := range []string{"denied", "unprivileged"} {
				token, err := authClient.Authenticate(ctx, &spb_jwt.AuthenticateRequest{Username: username, Password: "fixture-password"})
				if err != nil {
					t.Fatal(err)
				}
				check(metadata.NewOutgoingContext(ctx, metadata.Pairs("access_token", token.Token.AccessToken)), codes.PermissionDenied)
			}
			claims := &gnmi.Claims{Username: "fixture", StandardClaims: jwt.StandardClaims{ExpiresAt: time.Now().Add(time.Hour).Unix()}}
			forged, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(make([]byte, 16))
			if err != nil {
				t.Fatal(err)
			}
			check(metadata.NewOutgoingContext(ctx, metadata.Pairs("access_token", forged)), codes.Unauthenticated)
		})
	}
}

func TestConfigDBPathzFlag(t *testing.T) {
	base := []string{"-server_crt", "s.crt", "-server_key", "s.key", "-ca_crt", "ca.pem", "-config_db_pathz"}
	_, cfg, err := setupAuthenticationTest(t, base...)
	if err != nil || !cfg.ConfigDBPathz {
		t.Fatalf("valid TLS-only configuration: ConfigDBPathz=%v, err=%v", cfg != nil && cfg.ConfigDBPathz, err)
	}
	_, cfg, err = setupAuthenticationTest(t, base[:len(base)-1]...)
	if err != nil || cfg.ConfigDBPathz {
		t.Fatalf("ConfigDBPathz must default to disabled: %v", err)
	}
	for name, extra := range map[string][]string{
		"insecure":             {"-insecure"},
		"no TLS":               {"-noTLS"},
		"optional client cert": {"-allow_no_client_auth"},
		"unix socket":          {"-unix_socket", "/tmp/gnmi-pathz.sock"},
		"no TCP port":          {"-port", "0"},
		"missing CA":           {"-ca_crt", ""},
	} {
		t.Run(name, func(t *testing.T) {
			telemetryCfg, cfg, err := setupAuthenticationTest(t, append(append([]string(nil), base...), extra...)...)
			if err == nil || telemetryCfg != nil || cfg != nil {
				t.Fatalf("unsafe configuration accepted: %v, %v, %v", telemetryCfg, cfg, err)
			}
		})
	}
}
