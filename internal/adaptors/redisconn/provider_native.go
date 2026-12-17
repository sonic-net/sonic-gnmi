//go:build !pure

package redisconn

import (
	"github.com/Azure/sonic-mgmt-common/redisconn"
	"github.com/redis/go-redis/v9"
)

// Apply installs the connection dialer for the selected build provider.
func Apply(options *redis.Options) {
	redisconn.ConfigureUnixAuth(options)
}
