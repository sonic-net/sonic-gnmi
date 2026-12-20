package configpathz

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/redis/go-redis/v9"
)

const (
	ruleTable      = "GNMI_PATHZ_RULE"
	principalTable = "GRPC_AUTHZ_PRINCIPAL"
)

type Snapshot struct {
	Rules      map[string]map[string]string
	Principals map[string]map[string]string
}

type Source interface {
	Snapshot(ctx context.Context) (*Snapshot, error)
}

func Load(ctx context.Context, src Source, normalize func(*gnmipb.Path) error) (*Policy, error) {
	snapshot, err := src.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	principals := make(map[string][]string, len(snapshot.Principals))
	for name, row := range snapshot.Principals {
		roles, ok := row["roles@"]
		if !ok || len(row) != 1 {
			return nil, fmt.Errorf("invalid Pathz principal row")
		}
		principals[name] = strings.Split(roles, ",")
	}
	return Compile(snapshot.Rules, principals, normalize)
}

// Both tables are read in one Redis operation so a policy never mixes two
// versions of the configuration.
var snapshotScript = redis.NewScript(`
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

type RedisSource struct {
	client    *redis.Client
	separator string
}

func NewRedisSource(client *redis.Client, separator string) *RedisSource {
	return &RedisSource{client: client, separator: separator}
}

func (s *RedisSource) Snapshot(ctx context.Context) (*Snapshot, error) {
	data, err := snapshotScript.Run(ctx, s.client, nil, ruleTable+s.separator, principalTable+s.separator).Text()
	if err != nil {
		return nil, err
	}
	var raw struct {
		Rules      map[string]map[string]string
		Principals map[string]map[string]string
	}
	if err := json.Unmarshal([]byte(data), &raw); err != nil {
		return nil, err
	}
	return &Snapshot{Rules: raw.Rules, Principals: raw.Principals}, nil
}

func (s *RedisSource) Close() error {
	return s.client.Close()
}
