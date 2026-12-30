package gnmi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	pathutil "github.com/Azure/sonic-mgmt-common/translib/path"
	log "github.com/golang/glog"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	pathz "github.com/openconfig/gnsi/pathz"
	"github.com/redis/go-redis/v9"
	"github.com/sonic-net/sonic-gnmi/internal/localredis"
	"github.com/sonic-net/sonic-gnmi/pathz_authorizer"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type pathAccess func(context.Context, *gnmipb.Path, []*gnmipb.Path, pathz.Mode) error

// Read both tables in one local Redis operation. This intentionally favors
// consistency over throughput for the lab prototype.
var pathzSnapshot = redis.NewScript(`
local function read(prefix)
    local rows = {}
    local keys = redis.call('KEYS', prefix .. '*')
    if #keys > 256 then
        error('too many Pathz configuration entries')
    end
    for _, key in ipairs(keys) do
        local fields = redis.call('HGETALL', key)
        local row = {}
        for i = 1, #fields, 2 do
            row[fields[i]] = fields[i + 1]
        end
        rows[string.sub(key, #prefix + 1)] = row
    end
    return rows
end
local rules = read(ARGV[1])
return cjson.encode({rules = rules, principals = next(rules) and read(ARGV[2]) or {}})
`)

type configPathz struct {
	client    *redis.Client
	separator string
}

func newConfigPathz() (*configPathz, error) {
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
	return &configPathz{redis.NewClient(opts), separator}, nil
}

func (cfg *configPathz) load(ctx context.Context) (*pathz_authorizer.ConfigPolicy, error) {
	data, err := pathzSnapshot.Run(ctx, cfg.client, nil, "GNMI_PATHZ_RULE"+cfg.separator, "GRPC_AUTHZ_PRINCIPAL"+cfg.separator).Text()
	if err != nil {
		return nil, err
	}
	var snapshot struct {
		Rules      map[string]map[string]string
		Principals map[string]map[string]string
	}
	if err := json.Unmarshal([]byte(data), &snapshot); err != nil {
		return nil, err
	}
	principals := make(map[string][]string, len(snapshot.Principals))
	for name, row := range snapshot.Principals {
		if roles, ok := row["roles@"]; len(row) == 1 && ok {
			principals[name] = strings.Split(roles, ",")
		} else {
			return nil, fmt.Errorf("invalid Pathz principal row")
		}
	}
	return pathz_authorizer.CompileConfigPolicy(snapshot.Rules, principals, normalizePathzOpenConfig)
}

func normalizePathzOpenConfig(path *gnmipb.Path) error {
	if path.GetTarget() != "" || (path.GetOrigin() != "" && path.GetOrigin() != "openconfig") {
		return fmt.Errorf("the Pathz prototype supports only OpenConfig paths without a target")
	}
	if len(path.GetElem()) == 0 {
		return nil
	}
	for _, elem := range path.GetElem() {
		if strings.Count(elem.GetName(), ":") > 1 {
			return fmt.Errorf("invalid OpenConfig module prefix")
		}
	}
	if err := pathutil.NewPathValidator(&pathutil.AppendModulePrefix{}).Validate(path); err != nil {
		return err
	}
	// Translib accepts explicit module names at each element. Canonicalize
	// redundant qualifiers so all spellings match one policy path.
	module := ""
	for _, elem := range path.GetElem() {
		if next, name, ok := strings.Cut(elem.GetName(), ":"); ok {
			if next == module {
				elem.Name = name
			}
			module = next
		}
	}
	return nil
}

func (s *Server) checkPathAccess(ctx context.Context, prefix *gnmipb.Path, paths []*gnmipb.Path, mode pathz.Mode) error {
	if s.configPathz != nil {
		policy, err := s.configPathz.load(ctx)
		if err != nil {
			log.Warningf("CONFIG_DB Pathz policy unavailable: %v", err)
			return status.Error(codes.Unavailable, "Path authorization policy unavailable")
		}
		var cn string
		if pr, ok := peer.FromContext(ctx); ok {
			if info, ok := pr.AuthInfo.(credentials.TLSInfo); ok {
				cn = pathz_authorizer.VerifiedCommonName(info.State)
			}
		}
		if !policy.Permits(cn, prefix, paths, mode) {
			return status.Error(codes.PermissionDenied, "Request denied by path authorization")
		}
	} else if s.config.PathzPolicy {
		user, err := getUsername(ctx)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			paths = []*gnmipb.Path{nil}
		}
		for _, path := range paths {
			result, err := s.gnsiPathz.pathzProcessor.AuthorizeWithPrefix(user, prefix, path, mode)
			if err != nil || result == nil || result.Action != pathz.Action_ACTION_PERMIT {
				return status.Error(codes.PermissionDenied, "Request denied by path authorization")
			}
		}
	}
	return nil
}
