package gnmi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	pb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/redis/go-redis/v9"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

type pathzTestCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newPathzTestCA(t *testing.T, name string) *pathzTestCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &pathzTestCA{cert, key, pool}
}

func (ca *pathzTestCA) issue(t *testing.T, cn string, usage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

const (
	pathzCNRestricted = "pathz-test-restricted"
	pathzCNBystander  = "pathz-test-bystander"
	pathzSeedA        = "PATHZ_TEST|allowed"
	pathzSeedWild     = "PATHZ_WILD|a|ok"
)

type pathzMTLSEnv struct {
	t    *testing.T
	ca   *pathzTestCA
	port int64
	db   *redis.Client
}

func newPathzMTLSEnv(t *testing.T, reauthInterval time.Duration) *pathzMTLSEnv {
	t.Helper()
	saved := subscribeReauthInterval
	subscribeReauthInterval = reauthInterval
	t.Cleanup(func() { subscribeReauthInterval = saved })
	ctx := context.Background()
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatal(err)
	}
	db := getConfigDbClient(t, ns)
	t.Cleanup(func() { db.Close() })
	if n, err := db.Keys(ctx, "GNMI_PATHZ_RULE|*").Result(); err != nil || len(n) != 0 {
		t.Fatalf("GNMI_PATHZ_RULE must start empty: %v, %v", n, err)
	}

	// Every CN passes the certificate-role check, so only the path rules decide.
	cleanup := []string{pathzSeedA, pathzSeedWild, "PATHZ_TEST|other"}
	for _, cn := range []string{pathzCNRestricted, pathzCNBystander} {
		key := "GNMI_CLIENT_CERT|" + cn
		if err := db.HSet(ctx, key, "role@", "gnmi_readwrite,gnmi_config_db_readwrite").Err(); err != nil {
			t.Fatal(err)
		}
		cleanup = append(cleanup, key)
	}
	for _, key := range []string{pathzSeedA, "PATHZ_TEST|other", pathzSeedWild} {
		if err := db.HSet(ctx, key, "f", "v", "secret", "s").Err(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		keys, _ := db.Keys(ctx, "GNMI_PATHZ_RULE|*").Result()
		db.Del(ctx, append(cleanup, keys...)...)
	})

	ca := newPathzTestCA(t, "Pathz Test CA")
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{ca.issue(t, "127.0.0.1", x509.ExtKeyUsageServerAuth)},
		ClientCAs:    ca.pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	}))}
	srv, err := NewServer(&Config{
		Port:                0,
		BindAddress:         "127.0.0.1",
		EnableTranslibWrite: true,
		EnableNativeWrite:   true,
		UserAuth:            AuthTypes{"cert": true},
		ConfigTableName:     "GNMI_CLIENT_CERT",
		ConfigDBPathz:       true,
		ImgDir:              "/tmp",
	}, tlsOpts, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go srv.Serve()
	t.Cleanup(srv.Stop)
	return &pathzMTLSEnv{t, ca, srv.Port(), db}
}

