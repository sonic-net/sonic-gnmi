//go:build !pure

package redisconn_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/sonic-net/sonic-gnmi/internal/redisopts"
)

func TestNewPreservesSuppliedTLSWithDefaultDialer(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	config := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	options := redisopts.New(redis.Options{Addr: server.Listener.Addr().String(), TLSConfig: config})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client := redis.NewClient(options)
	defer client.Close()
	connection, err := client.Options().Dialer(ctx, "tcp", options.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	secured, ok := connection.(*tls.Conn)
	if !ok || !secured.ConnectionState().HandshakeComplete {
		t.Fatal("supplied TLS settings did not produce a verified TLS connection")
	}
	if options.TLSConfig != config || config.ServerName != "" || config.RootCAs != roots {
		t.Fatal("the caller's TLS settings changed")
	}
}

func TestNewDialsSelectedUnixSocket(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Second, -1} {
		t.Run(timeout.String(), func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "redis.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			options := redisopts.New(redis.Options{Network: "unix", Addr: socket, DialTimeout: timeout})
			client := redis.NewClient(options)
			defer client.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			connection, err := client.Options().Dialer(ctx, "unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			if connection.RemoteAddr().String() != socket {
				t.Fatalf("connected to %s, want %s", connection.RemoteAddr(), socket)
			}
		})
	}
}
