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

type pathzMTLSEnv struct {
	t    *testing.T
	ca   *pathzTestCA
	srv  *Server
	port int64
	db   *redis.Client
}

const (
	pathzCNAllowed    = "pathz-test-allowed"
	pathzCNDenied     = "pathz-test-denied"
	pathzCNBystander  = "pathz-test-bystander"
	pathzTestIface    = "Ethernet0"
	pathzTestRulePath = "/openconfig-interfaces:interfaces/interface[name=" + pathzTestIface + "]/config/description"
)

func newPathzMTLSEnv(t *testing.T, reauthInterval time.Duration) *pathzMTLSEnv {
	t.Helper()
	ctx := context.Background()
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatal(err)
	}
	db := getConfigDbClient(t, ns)
	t.Cleanup(func() { db.Close() })

	// Every CN passes the existing certificate-role check, so only the path
	// policy decides the outcome.
	cleanup := []string{}
	for _, cn := range []string{pathzCNAllowed, pathzCNDenied, pathzCNBystander} {
		key := "GNMI_CLIENT_CERT|" + cn
		if err := db.HSet(ctx, key, "role@", "gnmi_readwrite").Err(); err != nil {
			t.Fatal(err)
		}
		cleanup = append(cleanup, key, "GRPC_AUTHZ_PRINCIPAL|"+cn)
	}
	cleanup = append(cleanup, "GNMI_PATHZ_RULE|pathz-test-allowed-read", "GNMI_PATHZ_RULE|pathz-test-allowed-write",
		"GNMI_PATHZ_RULE|pathz-test-denied-read", "GNMI_PATHZ_RULE|pathz-test-denied-write",
		"GNMI_PATHZ_RULE|pathz-test-permit", "GNMI_PATHZ_RULE|pathz-test-deny")
	t.Cleanup(func() { db.Del(ctx, cleanup...) })
	if n, err := db.Keys(ctx, "GNMI_PATHZ_RULE|*").Result(); err != nil || len(n) != 0 {
		t.Fatalf("GNMI_PATHZ_RULE must start empty: %v, %v", n, err)
	}

	ca := newPathzTestCA(t, "Pathz Test CA")
	serverCert := ca.issue(t, "127.0.0.1", x509.ExtKeyUsageServerAuth)
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    ca.pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	}))}
	srv, err := NewServer(&Config{
		Port:                    0,
		BindAddress:             "127.0.0.1",
		EnableTranslibWrite:     true,
		UserAuth:                AuthTypes{"cert": true},
		ConfigTableName:         "GNMI_CLIENT_CERT",
		ConfigDBPathz:           true,
		SubscribeReauthInterval: reauthInterval,
		ImgDir:                  "/tmp",
	}, tlsOpts, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go srv.Serve()
	t.Cleanup(srv.Stop)
	return &pathzMTLSEnv{t, ca, srv, srv.Port(), db}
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

// A permitted request to the absent test interface may stall in translib; the
// deadline is enough, since only a policy denial matters here.
const pathzPermittedDeadline = 3 * time.Second

func pathzTestPath() *pb.Path {
	return &pb.Path{Elem: []*pb.PathElem{
		{Name: "openconfig-interfaces:interfaces"},
		{Name: "interface", Key: map[string]string{"name": pathzTestIface}},
		{Name: "config"}, {Name: "description"},
	}}
}

func (e *pathzMTLSEnv) get(c pb.GNMIClient) error {
	ctx, cancel := context.WithTimeout(context.Background(), pathzPermittedDeadline)
	defer cancel()
	_, err := c.Get(ctx, &pb.GetRequest{Path: []*pb.Path{pathzTestPath()}, Encoding: pb.Encoding_JSON_IETF})
	return err
}

func (e *pathzMTLSEnv) set(c pb.GNMIClient) error {
	ctx, cancel := context.WithTimeout(context.Background(), pathzPermittedDeadline)
	defer cancel()
	_, err := c.Set(ctx, &pb.SetRequest{Update: []*pb.Update{{
		Path: pathzTestPath(),
		Val:  &pb.TypedValue{Value: &pb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`"pathz-test"`)}},
	}}})
	return err
}