func (e *pathzMTLSEnv) client(ca *pathzTestCA, cn string) pb.GNMIClient {
	e.t.Helper()
	cfg := &tls.Config{RootCAs: e.ca.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
	if cn != "" {
		cfg.Certificates = []tls.Certificate{ca.issue(e.t, cn, x509.ExtKeyUsageClientAuth)}
	}
	conn, err := grpc.Dial(fmt.Sprintf("127.0.0.1:%d", e.port), grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { conn.Close() })
	return pb.NewGNMIClient(conn)
}

func (e *pathzMTLSEnv) rules(rows map[string][]string) {
	e.t.Helper()
	ctx := context.Background()
	old, err := e.db.Keys(ctx, "GNMI_PATHZ_RULE|*").Result()
	if err != nil {
		e.t.Fatal(err)
	}
	_, err = e.db.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		if len(old) != 0 {
			tx.Del(ctx, old...)
		}
		for name, row := range rows {
			tx.HSet(ctx, "GNMI_PATHZ_RULE|"+name, "principal", pathzCNRestricted, "origin", "sonic-db", "target", "CONFIG_DB",
				"path", row[0], "mode", row[1], "action", row[2])
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func pathzDBPath(names ...string) *pb.Path {
	p := &pb.Path{}
	for _, n := range names {
		p.Elem = append(p.Elem, &pb.PathElem{Name: n})
	}
	return p
}

// Legacy requests name the database in the prefix target; native requests
// use origin "sonic-db" and put database and instance in the path. Only
// native requests can be permitted.
type pathzForm struct {
	name   string
	prefix *pb.Path
	path   func(names ...string) *pb.Path
}

var (
	pathzTarget = pathzForm{"target", &pb.Path{Target: "CONFIG_DB"}, pathzDBPath}
	pathzOrigin = pathzForm{"origin", &pb.Path{Origin: "sonic-db"}, func(names ...string) *pb.Path {
		return pathzDBPath(append([]string{"CONFIG_DB", "localhost"}, names...)...)
	}}
)

const pathzDeadline = 5 * time.Second

func (f pathzForm) get(c pb.GNMIClient, names ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), pathzDeadline)
	defer cancel()
	_, err := c.Get(ctx, &pb.GetRequest{Prefix: f.prefix, Path: []*pb.Path{f.path(names...)}, Encoding: pb.Encoding_JSON_IETF})
	return err
}

func (f pathzForm) del(c pb.GNMIClient, names ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), pathzDeadline)
	defer cancel()
	_, err := c.Set(ctx, &pb.SetRequest{Prefix: f.prefix, Delete: []*pb.Path{f.path(names...)}})
	return err
}

func pathzSubscribeRequest(prefix *pb.Path, mode pb.SubscriptionList_Mode, path *pb.Path) *pb.SubscribeRequest {
	sub := &pb.Subscription{Path: path}
	if mode == pb.SubscriptionList_STREAM {
		sub.Mode, sub.SampleInterval = pb.SubscriptionMode_SAMPLE, uint64(20*time.Second)
	}
	return &pb.SubscribeRequest{Request: &pb.SubscribeRequest_Subscribe{Subscribe: &pb.SubscriptionList{
		Prefix: prefix, Mode: mode, Encoding: pb.Encoding_JSON_IETF, Subscription: []*pb.Subscription{sub},
	}}}
}

func (f pathzForm) subscribeOnce(c pb.GNMIClient, names ...string) error {
	return pathzSubscribe(c, f.prefix, pb.SubscriptionList_ONCE, f.path(names...))
}

