package gnmi

import (
	"context"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"github.com/redis/go-redis/v9"
	"github.com/sonic-net/sonic-gnmi/internal/configpathz"
	"github.com/sonic-net/sonic-gnmi/internal/localredis"
	sdc "github.com/sonic-net/sonic-gnmi/sonic_data_client"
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
	matchers := map[string]configpathz.Matcher{configpathz.OriginSonicDB: configpathz.SonicDB{
		Separator: func(db string) (string, error) { return sdcfg.GetDbSeparator(db, ns) },
	}}
	return configpathz.NewAuthorizer(configpathz.NewRedisSource(redis.NewClient(opts), separator), matchers), nil
}

// pathzRequest accepts only the origin "sonic-db" layout. Requests naming a
// database as target, or not reaching MixedDbClient, get no origin and are
// denied.
func pathzRequest(prefix *gnmipb.Path, paths []*gnmipb.Path, mode pathz.Mode) configpathz.Request {
	req := configpathz.Request{Prefix: prefix, Paths: paths, Mode: mode}
	origin := prefix.GetOrigin()
	if origin == "" {
		var err error
		if origin, err = ParseOrigin(paths); err != nil {
			return req
		}
	}
	if _, isDB, _, _ := sdc.IsTargetDb(prefix.GetTarget()); !isDB && IsNativeOrigin(origin) {
		req.Origin = configpathz.OriginSonicDB
	}
	return req
}

// checkPathAccess reports whether rules govern the client and, if so, whether
// the request is allowed.
func (s *Server) checkPathAccess(ctx context.Context, prefix *gnmipb.Path, paths []*gnmipb.Path, mode pathz.Mode) (bool, error) {
	if s.configPathz == nil {
		return false, nil
	}
	return s.configPathz.Check(ctx, pathzRequest(prefix, paths, mode))
}

func (s *Server) bindSubscribePathCheck(ctx context.Context, prefix *gnmipb.Path, paths []*gnmipb.Path, mode pathz.Mode) func() error {
	return s.configPathz.Bind(ctx, pathzRequest(prefix, paths, mode))
}
