package gnmi

import (
	"context"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"github.com/redis/go-redis/v9"
	"github.com/sonic-net/sonic-gnmi/internal/configpathz"
	"github.com/sonic-net/sonic-gnmi/internal/configpathz/openconfig"
	"github.com/sonic-net/sonic-gnmi/internal/localredis"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
)

func newConfigPathz() (*configpathz.Authorizer, error) {
	const db = "CONFIG_DB"
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		return nil, err
	}
	socket, err := sdcfg.GetDbSock(db, ns)
	if err != nil {
		return nil, err
	}
	dbID, err := sdcfg.GetDbId(db, ns)
	if err != nil {
		return nil, err
	}
	separator, err := sdcfg.GetDbSeparator(db, ns)
	if err != nil {
		return nil, err
	}
	opts, err := localredis.Options(socket, dbID)
	if err != nil {
		return nil, err
	}
	return configpathz.NewAuthorizer(configpathz.NewRedisSource(redis.NewClient(opts), separator), openconfig.Normalize), nil
}

func (s *Server) checkPathAccess(ctx context.Context, prefix *gnmipb.Path, paths []*gnmipb.Path, mode pathz.Mode) error {
	if s.configPathz == nil {
		return nil
	}
	return s.configPathz.Check(ctx, prefix, paths, mode)
}