func pathzSubscribe(c pb.GNMIClient, prefix *pb.Path, mode pb.SubscriptionList_Mode, path *pb.Path) error {
	ctx, cancel := context.WithTimeout(context.Background(), pathzDeadline)
	defer cancel()
	stream, err := c.Subscribe(ctx)
	if err != nil {
		return err
	}
	if err := stream.Send(pathzSubscribeRequest(prefix, mode, path)); err != nil {
		return err
	}
	for {
		if _, err := stream.Recv(); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func pathzGet(c pb.GNMIClient, prefix *pb.Path, path *pb.Path) error {
	ctx, cancel := context.WithTimeout(context.Background(), pathzDeadline)
	defer cancel()
	_, err := c.Get(ctx, &pb.GetRequest{Prefix: prefix, Path: []*pb.Path{path}, Encoding: pb.Encoding_JSON_IETF})
	return err
}

// A permitted request may still fail later, for example on a missing key, but
// never with these codes.
func pathzRejected(err error) bool {
	code := status.Code(err)
	return code == codes.PermissionDenied || code == codes.Unavailable || code == codes.Unauthenticated
}

func pathzExpect(t *testing.T, name string, err error, denied bool) {
	t.Helper()
	switch {
	case denied && status.Code(err) != codes.PermissionDenied:
		t.Errorf("%s: %v, want PermissionDenied", name, err)
	case !denied && pathzRejected(err):
		t.Errorf("%s: %v, want a request that passes the path rules", name, err)
	}
}

func TestConfigPathzMTLSSonicDBPaths(t *testing.T) {
	e := newPathzMTLSEnv(t, time.Hour)
	restricted := e.client(e.ca, pathzCNRestricted)
	bystander := e.client(e.ca, pathzCNBystander)

	f := pathzOrigin
	pathzExpect(t, "empty table", f.get(restricted, "PATHZ_TEST", "other"), false)

	e.rules(map[string][]string{
		"read":        {"/PATHZ_TEST[key=allowed]", "READ", "PERMIT"},
		"write":       {"/PATHZ_TEST[key=allowed]", "WRITE", "PERMIT"},
		"deny-secret": {"/PATHZ_TEST[key=allowed]/secret", "READ", "DENY"},
		"wildcard":    {"/PATHZ_WILD[key=*|ok]", "READ", "PERMIT"},
	})
	if err := f.get(restricted, "PATHZ_TEST", "allowed"); status.Code(err) != codes.PermissionDenied {
		// The key is an ancestor of a DENY rule, so it is denied as a whole.
		t.Errorf("ancestor of DENY: %v, want PermissionDenied", err)
	}
	pathzExpect(t, "prefix coverage", f.get(restricted, "PATHZ_TEST", "allowed", "f"), false)
	pathzExpect(t, "DENY wins over covering PERMIT", f.get(restricted, "PATHZ_TEST", "allowed", "secret"), true)
	pathzExpect(t, "other key", f.get(restricted, "PATHZ_TEST", "other"), true)
	pathzExpect(t, "missing key is not an oracle", f.get(restricted, "PATHZ_TEST", "missing"), true)
	pathzExpect(t, "table", f.get(restricted, "PATHZ_TEST"), true)
	pathzExpect(t, "request wildcard", f.get(restricted, "PATHZ_TEST", "*"), true)
	pathzExpect(t, "wildcard rule", f.get(restricted, "PATHZ_WILD", "a", "ok"), false)
	pathzExpect(t, "wildcard rule other tail", f.get(restricted, "PATHZ_WILD", "a", "no"), true)
	pathzExpect(t, "Subscribe allowed", f.subscribeOnce(restricted, "PATHZ_TEST", "allowed", "f"), false)
	pathzExpect(t, "Subscribe denied", f.subscribeOnce(restricted, "PATHZ_TEST", "other"), true)
	pathzExpect(t, "Set allowed", f.del(restricted, "PATHZ_TEST", "allowed", "f"), false)
	pathzExpect(t, "Set denied", f.del(restricted, "PATHZ_TEST", "other"), true)
	pathzExpect(t, "Set needs WRITE rule", f.del(restricted, "PATHZ_WILD", "a", "ok"), true)
	pathzExpect(t, "client without rules", f.get(bystander, "PATHZ_TEST", "other"), false)

	// Union replace paths are not checked, so rule clients cannot use it; master
	// accepts it, and clients without rules keep that.
	union := []*pb.Update{{
		Path: pathzOrigin.path("PATHZ_TEST", "allowed", "f"),
		Val:  &pb.TypedValue{Value: &pb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`"x"`)}},
	}}
	for name, c := range map[string]pb.GNMIClient{"restricted": restricted, "bystander": bystander} {
		ctx, cancel := context.WithTimeout(context.Background(), pathzDeadline)
		_, err := c.Set(ctx, &pb.SetRequest{Prefix: pathzOrigin.prefix, UnionReplace: union,
			Delete: []*pb.Path{pathzOrigin.path("PATHZ_TEST", "allowed", "f")}})
		cancel()
		rejected := status.Code(err) == codes.Unimplemented && strings.Contains(err.Error(), "path authorization")
		if rejected != (name == "restricted") {
			t.Errorf("union_replace %s: %v, rejected=%v", name, err, rejected)
		}
	}
}

