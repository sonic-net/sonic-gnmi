//go:build pure

package redisconn

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestPureDialerRejectsUnixBeforeCallingExistingDialer(t *testing.T) {
	called := false
	options := &redis.Options{
		Network: "unix",
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			called = true
			return nil, nil
		},
	}
	Apply(options)
	connection, err := options.Dialer(context.Background(), "unix", "unused")
	if connection != nil || !errors.Is(err, errNativeUnavailable) || called {
		t.Fatalf("pure dialer did not reject the Unix connection: conn=%v err=%v called=%v", connection, err, called)
	}
}

func TestPureProviderPreservesOtherDialers(t *testing.T) {
	tests := []struct {
		name      string
		network   string
		tlsConfig *tls.Config
	}{
		{name: "default network"},
		{name: "tcp", network: "tcp"},
		{name: "unix with TLS", network: "unix", tlsConfig: &tls.Config{MinVersion: tls.VersionTLS12}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options := &redis.Options{Network: test.network, TLSConfig: test.tlsConfig}
			Apply(options)
			if options.Dialer != nil {
				t.Fatal("pure provider replaced the default dialer")
			}

			dialerError := errors.New("custom dialer")
			options.Dialer = func(context.Context, string, string) (net.Conn, error) {
				return nil, dialerError
			}
			Apply(options)
			if options.Dialer == nil {
				t.Fatal("pure provider removed the custom dialer")
			}
			_, err := options.Dialer(context.Background(), test.network, "unused")
			if !errors.Is(err, dialerError) {
				t.Fatalf("custom dialer returned %v, want %v", err, dialerError)
			}
		})
	}
}

func TestPureDialerPreservesContextCancellation(t *testing.T) {
	options := &redis.Options{Network: "unix"}
	Apply(options)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	connection, err := options.Dialer(ctx, "unix", "unused")
	if connection != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled dial: conn=%v err=%v", connection, err)
	}
}