func (e *pathzMTLSEnv) subscribeOnce(c pb.GNMIClient) error {
	ctx, cancel := context.WithTimeout(context.Background(), pathzPermittedDeadline)
	defer cancel()
	stream, err := c.Subscribe(ctx)
	if err != nil {
		return err
	}
	req := &pb.SubscribeRequest{Request: &pb.SubscribeRequest_Subscribe{Subscribe: &pb.SubscriptionList{
		Mode:         pb.SubscriptionList_ONCE,
		Encoding:     pb.Encoding_JSON_IETF,
		Subscription: []*pb.Subscription{{Path: pathzTestPath()}},
	}}}
	if err := stream.Send(req); err != nil {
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

// A permitted request may still fail later, for example because the test
// interface does not exist, but never with these codes.
func pathzRejected(err error) bool {
	code := status.Code(err)
	return code == codes.PermissionDenied || code == codes.Unavailable || code == codes.Unauthenticated
}

func (e *pathzMTLSEnv) expect(name string, err error, denied bool) {
	e.t.Helper()
	switch {
	case denied && status.Code(err) != codes.PermissionDenied:
		e.t.Errorf("%s: %v, want PermissionDenied", name, err)
	case !denied && pathzRejected(err):
		e.t.Errorf("%s: %v, want a request that passes the path policy", name, err)
	}
}

func (e *pathzMTLSEnv) install(allowedRead, allowedWrite, deniedRead, deniedWrite string) {
	e.t.Helper()
	ctx := context.Background()
	rule := func(tx redis.Pipeliner, name, cn, mode, action string) {
		tx.HSet(ctx, "GNMI_PATHZ_RULE|"+name, "principal", cn, "path", pathzTestRulePath, "mode", mode, "action", action)
	}
	_, err := e.db.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.HSet(ctx, "GRPC_AUTHZ_PRINCIPAL|"+pathzCNAllowed, "roles@", "pathz-test")
		tx.HSet(ctx, "GRPC_AUTHZ_PRINCIPAL|"+pathzCNDenied, "roles@", "pathz-test")
		rule(tx, "pathz-test-allowed-read", pathzCNAllowed, "READ", allowedRead)
		rule(tx, "pathz-test-allowed-write", pathzCNAllowed, "WRITE", allowedWrite)
		rule(tx, "pathz-test-denied-read", pathzCNDenied, "READ", deniedRead)
		rule(tx, "pathz-test-denied-write", pathzCNDenied, "WRITE", deniedWrite)
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestConfigPathzMTLSEndToEnd(t *testing.T) {
	e := newPathzMTLSEnv(t, 300*time.Millisecond)
	allowed := e.client(e.ca, pathzCNAllowed)
	denied := e.client(e.ca, pathzCNDenied)
	bystander := e.client(e.ca, pathzCNBystander)

	all := func(phase string, c pb.GNMIClient, wantDenied bool) {
		t.Helper()
		e.expect(phase+" Get", e.get(c), wantDenied)
		e.expect(phase+" Set", e.set(c), wantDenied)
		e.expect(phase+" Subscribe", e.subscribeOnce(c), wantDenied)
	}

	all("empty table, denied CN", denied, false)

	e.install("PERMIT", "PERMIT", "DENY", "DENY")
	all("allowed CN", allowed, false)
	all("denied CN", denied, true)
	all("unenrolled CN", bystander, false)

	e.install("DENY", "DENY", "PERMIT", "DENY")
	all("revoked CN", allowed, true)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := allowed.Set(ctx, &pb.SetRequest{UnionReplace: []*pb.Update{{
		Path: pathzTestPath(),
		Val:  &pb.TypedValue{Value: &pb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`"x"`)}},
	}}})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("union_replace: %v, want Unimplemented", err)
	}
}

func TestConfigPathzMTLSTypedKeySpelling(t *testing.T) {
	e := newPathzMTLSEnv(t, 300*time.Millisecond)
	ctx := context.Background()
	const subinterface = "/openconfig-interfaces:interfaces/interface[name=" + pathzTestIface + "]/subinterfaces/subinterface[index=%s]/config/description"
	_, err := e.db.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.HSet(ctx, "GRPC_AUTHZ_PRINCIPAL|"+pathzCNDenied, "roles@", "pathz-test")
		tx.HSet(ctx, "GNMI_PATHZ_RULE|pathz-test-permit", "principal", pathzCNDenied, "path", "/openconfig-interfaces:interfaces", "mode", "READ", "action", "PERMIT")
		tx.HSet(ctx, "GNMI_PATHZ_RULE|pathz-test-deny", "principal", pathzCNDenied, "path", fmt.Sprintf(subinterface, "0"), "mode", "READ", "action", "DENY")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := e.client(e.ca, pathzCNDenied)
	get := func(index string) error {
		ctx, cancel := context.WithTimeout(context.Background(), pathzPermittedDeadline)
		defer cancel()
		path := &pb.Path{Elem: []*pb.PathElem{
			{Name: "openconfig-interfaces:interfaces"},
			{Name: "interface", Key: map[string]string{"name": pathzTestIface}},
			{Name: "subinterfaces"},
			{Name: "subinterface", Key: map[string]string{"index": index}},
			{Name: "config"}, {Name: "description"},
		}}
		_, err := c.Get(ctx, &pb.GetRequest{Path: []*pb.Path{path}, Encoding: pb.Encoding_JSON_IETF})
		return err
	}
	for _, index := range []string{"0", "00", "000"} {
		e.expect("index="+index, get(index), true)
	}
	e.expect("index=1", get("1"), false)
}

