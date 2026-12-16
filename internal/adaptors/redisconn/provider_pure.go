//go:build pure

package redisconn

import (
	"context"
	"errors"
	"net"

	"github.com/redis/go-redis/v9"
)

var errNativeUnavailable = errors.New("native Redis connections are unavailable in pure builds")

// Apply rejects explicit Unix connections without TLS when the native
// authentication provider is unavailable.
func Apply(options *redis.Options) {
	if options.Network != "unix" || options.TLSConfig != nil {
		return
	}

	options.Dialer = func(ctx context.Context, _, _ string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errNativeUnavailable
	}
}