// The native writer applies a patch through the host service over D-Bus,
// which the test environment does not have. Reaching that dial proves the Set
// was routed to the native writer; that the write lands needs a lab run.
func TestConfigPathzMTLSSetReachesNativeWriter(t *testing.T) {
	e := newPathzMTLSEnv(t, time.Hour)
	restricted := e.client(e.ca, pathzCNRestricted)
	e.rules(map[string][]string{"w": {"/PATHZ_TEST[key=allowed]/f", "WRITE", "PERMIT"}})
	origin := pathzOrigin
	pathzExpect(t, "Set other field", origin.del(restricted, "PATHZ_TEST", "allowed", "secret"), true)
	err := origin.del(restricted, "PATHZ_TEST", "allowed", "f")
	if pathzRejected(err) || !strings.Contains(err.Error(), "dbus") {
		t.Errorf("permitted Set: %v, want the native writer's D-Bus error", err)
	}
}

func TestConfigPathzMTLSAmbiguousShapesDenied(t *testing.T) {
	e := newPathzMTLSEnv(t, time.Hour)
	restricted := e.client(e.ca, pathzCNRestricted)
	e.rules(map[string][]string{
		"read":  {"/PATHZ_TEST", "READ", "PERMIT"},
		"write": {"/PATHZ_TEST", "WRITE", "PERMIT"},
		"deny":  {"/PATHZ_TEST[key=allowed]/f", "READ", "DENY"},
	})
	origin := pathzOrigin
	pathzExpect(t, "plain", origin.get(restricted, "PATHZ_TEST", "other", "f"), false)
	pathzExpect(t, "leaf-list spelling of a denied field", origin.get(restricted, "PATHZ_TEST", "allowed", "f@"), true)
	pathzExpect(t, "slash", origin.del(restricted, "PATHZ_TEST", "other", "f/x"), true)
	pathzExpect(t, "tilde", origin.del(restricted, "PATHZ_TEST", "allowed~1f"), true)
	keyed := &pb.Path{Elem: []*pb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"},
		{Name: "PATHZ_TEST", Key: map[string]string{"key": "other"}}}}
	pathzExpect(t, "key attribute", pathzGet(restricted, origin.prefix, keyed), true)
	pathzExpect(t, "other instance", pathzGet(restricted, origin.prefix, pathzDBPath("CONFIG_DB", "asic0", "PATHZ_TEST", "other")), true)
	pathzExpect(t, "namespace target", pathzGet(restricted, &pb.Path{Target: "CONFIG_DB/asic0"}, pathzDBPath("PATHZ_TEST", "other")), true)
}