func TestConfigPathzMTLSIPKeySpelling(t *testing.T) {
	e := newPathzMTLSEnv(t, 300*time.Millisecond)
	ctx := context.Background()
	const address = "/openconfig-interfaces:interfaces/interface[name=" + pathzTestIface + "]/subinterfaces/subinterface[index=0]/ipv6/addresses/address[ip=2001:db8::1]"
	_, err := e.db.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.HSet(ctx, "GRPC_AUTHZ_PRINCIPAL|"+pathzCNDenied, "roles@", "pathz-test")
		tx.HSet(ctx, "GNMI_PATHZ_RULE|pathz-test-permit", "principal", pathzCNDenied, "path", "/", "mode", "READ", "action", "PERMIT")
		tx.HSet(ctx, "GNMI_PATHZ_RULE|pathz-test-deny", "principal", pathzCNDenied, "path", address, "mode", "READ", "action", "DENY")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := e.client(e.ca, pathzCNDenied)
	get := func(ip string) error {
		ctx, cancel := context.WithTimeout(context.Background(), pathzPermittedDeadline)
		defer cancel()
		path := &pb.Path{Elem: []*pb.PathElem{
			{Name: "openconfig-interfaces:interfaces"},
			{Name: "interface", Key: map[string]string{"name": pathzTestIface}},
			{Name: "subinterfaces"},
			{Name: "subinterface", Key: map[string]string{"index": "0"}},
			{Name: "ipv6"}, {Name: "addresses"},
			{Name: "address", Key: map[string]string{"ip": ip}},
		}}
		_, err := c.Get(ctx, &pb.GetRequest{Path: []*pb.Path{path}, Encoding: pb.Encoding_JSON_IETF})
		return err
	}
	for _, ip := range []string{"2001:db8::1", "2001:DB8::1", "2001:0db8:0:0:0:0:0:1", "2001:db8:0:0:0:0:0:1", "2001:db8::0:1"} {
		e.expect("ip="+ip, get(ip), true)
	}
	e.expect("ip=2001:db8::2", get("2001:db8::2"), false)
}

func TestConfigPathzMTLSRejectsUntrustedCertificates(t *testing.T) {
	e := newPathzMTLSEnv(t, 300*time.Millisecond)
	e.install("PERMIT", "PERMIT", "DENY", "DENY")
	otherCA := newPathzTestCA(t, "Other CA")
	for name, c := range map[string]pb.GNMIClient{
		"foreign CA":     e.client(otherCA, pathzCNAllowed),
		"no certificate": e.client(nil, ""),
	} {
		if err := e.get(c); status.Code(err) != codes.Unavailable {
			t.Errorf("%s: Get %v, want a failed handshake", name, err)
		}
	}
}

func (e *pathzMTLSEnv) subscribeSample(c pb.GNMIClient, interval time.Duration) (pb.GNMI_SubscribeClient, context.CancelFunc) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	stream, err := c.Subscribe(ctx)
	if err != nil {
		cancel()
		e.t.Fatal(err)
	}
	req := &pb.SubscribeRequest{Request: &pb.SubscribeRequest_Subscribe{Subscribe: &pb.SubscriptionList{
		Mode:     pb.SubscriptionList_STREAM,
		Encoding: pb.Encoding_JSON_IETF,
		Subscription: []*pb.Subscription{{
			Path: pathzTestPath(), Mode: pb.SubscriptionMode_SAMPLE, SampleInterval: uint64(interval),
		}},
	}}}
	if err := stream.Send(req); err != nil {
		cancel()
		e.t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		cancel()
		e.t.Fatalf("first stream response: %v", err)
	}
	return stream, cancel
}

func waitDenied(stream pb.GNMI_SubscribeClient) error {
	for {
		if _, err := stream.Recv(); err != nil {
			return err
		}
	}
}

func TestConfigPathzMTLSSubscribeRevocation(t *testing.T) {
	for _, tc := range []struct {
		name           string
		reauthInterval time.Duration
		sampleInterval time.Duration
	}{
		// The reauth tick never fires, so only the per-Send check can revoke.
		{"per-Send check", time.Hour, 20 * time.Second}, // 20s is the minimum for translib
		// No sample is due, so only the reauth tick can notice.
		{"periodic reauthorize", 300 * time.Millisecond, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPathzMTLSEnv(t, tc.reauthInterval)
			allowed := e.client(e.ca, pathzCNAllowed)
			port := "PORT|" + pathzTestIface
			if err := e.db.HSet(context.Background(), port, "description", "before").Err(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { e.db.Del(context.Background(), port) })
			e.install("PERMIT", "PERMIT", "DENY", "DENY")
			stream, cancel := e.subscribeSample(allowed, tc.sampleInterval)
			defer cancel()
			e.install("DENY", "PERMIT", "DENY", "DENY")
			// A sample is sent only when the value changed.
			if err := e.db.HSet(context.Background(), port, "description", "after").Err(); err != nil {
				t.Fatal(err)
			}
			if err := waitDenied(stream); status.Code(err) != codes.PermissionDenied {
				t.Errorf("revoked stream ended with %v, want PermissionDenied", err)
			}
		})
	}
}