func TestConfigPathzMTLSTargetLayoutDenied(t *testing.T) {
	e := newPathzMTLSEnv(t, time.Hour)
	restricted := e.client(e.ca, pathzCNRestricted)
	bystander := e.client(e.ca, pathzCNBystander)
	e.rules(map[string][]string{"read": {"/", "READ", "PERMIT"}, "write": {"/", "WRITE", "PERMIT"}})
	f := pathzTarget
	pathzExpect(t, "Get", f.get(restricted, "PATHZ_TEST", "allowed", "f"), true)
	pathzExpect(t, "Set", f.del(restricted, "PATHZ_TEST", "allowed", "f"), true)
	pathzExpect(t, "Subscribe", f.subscribeOnce(restricted, "PATHZ_TEST", "allowed", "f"), true)
	// The backends read only the prefix target, so a target on the path must
	// not pass the rules either.
	withTarget := func(target string) *pb.Path {
		p := pathzOrigin.path("PATHZ_TEST", "allowed", "f")
		p.Target = target
		return p
	}
	plain := pathzOrigin.path("PATHZ_TEST", "allowed", "f")
	cases := map[string]struct{ prefix, path *pb.Path }{}
	for _, target := range []string{"CONFIG_DB", "SHOW", "OPERATIONAL", "EVENTS", "NOPE", "CONFIG_DB/asic0"} {
		cases["prefix target "+target] = struct{ prefix, path *pb.Path }{&pb.Path{Origin: "sonic-db", Target: target}, plain}
		cases["path target "+target] = struct{ prefix, path *pb.Path }{pathzOrigin.prefix, withTarget(target)}
		cases["prefix and path target "+target] = struct{ prefix, path *pb.Path }{&pb.Path{Origin: "sonic-db", Target: target}, withTarget(target)}
	}
	for name, tc := range cases {
		pathzExpect(t, name+" Get", pathzGet(restricted, tc.prefix, tc.path), true)
		ctx, cancel := context.WithTimeout(context.Background(), pathzDeadline)
		_, err := restricted.Set(ctx, &pb.SetRequest{Prefix: tc.prefix, Delete: []*pb.Path{tc.path}})
		cancel()
		pathzExpect(t, name+" Set", err, true)
		for mode, modeName := range map[pb.SubscriptionList_Mode]string{
			pb.SubscriptionList_ONCE: "ONCE", pb.SubscriptionList_STREAM: "STREAM", pb.SubscriptionList_POLL: "POLL",
		} {
			pathzExpect(t, name+" Subscribe "+modeName, pathzSubscribe(restricted, tc.prefix, mode, tc.path), true)
		}
	}
	pathzExpect(t, "client without rules", f.get(bystander, "PATHZ_TEST", "allowed", "f"), false)
}

func TestConfigPathzMTLSOtherTargetsDenied(t *testing.T) {
	e := newPathzMTLSEnv(t, time.Hour)
	restricted := e.client(e.ca, pathzCNRestricted)
	bystander := e.client(e.ca, pathzCNBystander)
	e.rules(map[string][]string{"all": {"/", "READ", "PERMIT"}, "all-write": {"/", "WRITE", "PERMIT"}})

	ifaces := &pb.Path{Elem: []*pb.PathElem{
		{Name: "openconfig-interfaces:interfaces"},
		{Name: "interface", Key: map[string]string{"name": "Ethernet0"}},
	}}
	for name, tc := range map[string]struct {
		prefix *pb.Path
		path   *pb.Path
	}{
		"OpenConfig no origin":     {nil, ifaces},
		"OpenConfig with origin":   {&pb.Path{Origin: "openconfig"}, ifaces},
		"COUNTERS_DB virtual":      {&pb.Path{Target: "COUNTERS_DB"}, pathzDBPath("COUNTERS", "Ethernet*")},
		"COUNTERS_DB virtual rate": {&pb.Path{Target: "COUNTERS_DB"}, pathzDBPath("RATES", "Ethernet*")},
		"OTHERS":                   {&pb.Path{Target: "OTHERS"}, pathzDBPath("proc", "uptime")},
		"SHOW":                     {&pb.Path{Target: "SHOW"}, pathzDBPath("version")},
		"OPERATIONAL":              {&pb.Path{Target: "OPERATIONAL"}, pathzDBPath("x")},
		"unknown target":           {&pb.Path{Target: "NOPE"}, pathzDBPath("x")},
		"OTHERS with origin":       {&pb.Path{Origin: "sonic-db", Target: "OTHERS"}, pathzOrigin.path("PATHZ_TEST", "allowed")},
		"SHOW with origin":         {&pb.Path{Origin: "sonic-db", Target: "SHOW"}, pathzOrigin.path("PATHZ_TEST", "allowed")},
		"OPERATIONAL with origin":  {&pb.Path{Origin: "sonic-db", Target: "OPERATIONAL"}, pathzOrigin.path("PATHZ_TEST", "allowed")},
		"EVENTS with origin":       {&pb.Path{Origin: "sonic-db", Target: "EVENTS"}, pathzOrigin.path("PATHZ_TEST", "allowed")},
		"unknown with origin":      {&pb.Path{Origin: "sonic-db", Target: "NOPE"}, pathzOrigin.path("PATHZ_TEST", "allowed")},
		"namespace with origin":    {&pb.Path{Origin: "sonic-db", Target: "CONFIG_DB/asic0"}, pathzOrigin.path("PATHZ_TEST", "allowed")},
	} {
		pathzExpect(t, name+" restricted", pathzGet(restricted, tc.prefix, tc.path), true)
		if err := pathzGet(bystander, tc.prefix, tc.path); status.Code(err) == codes.PermissionDenied {
			t.Errorf("%s bystander: %v, want access unchanged", name, err)
		}
	}
	pathzExpect(t, "plain CONFIG_DB path with whole-database rule", pathzGet(restricted, pathzOrigin.prefix, pathzOrigin.path("PATHZ_TEST", "allowed")), false)
}

func TestConfigPathzMTLSLiveReload(t *testing.T) {
	e := newPathzMTLSEnv(t, time.Hour)
	restricted := e.client(e.ca, pathzCNRestricted)
	f := pathzOrigin
	row := []string{"/PATHZ_TEST[key=other]", "READ", "PERMIT"}

	e.rules(map[string][]string{"r": row})
	pathzExpect(t, "permit", f.get(restricted, "PATHZ_TEST", "other"), false)
	e.rules(map[string][]string{"r": {row[0], "READ", "DENY"}})
	pathzExpect(t, "changed to DENY", f.get(restricted, "PATHZ_TEST", "other"), true)
	e.rules(map[string][]string{"r": {"/PATHZ_TEST[key=allowed]", "READ", "PERMIT"}})
	pathzExpect(t, "rule moved", f.get(restricted, "PATHZ_TEST", "other"), true)
	e.rules(map[string][]string{"r": {row[0], "READ", "invalid"}})
	if err := f.get(restricted, "PATHZ_TEST", "other"); status.Code(err) != codes.Unavailable {
		t.Errorf("invalid rule: %v, want Unavailable", err)
	}
	e.rules(nil)
	pathzExpect(t, "rules removed", f.get(restricted, "PATHZ_TEST", "other"), false)
}

func TestConfigPathzMTLSRejectsUntrustedCertificates(t *testing.T) {
	e := newPathzMTLSEnv(t, time.Hour)
	e.rules(map[string][]string{"r": {"/", "READ", "PERMIT"}})
	otherCA := newPathzTestCA(t, "Other CA")
	for name, c := range map[string]pb.GNMIClient{
		"foreign CA":     e.client(otherCA, pathzCNRestricted),
		"no certificate": e.client(nil, ""),
	} {
		if err := pathzOrigin.get(c, "PATHZ_TEST", "allowed", "f"); status.Code(err) != codes.Unavailable {
			t.Errorf("%s: Get %v, want a failed handshake", name, err)
		}
	}
}

func TestConfigPathzMTLSSubscribeRevocation(t *testing.T) {
	f := pathzOrigin
	e := newPathzMTLSEnv(t, 300*time.Millisecond)
	restricted := e.client(e.ca, pathzCNRestricted)
	e.rules(map[string][]string{"r": {"/PATHZ_TEST[key=allowed]", "READ", "PERMIT"}})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := restricted.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(pathzSubscribeRequest(f.prefix, pb.SubscriptionList_STREAM, f.path("PATHZ_TEST", "allowed", "f"))); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("first stream response: %v", err)
	}
	e.rules(map[string][]string{"r": {"/PATHZ_TEST[key=allowed]", "READ", "DENY"}})
	for {
		if _, err := stream.Recv(); err != nil {
			if status.Code(err) != codes.PermissionDenied {
				t.Errorf("revoked stream ended with %v, want PermissionDenied", err)
			}
			return
		}
	}
}
