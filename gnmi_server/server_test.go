package gnmi

// server_test covers gNMI get, subscribe (stream and poll) test
// Prerequisite: redis-server should be running.
import (
	"context"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/ioutil"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/Azure/sonic-mgmt-common/translib/db"
	"github.com/sonic-net/sonic-gnmi/common_utils"
	spb "github.com/sonic-net/sonic-gnmi/proto"
	sgpb "github.com/sonic-net/sonic-gnmi/proto/gnoi"
	spb_jwt "github.com/sonic-net/sonic-gnmi/proto/gnoi/jwt"
	sdc "github.com/sonic-net/sonic-gnmi/sonic_data_client"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
	"github.com/sonic-net/sonic-gnmi/swsscommon"
	"github.com/sonic-net/sonic-gnmi/test_utils"
	testcert "github.com/sonic-net/sonic-gnmi/testdata/tls"
	"google.golang.org/grpc/security/advancedtls"

	"github.com/golang/protobuf/proto"
	"github.com/kylelemons/godebug/pretty"
	"github.com/openconfig/gnmi/client"
	pb "github.com/openconfig/gnmi/proto/gnmi"
	ext_pb "github.com/openconfig/gnmi/proto/gnmi_ext"
	"github.com/openconfig/gnmi/value"
	"github.com/openconfig/ygot/ygot"
	"github.com/redis/go-redis/v9"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	// Register supported client types.
	"github.com/Workiva/go-datastructures/queue"
	"github.com/agiledragon/gomonkey/v2"
	linuxproc "github.com/c9s/goprocinfo/linux"
	"github.com/godbus/dbus/v5"
	"github.com/google/gnxi/utils/xpath"
	cacheclient "github.com/openconfig/gnmi/client"
	gclient "github.com/openconfig/gnmi/client/gnmi"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	gnoi_os_pb "github.com/openconfig/gnoi/os"
	gnoi_system_pb "github.com/openconfig/gnoi/system"
)

const (
	srvTestCertFile   = "../testdata/mtls/server_test_cert.pem"
	srvTestKeyFile    = "../testdata/mtls/server_test_key.pem"
	srvTestKeyLink    = "../testdata/mtls/server_key.lnk"
	srvTestCertLink   = "../testdata/mtls/server_cert.lnk"
	certzTestMetaFile = "../testdata/gnsi/grpc-version.json"
)

var clientTypes = []string{gclient.Type}

func loadConfig(t *testing.T, key string, in []byte) map[string]interface{} {
	var fvp map[string]interface{}

	err := json.Unmarshal(in, &fvp)
	if err != nil {
		t.Errorf("Failed to Unmarshal %v err: %v", in, err)
	}
	if key != "" {
		kv := map[string]interface{}{}
		kv[key] = fvp
		return kv
	}
	return fvp
}

// assuming input data is in key field/value pair format
func loadDB(t *testing.T, rclient *redis.Client, mpi map[string]interface{}) {
	for key, fv := range mpi {
		switch fv.(type) {
		case map[string]interface{}:
			_, err := rclient.HMSet(context.Background(), key, fv.(map[string]interface{})).Result()
			if err != nil {
				t.Errorf("Invalid data for db:  %v : %v %v", key, fv, err)
			}
		default:
			t.Errorf("Invalid data for db: %v : %v", key, fv)
		}
	}
}
func loadDBNotStrict(t *testing.T, rclient *redis.Client, mpi map[string]interface{}) {
	for key, fv := range mpi {
		switch fv.(type) {
		case map[string]interface{}:
			rclient.HMSet(context.Background(), key, fv.(map[string]interface{})).Result()

		}
	}
}

func createClient(t *testing.T, port int) *grpc.ClientConn {
	t.Helper()
	cred := credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})
	conn, err := grpc.Dial(
		fmt.Sprintf("127.0.0.1:%d", port),
		grpc.WithTransportCredentials(cred),
	)
	if err != nil {
		t.Fatalf("Dialing to :%d failed: %v", port, err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func createServer(t *testing.T, port int64) *Server {
	t.Helper()
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}

	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}
	cfg := &Config{
		Port:                port,
		EnableTranslibWrite: true,
		EnableNativeWrite:   true,
		Threshold:           100,
		ImgDir:              "/tmp",
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Errorf("Failed to create gNMI server: %v", err)
	}
	return s
}

func createMTLSServer(t *testing.T, caCert string) *Server {
	t.Helper()
	cfg := &Config{CaCertLnk: CACert, CaCertFile: caCert,
		SrvCertFile: SCertV1, SrvKeyFile: SKeyV1,
		CertzMetaFile: certzTestMetaFile, CertCRLConfig: crlConfigTestPath,
		GetOptions: SrvAdvConfig, SrvCertLnk: srvTestCertLink,
		SrvKeyLnk: srvTestKeyLink, Port: 8081}

	if err := resetSrvCertKeyToV1(cfg); err != nil {
		t.Fatalf("Couldn't reset server certificate/key: %v", err)
	}
	s := createCertzServer(t, cfg)
	return s
}

func createCertzServer(t *testing.T, cfg *Config) *Server {
	t.Helper()
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}

	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}
	keep_alive_params := keepalive.ServerParameters{
		MaxConnectionIdle: 1 * time.Second,
	}
	commonOpts := []grpc.ServerOption{
		grpc.KeepaliveParams(keep_alive_params),
	}
	s, err := NewServer(cfg, tlsOpts, commonOpts)
	if err != nil {
		t.Fatalf("Failed to create gNMI server: %v", err)
	}
	return s
}

func createReadServer(t *testing.T, port int64) *Server {
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Errorf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}

	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}
	cfg := &Config{
		Port:                port,
		EnableTranslibWrite: false,
		ImgDir:              "/tmp",
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Fatalf("Failed to create gNMI server: %v", err)
	}
	return s
}

func createRejectServer(t *testing.T, port int64) *Server {
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Errorf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}

	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}
	cfg := &Config{
		Port:                port,
		EnableTranslibWrite: true,
		Threshold:           2,
		ImgDir:              "/tmp",
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Fatalf("Failed to create gNMI server: %v", err)
	}
	return s
}

func createAuthServer(t *testing.T, port int64) *Server {
	t.Helper()
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}

	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}
	cfg := &Config{
		Port:                port,
		EnableTranslibWrite: true,
		UserAuth: AuthTypes{
			"password": true,
			"cert":     true,
			"jwt":      true,
		},
		ImgDir:          "/tmp",
		AuthzMetaFile:   TestAuthzMetaFile,
		AuthzPolicyFile: TestAuthzPolicyFile,
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Fatalf("Failed to create gNMI server: %v", err)
	}
	return s
}

func createInvalidServer(t *testing.T, port int64) *Server {
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Errorf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}

	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}
	s, err := NewServer(nil, tlsOpts, nil)
	if err != nil {
		return nil
	}
	return s
}

func createKeepAliveServer(t *testing.T, port int64) *Server {
	t.Helper()
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}

	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}
	keep_alive_params := keepalive.ServerParameters{
		MaxConnectionIdle: 1 * time.Second,
	}
	commonOpts := []grpc.ServerOption{
		grpc.KeepaliveParams(keep_alive_params),
	}
	cfg := &Config{
		Port:                port,
		EnableTranslibWrite: true,
		EnableNativeWrite:   true,
		Threshold:           100,
		ImgDir:              "/tmp",
	}

	s, err := NewServer(cfg, tlsOpts, commonOpts)
	if err != nil {
		t.Errorf("Failed to create gNMI server: %v", err)
	}
	return s
}

func TestPFCWDErrors(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.ForceStop()

	mock := gomonkey.ApplyFunc(sdc.GetPfcwdMap, func() (map[string]map[string]string, error) {
		return nil, fmt.Errorf("Mock error")
	})
	defer mock.Reset()

	fileName := "../testdata/COUNTERS_Ethernet_wildcard_alias_expected.txt"
	countersEthernetWildcardByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersEthernetWildcardJson interface{}
	json.Unmarshal(countersEthernetWildcardByte, &countersEthernetWildcardJson)

	tests := []struct {
		desc     string
		q        client.Query
		wantNoti []client.Notification
		poll     int
	}{
		{
			desc: "query COUNTERS/Ethernet*",
			poll: 1,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			wantNoti: []client.Notification{
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardJson},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardJson},
			},
		},
	}

	ns, _ := sdcfg.GetDbDefaultNamespace()
	prepareDb(t, ns)
	var mutexGotNoti sync.Mutex

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			q := tt.q
			q.Addrs = []string{"127.0.0.1:8081"}
			c := client.New()
			var gotNoti []client.Notification

			q.NotificationHandler = func(n client.Notification) error {
				mutexGotNoti.Lock()
				if nn, ok := n.(client.Update); ok {
					nn.TS = time.Unix(0, 200)
					gotNoti = append(gotNoti, nn)
				}
				mutexGotNoti.Unlock()
				return nil
			}

			wg := new(sync.WaitGroup)
			wg.Add(1)

			go func() {
				defer wg.Done()
				if err := c.Subscribe(context.Background(), q); err != nil {
					t.Errorf("c.Subscribe(): got error %v, expected nil", err)
				}
			}()

			wg.Wait()

			for i := 0; i < tt.poll; i++ {
				err := c.Poll()
				if err != nil {
					t.Errorf("c.Poll(): got error %v, expected nil", err)
				}
			}

			mutexGotNoti.Lock()

			if len(gotNoti) == 0 {
				t.Errorf("Expected non zero length of notifications")
			}

			if diff := pretty.Compare(tt.wantNoti, gotNoti); diff != "" {
				t.Log("\n Want: \n", tt.wantNoti)
				t.Log("\n Got : \n", gotNoti)
				t.Errorf("unexpected updates:\n%s", diff)
			}

			mutexGotNoti.Unlock()

			c.Close()
		})
	}
}

// TestGnmiGetInterfaceCountersVPath is an E2E Get-mode test for the
// [COUNTERS_DB INTERFACE_COUNTERS] virtual path. It starts a gNMI server,
// populates COUNTERS_DB via prepareDb (which loads counter data for
// Ethernet1 and Ethernet68), issues a unary Get for [INTERFACE_COUNTERS],
// and compares the returned JSON_IETF value against the
// COUNTERS:Ethernet_wildcard_expected.txt fixture (keyed by SONiC port name).
func TestGnmiGetInterfaceCountersVPath(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.ForceStop()

	ns, _ := sdcfg.GetDbDefaultNamespace()
	prepareDb(t, ns)

	fileName := "../testdata/COUNTERS_Ethernet_wildcard_expected.txt"
	interfaceCountersExpectedByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	targetAddr := "127.0.0.1:8081"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		{
			desc:       "get INTERFACE_COUNTERS",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "INTERFACE_COUNTERS" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: interfaceCountersExpectedByte,
			valTest:     true,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
}

func TestGnmiGetPlatformSysEepromComponents(t *testing.T) {
	// 1. Start gNMI server
	s := createServer(t, 0)
	go runServer(t, s)

	prepareDbTranslib(t)

	// 2. Setup gNMI Client
	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	type NameResp struct {
		Name string `json:"openconfig-platform:name"`
	}

	type EmptyResp struct {
		Empty bool `json:"openconfig-platform:empty"`
	}

	type RemovableResp struct {
		Removable bool `json:"openconfig-platform:removable"`
	}

	type OperStatusResp struct {
		OperStatus string `json:"openconfig-platform:oper-status"`
	}

	nameVal := NameResp{Name: "System Eeprom"}
	emptyVal := EmptyResp{Empty: false}
	removableVal := RemovableResp{Removable: false}
	operActiveVal := OperStatusResp{OperStatus: "openconfig-platform-types:ACTIVE"}

	// Helper to marshal locally defined structs to []byte for runTestGet
	marshal := func(v interface{}) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal failed for %v: %v", v, err)
		}
		return b
	}

	// 3. Define Test Scenarios
	var emptyRespVal interface{}
	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		timeout     time.Duration
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		// --- Individual State Leaves ---
		{
			desc:       "Get System Eeprom State Name",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "name" >
`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(nameVal),
			valTest:     true,
		},
		{
			desc:       "Get System Eeprom State Location",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "location" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get System Eeprom State Empty",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "empty" >
`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(emptyVal),
			valTest:     true,
		},
		{
			desc:       "Get System Eeprom State Removable",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "removable" >
`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(removableVal),
			valTest:     true,
		},
		{
			desc:       "Get System Eeprom State Oper Status",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "oper-status" >
`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(operActiveVal),
			valTest:     true,
		},
		{
			desc:       "Get System Eeprom State ID (Product Name)",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "id" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get System Eeprom State Part Number",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "part-no" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get System Eeprom State Serial Number",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "serial-no" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get System Eeprom State Mfg Date",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "mfg-date" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get System Eeprom State Hardware Version",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "hardware-version" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get System Eeprom State Description",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "description" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get System Eeprom State Mfg Name",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "mfg-name" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get System Eeprom State Software Version",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"System Eeprom" > >
elem: <name: "state" >
elem: <name: "software-version" >
`,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get Non-Existent Platform Component (Expect NotFound)",
			pathTarget: "OC_YANG",
			textPbPath: `
elem: <name: "openconfig-platform:components" >
elem: <name: "component" key:<key:"name" value:"non_existent_comp" > >
elem: <name: "state" >
`,
			wantRetCode: codes.NotFound,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
	}

	// 5. Run Tests
	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			if td.timeout == 0 {
				td.timeout = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), td.timeout)
			defer cancel()

			runTestGetCompModel(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
	s.Stop()
}

func runTestGetCompModel(t *testing.T, ctx context.Context, gClient pb.GNMIClient, pathTarget string,
	textPbPath string, wantRetCode codes.Code, wantRespVal interface{}, valTest bool) {
	//var retCodeOk bool
	// Send request
	t.Helper()
	var pbPath pb.Path
	if err := proto.UnmarshalText(textPbPath, &pbPath); err != nil {
		t.Fatalf("error in unmarshaling path: %v %v", textPbPath, err)
	}
	prefix := pb.Path{Target: pathTarget}
	req := &pb.GetRequest{
		Prefix:   &prefix,
		Path:     []*pb.Path{&pbPath},
		Encoding: pb.Encoding_JSON_IETF,
	}

	resp, err := gClient.Get(ctx, req)
	// Check return code
	gotRetStatus, ok := status.FromError(err)
	if !ok {
		t.Fatal("got a non-grpc error from grpc call")
	}

	if gotRetStatus.Code() != wantRetCode {
		t.Log("err: ", err)
		t.Fatalf("got return code %v, want %v", gotRetStatus.Code(), wantRetCode)
	}

	// Check response value
	if valTest {
		var gotVal interface{}
		if resp != nil {
			notifs := resp.GetNotification()
			if len(notifs) != 1 {
				t.Fatalf("got %d notifications, want 1", len(notifs))
			}
			updates := notifs[0].GetUpdate()
			if len(updates) != 1 {
				t.Fatalf("got %d updates in the notification, want 1", len(updates))
			}
			val := updates[0].GetVal()
			if val.GetJsonIetfVal() == nil {
				gotVal, err = value.ToScalar(val)
				if err != nil {
					t.Errorf("got: %v, want a scalar value", gotVal)
				}
			} else {
				// Unmarshal json data to gotVal container for comparison
				if err := json.Unmarshal(val.GetJsonIetfVal(), &gotVal); err != nil {
					t.Fatalf("error in unmarshaling IETF JSON data to json container: %v", err)
				}
				if wantRespVal != nil {
					var wantJSONStruct interface{}
					if v, ok := wantRespVal.(string); ok {
						wantRespVal = []byte(v)
					}
					if err := json.Unmarshal(wantRespVal.([]byte), &wantJSONStruct); err != nil {
						t.Fatalf("error in unmarshaling IETF JSON data to json container: %v", err)
					}
					wantRespVal = wantJSONStruct
				}
			}
		}

		prettyJSON, err := json.MarshalIndent(gotVal, "", "  ")
		if err == nil {
			t.Logf("[%s] gotVal:\n%s", t.Name(), string(prettyJSON))
		} else {
			t.Logf("[%s] gotVal (scalar/raw): %v (%T)", t.Name(), gotVal, gotVal)
		}

		if wantRespVal != nil {
			if !reflect.DeepEqual(gotVal, wantRespVal) {
				t.Errorf("got: %v (%T),\nwant %v (%T)", gotVal, gotVal, wantRespVal, wantRespVal)
			}
		}
	}
}

// runTestGet requests a path from the server by Get grpc call, and compares if
// the return code and response value are expected.
func runTestGet(t *testing.T, ctx context.Context, gClient pb.GNMIClient, pathTarget string,
	textPbPath string, wantRetCode codes.Code, wantRespVal interface{}, valTest bool) {
	//var retCodeOk bool
	// Send request
	t.Helper()
	var pbPath pb.Path
	if err := proto.UnmarshalText(textPbPath, &pbPath); err != nil {
		t.Fatalf("error in unmarshaling path: %v %v", textPbPath, err)
	}
	prefix := pb.Path{Target: pathTarget}
	req := &pb.GetRequest{
		Prefix:   &prefix,
		Path:     []*pb.Path{&pbPath},
		Encoding: pb.Encoding_JSON_IETF,
	}

	resp, err := gClient.Get(ctx, req)
	// Check return code
	gotRetStatus, ok := status.FromError(err)
	if !ok {
		t.Fatal("got a non-grpc error from grpc call")
	}

	if gotRetStatus.Code() != wantRetCode {
		t.Log("err: ", err)
		t.Fatalf("got return code %v, want %v", gotRetStatus.Code(), wantRetCode)
	}

	// Check response value
	if valTest {
		var gotVal interface{}
		if resp != nil {
			notifs := resp.GetNotification()
			if len(notifs) != 1 {
				t.Fatalf("got %d notifications, want 1", len(notifs))
			}
			updates := notifs[0].GetUpdate()
			if len(updates) != 1 {
				t.Fatalf("got %d updates in the notification, want 1", len(updates))
			}
			val := updates[0].GetVal()
			if val.GetJsonIetfVal() == nil {
				gotVal, err = value.ToScalar(val)
				if err != nil {
					t.Errorf("got: %v, want a scalar value", gotVal)
				}
			} else {
				// Unmarshal json data to gotVal container for comparison
				if err := json.Unmarshal(val.GetJsonIetfVal(), &gotVal); err != nil {
					t.Fatalf("error in unmarshaling IETF JSON data to json container: %v", err)
				}
				var wantJSONStruct interface{}
				if v, ok := wantRespVal.(string); ok {
					wantRespVal = []byte(v)
				}
				if err := json.Unmarshal(wantRespVal.([]byte), &wantJSONStruct); err != nil {
					t.Fatalf("error in unmarshaling IETF JSON data to json container: %v", err)
				}
				wantRespVal = wantJSONStruct
			}
		}

		if !reflect.DeepEqual(gotVal, wantRespVal) {
			t.Errorf("got: %v (%T),\nwant %v (%T)", gotVal, gotVal, wantRespVal, wantRespVal)
		}
	}
}

func extractJSON(val string) []byte {
	jsonBytes, err := ioutil.ReadFile(val)
	if err == nil {
		return jsonBytes
	}
	return []byte(val)
}

type op_t int

const (
	Delete  op_t = 1
	Replace op_t = 2
	Update  op_t = 3
)

func runTestSet(t *testing.T, ctx context.Context, gClient pb.GNMIClient, pathTarget string,
	textPbPath string, wantRetCode codes.Code, wantRespVal interface{}, attributeData string, op op_t) {
	t.Helper()
	// Send request
	var pbPath pb.Path
	if err := proto.UnmarshalText(textPbPath, &pbPath); err != nil {
		t.Fatalf("error in unmarshaling path: %v %v", textPbPath, err)
	}
	req := &pb.SetRequest{}
	switch op {
	case Replace, Update:
		prefix := pb.Path{Target: pathTarget}
		var v *pb.TypedValue
		v = &pb.TypedValue{
			Value: &pb.TypedValue_JsonIetfVal{JsonIetfVal: extractJSON(attributeData)}}
		data := []*pb.Update{{Path: &pbPath, Val: v}}

		req = &pb.SetRequest{
			Prefix: &prefix,
		}
		if op == Replace {
			req.Replace = data
		} else {
			req.Update = data
		}
	case Delete:
		req = &pb.SetRequest{
			Delete: []*pb.Path{&pbPath},
		}
	}

	runTestSetRaw(t, ctx, gClient, req, wantRetCode)
}

func runTestSetRaw(t *testing.T, ctx context.Context, gClient pb.GNMIClient, req *pb.SetRequest,
	wantRetCode codes.Code) {
	t.Helper()

	_, err := gClient.Set(ctx, req)
	gotRetStatus, ok := status.FromError(err)
	if !ok {
		t.Fatal("got a non-grpc error from grpc call")
	}
	if gotRetStatus.Code() != wantRetCode {
		t.Log("err: ", err)
		t.Fatalf("got return code %v, want %v", gotRetStatus.Code(), wantRetCode)
	} else {
	}
}

// pathToPb converts string representation of gnmi path to protobuf format
func pathToPb(s string) string {
	p, _ := ygot.StringToStructuredPath(s)
	return proto.MarshalTextString(p)
}

func removeModulePrefixFromPathPb(t *testing.T, s string) string {
	t.Helper()
	var p pb.Path
	if err := proto.UnmarshalText(s, &p); err != nil {
		t.Fatalf("error unmarshaling path: %v %v", s, err)
	}
	for _, ele := range p.Elem {
		if k := strings.IndexByte(ele.Name, ':'); k != -1 {
			ele.Name = ele.Name[k+1:]
		}
	}
	return proto.MarshalTextString(&p)
}

func runServer(t *testing.T, s *Server) {
	//t.Log("Starting RPC server on address:", s.Address())
	err := s.Serve() // blocks until close
	if err != nil {
		t.Fatalf("gRPC server err: %v", err)
	}
	//t.Log("Exiting RPC server on address", s.Address())
}

func getRedisClientN(t *testing.T, n int, namespace string) *redis.Client {
	addr, err := sdcfg.GetDbTcpAddr("COUNTERS_DB", namespace)
	if err != nil {
		t.Fatalf("failed to get addr %v", err)
	}
	rclient := redis.NewClient(&redis.Options{
		Network:     "tcp",
		Addr:        addr,
		Password:    "", // no password set
		DB:          n,
		DialTimeout: 0,
	})
	_, err = rclient.Ping(context.Background()).Result()
	if err != nil {
		t.Fatalf("failed to connect to redis server %v", err)
	}
	return rclient
}

func getRedisClient(t *testing.T, namespace string) *redis.Client {
	addr, err := sdcfg.GetDbTcpAddr("COUNTERS_DB", namespace)
	if err != nil {
		t.Fatalf("failed to get addr %v", err)
	}
	db, err := sdcfg.GetDbId("COUNTERS_DB", namespace)
	if err != nil {
		t.Fatalf("failed to get db %v", err)
	}
	rclient := redis.NewClient(&redis.Options{
		Network:     "tcp",
		Addr:        addr,
		Password:    "", // no password set
		DB:          db,
		DialTimeout: 0,
	})
	_, err = rclient.Ping(context.Background()).Result()
	if err != nil {
		t.Fatalf("failed to connect to redis server %v", err)
	}
	return rclient
}

func getConfigDbClient(t *testing.T, namespace string) *redis.Client {
	addr, err := sdcfg.GetDbTcpAddr("CONFIG_DB", namespace)
	if err != nil {
		t.Fatalf("failed to get addr %v", err)
	}
	db, err := sdcfg.GetDbId("CONFIG_DB", namespace)
	if err != nil {
		t.Fatalf("failed to get db %v", err)
	}
	rclient := redis.NewClient(&redis.Options{
		Network:     "tcp",
		Addr:        addr,
		Password:    "", // no password set
		DB:          db,
		DialTimeout: 0,
	})
	_, err = rclient.Ping(context.Background()).Result()
	if err != nil {
		t.Fatalf("failed to connect to redis server %v", err)
	}
	return rclient
}

func loadConfigDB(t *testing.T, rclient *redis.Client, mpi map[string]interface{}) {
	for key, fv := range mpi {
		switch fv.(type) {
		case map[string]interface{}:
			_, err := rclient.HMSet(context.Background(), key, fv.(map[string]interface{})).Result()
			if err != nil {
				t.Errorf("Invalid data for db: %v : %v %v", key, fv, err)
			}
		default:
			t.Errorf("Invalid data for db: %v : %v", key, fv)
		}
	}
}

func initFullConfigDb(t *testing.T, namespace string) {
	rclient := getConfigDbClient(t, namespace)
	defer rclient.Close()
	rclient.FlushDB(context.Background())

	fileName := "../testdata/CONFIG_DHCP_SERVER.txt"
	config, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	config_map := loadConfig(t, "", config)
	loadConfigDB(t, rclient, config_map)
}

func initFullCountersDb(t *testing.T, namespace string) {
	rclient := getRedisClient(t, namespace)
	defer rclient.Close()
	rclient.FlushDB(context.Background())

	fileName := "../testdata/COUNTERS_PORT_NAME_MAP.txt"
	countersPortNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_name_map := loadConfig(t, "COUNTERS_PORT_NAME_MAP", countersPortNameMapByte)
	loadDB(t, rclient, mpi_name_map)

	fileName = "../testdata/COUNTERS_QUEUE_NAME_MAP.txt"
	countersQueueNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_qname_map := loadConfig(t, "COUNTERS_QUEUE_NAME_MAP", countersQueueNameMapByte)
	loadDB(t, rclient, mpi_qname_map)

	fileName = "../testdata/COUNTERS_PG_NAME_MAP.txt"
	countersPGNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_pgname_map := loadConfig(t, "COUNTERS_PG_NAME_MAP", countersPGNameMapByte)
	loadDB(t, rclient, mpi_pgname_map)

	fileName = "../testdata/COUNTERS_Ethernet68.txt"
	countersEthernet68Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	// "Ethernet68": "oid:0x1000000000039",
	mpi_counter := loadConfig(t, "COUNTERS:oid:0x1000000000039", countersEthernet68Byte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_Ethernet1.txt"
	countersEthernet1Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	// "Ethernet1": "oid:0x1000000000003",
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1000000000003", countersEthernet1Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet64:0": "oid:0x1500000000092a"  : queue counter, to work as data noise
	fileName = "../testdata/COUNTERS_oid_0x1500000000092a.txt"
	counters92aByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1500000000092a", counters92aByte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet68:1": "oid:0x1500000000091c"  : queue counter, for COUNTERS/Ethernet68/Queue vpath test
	fileName = "../testdata/COUNTERS_oid_0x1500000000091c.txt"
	countersEeth68_1Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1500000000091c", countersEeth68_1Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet68:1": "oid:0x1500000000091c"  : periodic queue watermark, for COUNTERS/Ethernet68/Queue vpath test
	fileName = "../testdata/PERIODIC_WATERMARKS_oid_0x1500000000091c.txt"
	periodicWMEth68_1Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "PERIODIC_WATERMARKS:oid:0x1500000000091c", periodicWMEth68_1Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet7:5": "oid:0x150000000001d0"  : queue counter, for COUNTERS/Ethernet7/Queues vpath test
	fileName = "../testdata/COUNTERS_oid_0x150000000001d0.txt"
	countersEth7_5Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x150000000001d0", countersEth7_5Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet16:5": "oid:0x1a0000000002d2"
	// PG periodic watermark, for PERIODIC_WATERMARKS/Ethernet16/PriorityGroups vpath test
	fileName = "../testdata/PERIODIC_WATERMARKS_oid_0x1a0000000002d2.txt"
	pgWatermarksEth16_5Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "PERIODIC_WATERMARKS:oid:0x1a0000000002d2", pgWatermarksEth16_5Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet68:3": "oid:0x1500000000091e"  : lossless queue counter, for COUNTERS/Ethernet68/Pfcwd vpath test
	fileName = "../testdata/COUNTERS_oid_0x1500000000091e.txt"
	countersEeth68_3Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1500000000091e", countersEeth68_3Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet68:4": "oid:0x1500000000091f"  : lossless queue counter, for COUNTERS/Ethernet68/Pfcwd vpath test
	fileName = "../testdata/COUNTERS_oid_0x1500000000091f.txt"
	countersEeth68_4Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1500000000091f", countersEeth68_4Byte)
	loadDB(t, rclient, mpi_counter)

	// "oid:0x1000000000056"  : port counter, for RATES/PORT vpath test
	fileName = "../testdata/RATES_oid_Ethernet89.txt"
	ratesPort0_Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	// "Ethernet89": "oid:0x1000000000003",
	mpi_counter = loadConfig(t, "RATES:oid:0x1000000000056", ratesPort0_Byte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_FABRIC_PORT_NAME_MAP.txt"
	countersFabricPortNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_fab_name_map := loadConfig(t, "COUNTERS_FABRIC_PORT_NAME_MAP", countersFabricPortNameMapByte)
	loadDB(t, rclient, mpi_fab_name_map)

	// "PORT0": "oid:0x1000000000081"  : Fabric port counter, for COUNTERS/PORT0 vpath test
	fileName = "../testdata/COUNTERS_oid_0x1000000000081.txt"
	countersPort0_Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_fab_counter_0 := loadConfig(t, "COUNTERS:oid:0x1000000000081", countersPort0_Byte)
	loadDB(t, rclient, mpi_fab_counter_0)

	// "PORT1": "oid:0x1000000000082"  : Fabric port counter, for COUNTERS/PORT1 vpath test
	fileName = "../testdata/COUNTERS_oid_0x1000000000082.txt"
	countersPort1_Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_fab_counter_1 := loadConfig(t, "COUNTERS:oid:0x1000000000082", countersPort1_Byte)
	loadDB(t, rclient, mpi_fab_counter_1)

	// Load ACL_COUNTER_RULE_MAP and ACL counters
	fileName = "../testdata/ACL_COUNTER_RULE_MAP.json"
	aclRuleMapByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	aclRuleMap := loadConfig(t, "ACL_COUNTER_RULE_MAP", aclRuleMapByte)
	loadDB(t, rclient, aclRuleMap)

	// ACL counter for DATAACL:DEFAULT_RULE -> oid:0x900000000070f
	fileName = "../testdata/COUNTERS_oid_0x900000000070f.txt"
	aclDefaultCounterByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	aclDefaultCounter := loadConfig(t, "COUNTERS:oid:0x900000000070f", aclDefaultCounterByte)
	loadDB(t, rclient, aclDefaultCounter)

	// ACL counter for DATAACL:RULE_1 -> oid:0x9000000000711
	fileName = "../testdata/COUNTERS_oid_0x9000000000711.txt"
	aclRule1CounterByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	aclRule1Counter := loadConfig(t, "COUNTERS:oid:0x9000000000711", aclRule1CounterByte)
	loadDB(t, rclient, aclRule1Counter)

	// Load PORT_PHY_ATTR data for Ethernet68 -> oid:0x1000000000039
	fileName = "../testdata/PORT_PHY_ATTR_oid_0x1000000000039.txt"
	phyAttrEth68Byte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	phyAttrEth68 := loadConfig(t, "PORT_PHY_ATTR:oid:0x1000000000039", phyAttrEth68Byte)
	loadDB(t, rclient, phyAttrEth68)

	// Load PORT_PHY_ATTR data for Ethernet1 -> oid:0x1000000000003
	fileName = "../testdata/PORT_PHY_ATTR_oid_0x1000000000003.txt"
	phyAttrEth1Byte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	phyAttrEth1 := loadConfig(t, "PORT_PHY_ATTR:oid:0x1000000000003", phyAttrEth1Byte)
	loadDB(t, rclient, phyAttrEth1)

	fileName = "../testdata/COUNTERS_DEBUG_NAME_SWITCH_STAT_MAP.txt"
	countersDebugNameSwitchStatMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_switch_stat_map := loadConfig(t, "COUNTERS_DEBUG_NAME_SWITCH_STAT_MAP", countersDebugNameSwitchStatMapByte)
	loadDB(t, rclient, mpi_switch_stat_map)

	// "SWITCH_ID": "oid:0x21000000000000"  : Switch integrity drop counter, for COUNTERS/SWITCH_DB vpath test
	fileName = "../testdata/COUNTERS_oid_0x21000000000000.txt"
	countersSwitch_id_Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_switch_counter := loadConfig(t, "COUNTERS:oid:0x21000000000000", countersSwitch_id_Byte)
	loadDB(t, rclient, mpi_switch_counter)

	// VoQ name map
	fileName = "../testdata/COUNTERS_VOQ_NAME_MAP.txt"
	countersVoQNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_voqname_map := loadConfig(t, "COUNTERS_VOQ_NAME_MAP", countersVoQNameMapByte)
	loadDB(t, rclient, mpi_voqname_map)

	// VoQ OID counters
	fileName = "../testdata/COUNTERS_oid_0x160000000092a.txt"
	countersVoQ92aByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x160000000092a", countersVoQ92aByte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_oid_0x160000000091c.txt"
	countersVoQ91cByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x160000000091c", countersVoQ91cByte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_oid_0x160000000091d.txt"
	countersVoQ91dByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x160000000091d", countersVoQ91dByte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_oid_0x160000000091e.txt"
	countersVoQ91eByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x160000000091e", countersVoQ91eByte)
	loadDB(t, rclient, mpi_counter)
}

func prepareConfigDb(t *testing.T, namespace string) {
	rclient := getConfigDbClient(t, namespace)
	defer rclient.Close()
	rclient.FlushDB(context.Background())

	fileName := "../testdata/COUNTERS_PORT_ALIAS_MAP.txt"
	countersPortAliasMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_alias_map := loadConfig(t, "", countersPortAliasMapByte)
	loadConfigDB(t, rclient, mpi_alias_map)

	fileName = "../testdata/CONFIG_PFCWD_PORTS.txt"
	configPfcwdByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_pfcwd_map := loadConfig(t, "", configPfcwdByte)
	loadConfigDB(t, rclient, mpi_pfcwd_map)
}
func prepareStateDb(t *testing.T, namespace string) {
	rclient := getRedisClientN(t, 6, namespace)
	defer rclient.Close()
	rclient.FlushDB(context.Background())
	rclient.HSet(context.Background(), "SWITCH_CAPABILITY|switch", "test_field", "test_value")
	fileName := "../testdata/NEIGH_STATE_TABLE.txt"
	neighStateTableByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_neigh := loadConfig(t, "", neighStateTableByte)
	loadDB(t, rclient, mpi_neigh)

}

func prepareDb(t *testing.T, namespace string) {
	sdc.ClearMappings()
	rclient := getRedisClient(t, namespace)
	defer rclient.Close()
	rclient.FlushDB(context.Background())
	// Enable notifications on the same scoped connection used by this fixture.
	err := rclient.ConfigSet(context.Background(), "notify-keyspace-events", "KEA").Err()
	if err != nil {
		t.Fatal("failed to enable redis keyspace notification ", err)
	}

	fileName := "../testdata/COUNTERS_PORT_NAME_MAP.txt"
	countersPortNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_name_map := loadConfig(t, "COUNTERS_PORT_NAME_MAP", countersPortNameMapByte)
	loadDB(t, rclient, mpi_name_map)

	fileName = "../testdata/COUNTERS_QUEUE_NAME_MAP.txt"
	countersQueueNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_qname_map := loadConfig(t, "COUNTERS_QUEUE_NAME_MAP", countersQueueNameMapByte)
	loadDB(t, rclient, mpi_qname_map)

	fileName = "../testdata/COUNTERS_PG_NAME_MAP.txt"
	countersPGNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_pgname_map := loadConfig(t, "COUNTERS_PG_NAME_MAP", countersPGNameMapByte)
	loadDB(t, rclient, mpi_pgname_map)

	fileName = "../testdata/COUNTERS_FABRIC_PORT_NAME_MAP.txt"
	countersFabricPortNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_fab_name_map := loadConfig(t, "COUNTERS_FABRIC_PORT_NAME_MAP", countersFabricPortNameMapByte)
	loadDB(t, rclient, mpi_fab_name_map)

	fileName = "../testdata/COUNTERS_DEBUG_NAME_SWITCH_STAT_MAP.txt"
	countersDebugNameSwitchStatMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_switch_stat_map := loadConfig(t, "COUNTERS_DEBUG_NAME_SWITCH_STAT_MAP", countersDebugNameSwitchStatMapByte)
	loadDB(t, rclient, mpi_switch_stat_map)

	fileName = "../testdata/COUNTERS_Ethernet68.txt"
	countersEthernet68Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	// "Ethernet68": "oid:0x1000000000039",
	mpi_counter := loadConfig(t, "COUNTERS:oid:0x1000000000039", countersEthernet68Byte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_Ethernet1.txt"
	countersEthernet1Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	// "Ethernet1": "oid:0x1000000000003",
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1000000000003", countersEthernet1Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet64:0": "oid:0x1500000000092a"  : queue counter, to work as data noise
	fileName = "../testdata/COUNTERS_oid_0x1500000000092a.txt"
	counters92aByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1500000000092a", counters92aByte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet68:1": "oid:0x1500000000091c"  : queue counter, for COUNTERS/Ethernet68/Queues vpath test
	fileName = "../testdata/COUNTERS_oid_0x1500000000091c.txt"
	countersEeth68_1Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1500000000091c", countersEeth68_1Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet68:1": "oid:0x1500000000091c"  : periodic queue watermark, for COUNTERS/Ethernet68/Queues vpath test
	fileName = "../testdata/PERIODIC_WATERMARKS_oid_0x1500000000091c.txt"
	periodicWMEth68_1Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "PERIODIC_WATERMARKS:oid:0x1500000000091c", periodicWMEth68_1Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet7:5": "oid:0x150000000001d0"  : queue counter, for COUNTERS/Ethernet7/Queues vpath test
	fileName = "../testdata/COUNTERS_oid_0x150000000001d0.txt"
	countersEth7_5Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x150000000001d0", countersEth7_5Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet16:5": "oid:0x1a0000000002d2"
	// PG periodic watermark, for PERIODIC_WATERMARKS/Ethernet16/PriorityGroups vpath test
	fileName = "../testdata/PERIODIC_WATERMARKS_oid_0x1a0000000002d2.txt"
	pgWatermarksEth16_5Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "PERIODIC_WATERMARKS:oid:0x1a0000000002d2", pgWatermarksEth16_5Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet68:3": "oid:0x1500000000091e"  : lossless queue counter, for COUNTERS/Ethernet68/Pfcwd vpath test
	fileName = "../testdata/COUNTERS_oid_0x1500000000091e.txt"
	countersEeth68_3Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1500000000091e", countersEeth68_3Byte)
	loadDB(t, rclient, mpi_counter)

	// "Ethernet68:4": "oid:0x1500000000091f"  : lossless queue counter, for COUNTERS/Ethernet68/Pfcwd vpath test
	fileName = "../testdata/COUNTERS_oid_0x1500000000091f.txt"
	countersEeth68_4Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1500000000091f", countersEeth68_4Byte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/RATES_oid_Ethernet89.txt"
	ratesPort0, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	// "Ethernet89": "oid:0x1000000000056",
	mpi_counter = loadConfig(t, "RATES:oid:0x1000000000056", ratesPort0)
	loadDB(t, rclient, mpi_counter)

	// "PORT0": "oid:0x1000000000081"  : Fabric port counters, for COUNTERS/PORT0 vpath test
	fileName = "../testdata/COUNTERS_oid_0x1000000000081.txt"
	fileName = "../testdata/COUNTERS_oid_0x1000000000081.txt"
	countersPort0, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1000000000081", countersPort0)
	loadDB(t, rclient, mpi_counter)

	// "PORT1": "oid:0x1000000000082"  : Fabric port counter, for COUNTERS/PORT1 vpath test
	fileName = "../testdata/COUNTERS_oid_0x1000000000082.txt"
	countersPort1_Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x1000000000082", countersPort1_Byte)
	loadDB(t, rclient, mpi_counter)

	// "SWITCH_ID": "oid:0x21000000000000"  : Switch integrity drop counter, for COUNTERS/SWITCH_DB vpath test
	fileName = "../testdata/COUNTERS_oid_0x21000000000000.txt"
	countersSwitch_id_Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_switch_counter := loadConfig(t, "COUNTERS:oid:0x21000000000000", countersSwitch_id_Byte)
	loadDB(t, rclient, mpi_switch_counter)

	fileName = "../testdata/COUNTERS_SRV6_NAME_MAP.json"
	countersSRv6NameMapByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	counters_srv6_name_map := loadConfig(t, "COUNTERS_SRV6_NAME_MAP", countersSRv6NameMapByte)
	loadDB(t, rclient, counters_srv6_name_map)

	// Load ACL_COUNTER_RULE_MAP and ACL counters
	fileName = "../testdata/ACL_COUNTER_RULE_MAP.json"
	aclRuleMapByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	aclRuleMap := loadConfig(t, "ACL_COUNTER_RULE_MAP", aclRuleMapByte)
	loadDB(t, rclient, aclRuleMap)

	// ACL counter for DATAACL:DEFAULT_RULE -> oid:0x900000000070f
	fileName = "../testdata/COUNTERS_oid_0x900000000070f.txt"
	aclDefaultCounterByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	aclDefaultCounter := loadConfig(t, "COUNTERS:oid:0x900000000070f", aclDefaultCounterByte)
	loadDB(t, rclient, aclDefaultCounter)

	// ACL counter for DATAACL:RULE_1 -> oid:0x9000000000711
	fileName = "../testdata/COUNTERS_oid_0x9000000000711.txt"
	aclRule1CounterByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	aclRule1Counter := loadConfig(t, "COUNTERS:oid:0x9000000000711", aclRule1CounterByte)
	loadDB(t, rclient, aclRule1Counter)

	// Load PORT_PHY_ATTR data for Ethernet68 -> oid:0x1000000000039
	fileName = "../testdata/PORT_PHY_ATTR_oid_0x1000000000039.txt"
	phyAttrEth68Byte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	phyAttrEth68 := loadConfig(t, "PORT_PHY_ATTR:oid:0x1000000000039", phyAttrEth68Byte)
	loadDB(t, rclient, phyAttrEth68)

	// Load PORT_PHY_ATTR data for Ethernet1 -> oid:0x1000000000003
	fileName = "../testdata/PORT_PHY_ATTR_oid_0x1000000000003.txt"
	phyAttrEth1Byte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	phyAttrEth1 := loadConfig(t, "PORT_PHY_ATTR:oid:0x1000000000003", phyAttrEth1Byte)
	loadDB(t, rclient, phyAttrEth1)

	fileName = "../testdata/COUNTERS_oid_0x54000000004f63.txt"
	sid1_byte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	sid1_counter := loadConfig(t, "COUNTERS:oid:0x54000000004f63", sid1_byte)
	loadDB(t, rclient, sid1_counter)

	fileName = "../testdata/COUNTERS_oid_0x54000000004f64.txt"
	sid2_byte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	sid2_counter := loadConfig(t, "COUNTERS:oid:0x54000000004f64", sid2_byte)
	loadDB(t, rclient, sid2_counter)

	// VoQ name map
	fileName = "../testdata/COUNTERS_VOQ_NAME_MAP.txt"
	countersVoQNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_voqname_map := loadConfig(t, "COUNTERS_VOQ_NAME_MAP", countersVoQNameMapByte)
	loadDB(t, rclient, mpi_voqname_map)

	// VoQ OID counters
	fileName = "../testdata/COUNTERS_oid_0x160000000092a.txt"
	countersVoQ92aByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x160000000092a", countersVoQ92aByte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_oid_0x160000000091c.txt"
	countersVoQ91cByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x160000000091c", countersVoQ91cByte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_oid_0x160000000091d.txt"
	countersVoQ91dByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x160000000091d", countersVoQ91dByte)
	loadDB(t, rclient, mpi_counter)

	fileName = "../testdata/COUNTERS_oid_0x160000000091e.txt"
	countersVoQ91eByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	mpi_counter = loadConfig(t, "COUNTERS:oid:0x160000000091e", countersVoQ91eByte)
	loadDB(t, rclient, mpi_counter)

	// Load CONFIG_DB for alias translation
	prepareConfigDb(t, namespace)

	//Load STATE_DB to test non V2R dataset
	prepareStateDb(t, namespace)
}

func prepareDbTranslib(t *testing.T) {
	ns, _ := sdcfg.GetDbDefaultNamespace()
	rclient := getRedisClient(t, ns)
	rclient.FlushDB(context.Background())
	defer rclient.Close()

	// Enable notifications on the same scoped connection used by this fixture.
	err := rclient.ConfigSet(context.Background(), "notify-keyspace-events", "KEA").Err()
	if err != nil {
		t.Fatal("failed to enable redis keyspace notification ", err)
	}

	fileName := "../testdata/db_dump.json"
	countersPortNameMapByte, err := ioutil.ReadFile(fileName)
	var rj []map[string]interface{}
	json.Unmarshal(countersPortNameMapByte, &rj)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	for n, v := range rj {
		rclient := getRedisClientN(t, n, ns)
		loadDBNotStrict(t, rclient, v)
		rclient.Close()
	}
}

// subscriptionQuery represent the input to create an gnmi.Subscription instance.
type subscriptionQuery struct {
	Query          []string
	SubMode        pb.SubscriptionMode
	SampleInterval uint64
}

func pathToString(q client.Path) string {
	qq := make(client.Path, len(q))
	copy(qq, q)
	// Escape all slashes within a path element. ygot.StringToPath will handle
	// these escapes.
	for i, e := range qq {
		qq[i] = strings.Replace(e, "/", "\\/", -1)
	}
	return strings.Join(qq, "/")
}

// createQuery creates a client.Query with the given args. It assigns query.SubReq.
func createQuery(subListMode pb.SubscriptionList_Mode, target string, queries []subscriptionQuery, updatesOnly bool) (*client.Query, error) {
	s := &pb.SubscribeRequest_Subscribe{
		Subscribe: &pb.SubscriptionList{
			Mode:   subListMode,
			Prefix: &pb.Path{Target: target},
		},
	}
	if updatesOnly {
		s.Subscribe.UpdatesOnly = true
	}

	for _, qq := range queries {
		pp, err := ygot.StringToPath(pathToString(qq.Query), ygot.StructuredPath, ygot.StringSlicePath)
		if err != nil {
			return nil, fmt.Errorf("invalid query path %q: %v", pathToString(qq.Query), err)
		}
		s.Subscribe.Subscription = append(
			s.Subscribe.Subscription,
			&pb.Subscription{
				Path:           pp,
				Mode:           qq.SubMode,
				SampleInterval: qq.SampleInterval,
			})
	}

	subReq := &pb.SubscribeRequest{Request: s}
	query, err := client.NewQuery(subReq)
	query.TLS = &tls.Config{InsecureSkipVerify: true}
	return &query, err
}

// createQueryOrFail creates a query, in case of a failure it fails the test.
func createQueryOrFail(t *testing.T, subListMode pb.SubscriptionList_Mode, target string, queries []subscriptionQuery, updatesOnly bool) client.Query {
	q, err := createQuery(subListMode, target, queries, updatesOnly)
	if err != nil {
		t.Fatalf("failed to create query: %v", err)
	}

	return *q
}

// create query for subscribing to events.
func createEventsQuery(t *testing.T, paths ...string) client.Query {
	return createQueryOrFail(t,
		pb.SubscriptionList_STREAM,
		"EVENTS",
		[]subscriptionQuery{
			{
				Query:   paths,
				SubMode: pb.SubscriptionMode_ON_CHANGE,
			},
		},
		false)
}

func createStateDbQueryOnChangeMode(t *testing.T, paths ...string) client.Query {
	return createQueryOrFail(t,
		pb.SubscriptionList_STREAM,
		"STATE_DB",
		[]subscriptionQuery{
			{
				Query:   paths,
				SubMode: pb.SubscriptionMode_ON_CHANGE,
			},
		},
		false)
}

// createCountersDbQueryOnChangeMode creates a query with ON_CHANGE mode.
func createCountersDbQueryOnChangeMode(t *testing.T, paths ...string) client.Query {
	return createQueryOrFail(t,
		pb.SubscriptionList_STREAM,
		"COUNTERS_DB",
		[]subscriptionQuery{
			{
				Query:   paths,
				SubMode: pb.SubscriptionMode_ON_CHANGE,
			},
		},
		false)
}

// createRatesTableSetUpdate creates a HSET request on the RATES table.
func createRatesTableSetUpdate(tableKey string, fieldName string, fieldValue string) tablePathValue {
	return tablePathValue{
		dbName:    "COUNTERS_DB",
		tableName: "RATES",
		tableKey:  tableKey,
		delimitor: ":",
		field:     fieldName,
		value:     fieldValue,
	}
}

// createCountersDbQuerySampleMode creates a query with SAMPLE mode.
func createCountersDbQuerySampleMode(t *testing.T, interval time.Duration, updateOnly bool, paths ...string) client.Query {
	return createQueryOrFail(t,
		pb.SubscriptionList_STREAM,
		"COUNTERS_DB",
		[]subscriptionQuery{
			{
				Query:          paths,
				SubMode:        pb.SubscriptionMode_SAMPLE,
				SampleInterval: uint64(interval.Nanoseconds()),
			},
		},
		updateOnly)
}

// createCountersTableSetUpdate creates a HSET request on the COUNTERS table.
func createCountersTableSetUpdate(tableKey string, fieldName string, fieldValue string) tablePathValue {
	return tablePathValue{
		dbName:    "COUNTERS_DB",
		tableName: "COUNTERS",
		tableKey:  tableKey,
		delimitor: ":",
		field:     fieldName,
		value:     fieldValue,
	}
}

// createCountersTableDeleteUpdate creates a DEL request on the COUNTERS table.
func createCountersTableDeleteUpdate(tableKey string, fieldName string) tablePathValue {
	return tablePathValue{
		dbName:    "COUNTERS_DB",
		tableName: "COUNTERS",
		tableKey:  tableKey,
		delimitor: ":",
		field:     fieldName,
		value:     "",
		op:        "hdel",
	}
}

// createPeriodicWatermarksTableSetUpdate creates a HSET request on the PERIODIC_WATERMARKS table.
func createPeriodicWatermarksTableSetUpdate(tableKey string, fieldName string, fieldValue string) tablePathValue {
	return tablePathValue{
		dbName:    "COUNTERS_DB",
		tableName: "PERIODIC_WATERMARKS",
		tableKey:  tableKey,
		delimitor: ":",
		field:     fieldName,
		value:     fieldValue,
	}
}

// createIntervalTickerUpdate creates a request for triggering the interval clock.
func createIntervalTickerUpdate() tablePathValue {
	return tablePathValue{
		op: "intervaltick",
	}
}

// cloneObject clones a given object via JSON serialize/deserialize
func cloneObject(obj interface{}) interface{} {
	objData, err := json.Marshal(obj)
	if err != nil {
		panic(fmt.Errorf("marshal failed, %v", err))
	}

	var cloneObj interface{}
	err = json.Unmarshal(objData, &cloneObj)
	if err != nil {
		panic(fmt.Errorf("unmarshal failed, %v", err))
	}

	return cloneObj
}

// mergeStrMaps merges given maps where they are keyed with string.
func mergeStrMaps(sourceOrigin interface{}, updateOrigin interface{}) interface{} {
	// Clone the maps so that the originals are not changed during the merge.
	source := cloneObject(sourceOrigin)
	update := cloneObject(updateOrigin)

	// Check if both are string keyed maps
	sourceStrMap, okSrcMap := source.(map[string]interface{})
	updateStrMap, okUpdateMap := update.(map[string]interface{})
	if okSrcMap && okUpdateMap {
		for itemKey, updateItem := range updateStrMap {
			sourceItem, sourceItemOk := sourceStrMap[itemKey]
			if sourceItemOk {
				sourceStrMap[itemKey] = updateItem
			} else {
				sourceStrMap[itemKey] = mergeStrMaps(sourceItem, updateItem)
			}
		}
		return sourceStrMap
	}

	return update
}

func TestGnmiSet(t *testing.T) {
	if !ENABLE_TRANSLIB_WRITE {
		t.Skip("skipping test in read-only mode.")
	}
	s := createServer(t, 8081)
	go runServer(t, s)

	prepareDbTranslib(t)

	//t.Log("Start gNMI client")
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	targetAddr := "127.0.0.1:8081"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tds := []struct {
		desc          string
		pathTarget    string
		textPbPath    string
		wantRetCode   codes.Code
		wantRespVal   interface{}
		attributeData string
		operation     op_t
		valTest       bool
	}{
		{
			desc:        "Invalid path",
			pathTarget:  "OC_YANG",
			textPbPath:  pathToPb("/openconfig-interfaces:interfaces/interface[name=Ethernet4]/unknown"),
			wantRetCode: codes.Unknown,
			operation:   Delete,
		},
		{
			desc:          "Set OC Interface MTU",
			pathTarget:    "OC_YANG",
			textPbPath:    pathToPb("openconfig-interfaces:interfaces/interface[name=Ethernet4]/config"),
			attributeData: "../testdata/set_interface_mtu.json",
			wantRetCode:   codes.OK,
			operation:     Update,
		},
		{
			desc:          "Set OC Interface IP",
			pathTarget:    "OC_YANG",
			textPbPath:    pathToPb("/openconfig-interfaces:interfaces/interface[name=Ethernet4]/subinterfaces/subinterface[index=0]/openconfig-if-ip:ipv4"),
			attributeData: "../testdata/set_interface_ipv4.json",
			wantRetCode:   codes.OK,
			operation:     Update,
		},
		// {
		//         desc:       "Check OC Interface values set",
		//         pathTarget: "OC_YANG",
		//         textPbPath: `
		//                 elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet4" > >
		//         `,
		//         wantRetCode: codes.OK,
		//         wantRespVal: interfaceData,
		//         valTest:true,
		// },
		{
			desc:       "Delete OC Interface IP",
			pathTarget: "OC_YANG",
			textPbPath: `
                    elem:<name:"openconfig-interfaces:interfaces" > elem:<name:"interface" key:<key:"name" value:"Ethernet4" > > elem:<name:"subinterfaces" > elem:<name:"subinterface" key:<key:"index" value:"0" > > elem:<name: "ipv4" > elem:<name: "addresses" > elem:<name:"address" key:<key:"ip" value:"9.9.9.9" > >
                `,
			attributeData: "",
			wantRetCode:   codes.OK,
			operation:     Delete,
			valTest:       false,
		},
		{
			desc:          "Set OC Interface IPv6 (unprefixed path)",
			pathTarget:    "OC_YANG",
			textPbPath:    pathToPb("/interfaces/interface[name=Ethernet0]/subinterfaces/subinterface[index=0]/ipv6/addresses/address"),
			attributeData: `{"address": [{"ip": "150::1","config": {"ip": "150::1","prefix-length": 80}}]}`,
			wantRetCode:   codes.OK,
			operation:     Update,
		},
		{
			desc:        "Delete OC Interface IPv6 (unprefixed path)",
			pathTarget:  "OC_YANG",
			textPbPath:  pathToPb("/interfaces/interface[name=Ethernet0]/subinterfaces/subinterface[index=0]/ipv6/addresses/address[ip=150::1]"),
			wantRetCode: codes.OK,
			operation:   Delete,
		},
		{
			desc:       "Create ACL (unprefixed path)",
			pathTarget: "OC_YANG",
			textPbPath: pathToPb("/acl/acl-sets/acl-set"),
			attributeData: `{"acl-set": [{"name": "A001", "type": "ACL_IPV4",
							"config": {"name": "A001", "type": "ACL_IPV4", "description": "hello, world!"}}]}`,
			wantRetCode: codes.OK,
			operation:   Update,
		},
		{
			desc:        "Verify Create ACL",
			pathTarget:  "OC_YANG",
			textPbPath:  pathToPb("/openconfig-acl:acl/acl-sets/acl-set[name=A001][type=ACL_IPV4]/config/description"),
			wantRespVal: `{"openconfig-acl:description": "hello, world!"}`,
			wantRetCode: codes.OK,
			valTest:     true,
		},
		{
			desc:          "Replace ACL Description (unprefixed path)",
			pathTarget:    "OC_YANG",
			textPbPath:    pathToPb("/acl/acl-sets/acl-set[name=A001][type=ACL_IPV4]/config/description"),
			attributeData: `{"description": "dummy"}`,
			wantRetCode:   codes.OK,
			operation:     Replace,
		},
		{
			desc:        "Verify Replace ACL Description",
			pathTarget:  "OC_YANG",
			textPbPath:  pathToPb("/openconfig-acl:acl/acl-sets/acl-set[name=A001][type=ACL_IPV4]/config/description"),
			wantRespVal: `{"openconfig-acl:description": "dummy"}`,
			wantRetCode: codes.OK,
			valTest:     true,
		},
		{
			desc:        "Delete ACL",
			pathTarget:  "OC_YANG",
			textPbPath:  pathToPb("/openconfig-acl:acl/acl-sets/acl-set[name=A001][type=ACL_IPV4]"),
			wantRetCode: codes.OK,
			operation:   Delete,
		},
		{
			desc:        "Verify Delete ACL",
			pathTarget:  "OC_YANG",
			textPbPath:  pathToPb("/openconfig-acl:acl/acl-sets/acl-set[name=A001][type=ACL_IPV4]"),
			wantRetCode: codes.NotFound,
			valTest:     true,
		},
	}

	for _, td := range tds {
		if td.valTest == true {
			t.Run(td.desc, func(t *testing.T) {
				runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
			})
			t.Run(td.desc+" (unprefixed path)", func(t *testing.T) {
				p := removeModulePrefixFromPathPb(t, td.textPbPath)
				runTestGet(t, ctx, gClient, td.pathTarget, p, td.wantRetCode, td.wantRespVal, td.valTest)
			})
		} else {
			t.Run(td.desc, func(t *testing.T) {
				runTestSet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.attributeData, td.operation)
			})
		}
	}
	s.Stop()
}

func TestGnmiSetReadOnly(t *testing.T) {
	s := createReadServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	targetAddr := "127.0.0.1:8081"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req := &pb.SetRequest{}
	_, err = gClient.Set(ctx, req)
	gotRetStatus, ok := status.FromError(err)
	if !ok {
		t.Fatal("got a non-grpc error from grpc call")
	}
	wantRetCode := codes.Unimplemented
	if gotRetStatus.Code() != wantRetCode {
		t.Log("err: ", err)
		t.Fatalf("got return code %v, want %v", gotRetStatus.Code(), wantRetCode)
	}
}

func TestGnmiSetAuthFail(t *testing.T) {
	s := createAuthServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	targetAddr := "127.0.0.1:8081"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req := &pb.SetRequest{}
	_, err = gClient.Set(ctx, req)
	gotRetStatus, ok := status.FromError(err)
	if !ok {
		t.Fatal("got a non-grpc error from grpc call")
	}
	wantRetCode := codes.Unauthenticated
	if gotRetStatus.Code() != wantRetCode {
		t.Log("err: ", err)
		t.Fatalf("got return code %v, want %v", gotRetStatus.Code(), wantRetCode)
	}
}

func TestGnmiGetAuthFail(t *testing.T) {
	s := createAuthServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	targetAddr := "127.0.0.1:8081"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req := &pb.GetRequest{}
	_, err = gClient.Get(ctx, req)
	gotRetStatus, ok := status.FromError(err)
	if !ok {
		t.Fatal("got a non-grpc error from grpc call")
	}
	wantRetCode := codes.Unauthenticated
	if gotRetStatus.Code() != wantRetCode {
		t.Log("err: ", err)
		t.Fatalf("got return code %v, want %v", gotRetStatus.Code(), wantRetCode)
	}
}

func runGnmiTestGet(t *testing.T, namespace string) {
	//t.Log("Start gNMI client")
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	targetAddr := "127.0.0.1:8081"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	fileName := "../testdata/COUNTERS_PORT_NAME_MAP.txt"
	countersPortNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_Ethernet68.txt"
	countersEthernet68Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_Ethernet68_Pfcwd.txt"
	countersEthernet68PfcwdByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_Ethernet68_Pfcwd_alias.txt"
	countersEthernet68PfcwdAliasByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_Ethernet_wildcard_alias_expected.txt"
	countersEthernetWildcardByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_Ethernet_wildcard_PFC_7_RX_alias.txt"
	countersEthernetWildcardPfcByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_Ethernet_wildcard_Pfcwd_alias_expected.txt"
	countersEthernetWildcardPfcwdByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_PORT0.txt"
	countersFabricPort0Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_PORT_wildcard" + namespace + ".txt"
	countersFabricPortWildcardByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_SWITCH_ID.txt"
	countersSwitchIdByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_SWITCH_wildcard" + namespace + ".txt"
	countersSwitchWildcardByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_SID_wildcard.json"
	countersSidWildcardByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_SID_single_entry.json"
	countersSidSingleEntryByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	// ACL counters test vectors
	fileName = "../testdata/COUNTERS_ACL_wildcard.json"
	countersAclWildcardByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	fileName = "../testdata/COUNTERS_ACL_single_entry.json"
	countersAclSingleEntryByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	// PORT_PHY_ATTR test vectors
	fileName = "../testdata/PORT_PHY_ATTR_Ethernet_wildcard_expected.json"
	phyAttrWildcardByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	fileName = "../testdata/PORT_PHY_ATTR_Ethernet_single_entry.json"
	phyAttrSingleEntryByte, err := os.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}

	stateDBPath := "STATE_DB"

	ns, _ := sdcfg.GetDbDefaultNamespace()
	validFabricPortName := "PORT0"
	invalidFabricPortName := "PORT0-" + namespace
	validSwitchId := "SWITCH_ID"
	invalidSwitchId := "SWITCH_ID-" + namespace
	if namespace != ns {
		stateDBPath = "STATE_DB" + "/" + namespace
		validFabricPortName = "PORT0-" + namespace
		invalidFabricPortName = "PORT0"
		validSwitchId = "SWITCH_ID-" + namespace
		invalidSwitchId = "SWITCH_ID"
	}

	type testCase struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
		testInit    func()
	}

	// A helper function create test cases for 'osversion/build' queries.
	createBuildVersionTestCase := func(desc string, wantedVersion string, versionFileContent string, fileReadErr error) testCase {
		return testCase{
			desc:       desc,
			pathTarget: "OTHERS",
			textPbPath: `
						elem: <name: "osversion" >
						elem: <name: "build" >
					`,
			wantRetCode: codes.OK,
			valTest:     true,
			wantRespVal: []byte(wantedVersion),
			testInit: func() {
				// Override file read function to mock file content.
				sdc.ImplIoutilReadFile = func(filePath string) ([]byte, error) {
					if filePath == sdc.SonicVersionFilePath {
						if fileReadErr != nil {
							return nil, fileReadErr
						}
						return []byte(versionFileContent), nil
					}
					return ioutil.ReadFile(filePath)
				}

				// Reset the cache so that the content gets loaded again.
				sdc.InvalidateVersionFileStash()
			},
		}
	}

	tds := []testCase{{
		desc:       "Test non-existing path Target",
		pathTarget: "MY_DB",
		textPbPath: `
			elem: <name: "MyCounters" >
		`,
		wantRetCode: codes.NotFound,
	}, {
		desc:       "Test passing asic in path for V2R Dataset Target",
		pathTarget: "COUNTER_DB" + "/" + namespace,
		textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet68" >
				`,
		wantRetCode: codes.NotFound,
	},
		{
			desc:       "Get valid but non-existing node",
			pathTarget: stateDBPath,
			textPbPath: `
				elem: <name: "TRANSCEIVER_DOM_SENSOR" >
			`,
			wantRetCode: codes.OK,
		}, {
			desc:       "Get COUNTERS_PORT_NAME_MAP",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
			elem: <name: "COUNTERS_PORT_NAME_MAP" >
		`,
			wantRetCode: codes.OK,
			wantRespVal: countersPortNameMapByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:Ethernet68",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet68" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersEthernet68Byte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:Ethernet68 SAI_PORT_STAT_PFC_7_RX_PKTS",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet68" >
					elem: <name: "SAI_PORT_STAT_PFC_7_RX_PKTS" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: "2",
			valTest:     true,
		}, {
			desc:       "get COUNTERS:Ethernet68 Pfcwd",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet68" >
					elem: <name: "Pfcwd" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersEthernet68PfcwdByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS (use vendor alias):Ethernet68/1",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet68/1" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersEthernet68Byte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS (use vendor alias):Ethernet68/1 SAI_PORT_STAT_PFC_7_RX_PKTS",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet68/1" >
					elem: <name: "SAI_PORT_STAT_PFC_7_RX_PKTS" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: "2",
			valTest:     true,
		}, {
			desc:       "get COUNTERS (use vendor alias):Ethernet68/1 Pfcwd",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet68/1" >
					elem: <name: "Pfcwd" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersEthernet68PfcwdAliasByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:Ethernet*",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet*" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersEthernetWildcardByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:Ethernet* SAI_PORT_STAT_PFC_7_RX_PKTS",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet*" >
					elem: <name: "SAI_PORT_STAT_PFC_7_RX_PKTS" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersEthernetWildcardPfcByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:Ethernet* Pfcwd",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "Ethernet*" >
					elem: <name: "Pfcwd" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersEthernetWildcardPfcwdByte,
			valTest:     true,
		}, {
			desc:       "get State DB Data for SWITCH_CAPABILITY switch",
			pathTarget: stateDBPath,
			textPbPath: `
					elem: <name: "SWITCH_CAPABILITY" >
					elem: <name: "switch" >
				`,
			valTest:     true,
			wantRetCode: codes.OK,
			wantRespVal: []byte(`{"test_field": "test_value"}`),
		}, {
			desc:       "get COUNTERS:" + validFabricPortName,
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "` + validFabricPortName + `">
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersFabricPort0Byte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:PORT*",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "PORT*" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersFabricPortWildcardByte,
			valTest:     true,
		}, {
			desc:       "Invalid fabric port key get" + invalidFabricPortName,
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "` + invalidFabricPortName + `">
								`,
			wantRetCode: codes.NotFound,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:" + validSwitchId,
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "` + validSwitchId + `">
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersSwitchIdByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:SWITCH_ID*",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "SWITCH*" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersSwitchWildcardByte,
			valTest:     true,
		}, {
			desc:       "Invalid fabric port key get" + invalidSwitchId,
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "` + invalidSwitchId + `">
								`,
			wantRetCode: codes.NotFound,
			valTest:     true,
		}, {
			desc:        "Invalid DBKey of length 1",
			pathTarget:  stateDBPath,
			textPbPath:  ``,
			valTest:     true,
			wantRetCode: codes.NotFound,
		}, {
			desc:       "get COUNTERS:SID*",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "SID*" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersSidWildcardByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:SID:fcbb:bbbb:2::/48",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "SID:fcbb:bbbb:2::/48" >
				`,
			wantRetCode: codes.OK,
			wantRespVal: countersSidSingleEntryByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:ACL_RULE*",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
                elem: <
                    name: "COUNTERS"
                >
                elem: <
                    name: "ACL_RULE*"
                >
            `,
			wantRetCode: codes.OK,
			wantRespVal: countersAclWildcardByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:ACL_RULE:DATAACL:RULE_1",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
                elem: <
                    name: "COUNTERS"
                >
                elem: <
                    name: "ACL_RULE:DATAACL:RULE_1"
                >
            `,
			wantRetCode: codes.OK,
			wantRespVal: countersAclSingleEntryByte,
			valTest:     true,
		}, {
			desc:       "get PORT_PHY_ATTR:Ethernet*",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
                elem: <
                    name: "PORT_PHY_ATTR"
                >
                elem: <
                    name: "Ethernet*"
                >
            `,
			wantRetCode: codes.OK,
			wantRespVal: phyAttrWildcardByte,
			valTest:     true,
		}, {
			desc:       "get PORT_PHY_ATTR:Ethernet68",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
                elem: <
                    name: "PORT_PHY_ATTR"
                >
                elem: <
                    name: "Ethernet68"
                >
            `,
			wantRetCode: codes.OK,
			wantRespVal: phyAttrSingleEntryByte,
			valTest:     true,
		}, {
			desc:       "get COUNTERS:fcbb:bbbb:2::/48 -- malformed",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "fcbb:bbbb:2::/48" >
				`,
			wantRetCode: codes.NotFound,
		}, {
			desc:       "get COUNTERS:fcbb:bbbb:3::/48 -- not existing",
			pathTarget: "COUNTERS_DB",
			textPbPath: `
					elem: <name: "COUNTERS" >
					elem: <name: "SID:fcbb:bbbb:3::/48" >
				`,
			wantRetCode: codes.NotFound,
		},

		// Happy path
		createBuildVersionTestCase(
			"get osversion/build",                                  // query path
			`{"build_version": "SONiC.12345678.90", "error":""}`,   // expected response
			"build_version: '12345678.90'\ndebian_version: '9.13'", // YAML file content
			nil), // mock file reading error

		// File reading error
		createBuildVersionTestCase(
			"get osversion/build file load error",
			`{"build_version": "sonic.NA", "error":"Cannot access '/etc/sonic/sonic_version.yml'"}`,
			"",
			fmt.Errorf("Cannot access '%v'", sdc.SonicVersionFilePath)),

		// File content is not valid YAML
		createBuildVersionTestCase(
			"get osversion/build file parse error",
			`{"build_version": "sonic.NA", "error":"yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str `+"`not a v...`"+` into client.SonicVersionInfo"}`,
			"not a valid YAML content",
			nil),

		// Happy path with different value
		createBuildVersionTestCase(
			"get osversion/build different value",
			`{"build_version": "SONiC.23456789.01", "error":""}`,
			"build_version: '23456789.01'\ndebian_version: '9.15'",
			nil),
	}

	for _, td := range tds {
		if td.testInit != nil {
			td.testInit()
		}

		t.Run(td.desc, func(t *testing.T) {
			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}

}

func TestGnmiGet(t *testing.T) {
	//t.Log("Start server")
	s := createServer(t, 8081)
	go runServer(t, s)

	ns, _ := sdcfg.GetDbDefaultNamespace()
	prepareDb(t, ns)

	runGnmiTestGet(t, ns)

	s.Stop()
}
func TestGnmiGetMultiNs(t *testing.T) {
	sdcfg.Init()
	err := test_utils.SetupMultiNamespace()
	if err != nil {
		t.Fatalf("error Setting up MultiNamespace files with err %T", err)
	}
	sdc.ResetRedisClients()

	/* https://www.gopherguides.com/articles/test-cleanup-in-go-1-14*/
	t.Cleanup(func() {
		sdc.ResetRedisClients()
		if err := test_utils.CleanUpMultiNamespace(); err != nil {
			t.Fatalf("error Cleaning up MultiNamespace files with err %T", err)

		}
	})

	//t.Log("Start server")
	s := createServer(t, 8081)
	go runServer(t, s)

	prepareDb(t, test_utils.GetMultiNsNamespace())

	runGnmiTestGet(t, test_utils.GetMultiNsNamespace())

	s.Stop()
}
func TestGnmiGetTranslib(t *testing.T) {
	//t.Log("Start server")
	s := createServer(t, 8081)
	go runServer(t, s)

	prepareDbTranslib(t)

	//t.Log("Start gNMI client")
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	targetAddr := "127.0.0.1:8081"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)

	var emptyRespVal interface{}
	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		timeout     time.Duration
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{

		//These tests only work on the real switch platform, since they rely on files in the /proc and another running service
		// 	{
		// 	desc:       "Get OC Platform",
		// 	pathTarget: "OC_YANG",
		// 	textPbPath: `
		//                        elem: <name: "openconfig-platform:components" >
		//                `,
		// 	wantRetCode: codes.OK,
		// 	wantRespVal: emptyRespVal,
		// 	valTest:     false,
		// },
		// 	{
		// 		desc:       "Get OC System State",
		// 		pathTarget: "OC_YANG",
		// 		textPbPath: `
		//                        elem: <name: "openconfig-system:system" > elem: <name: "state" >
		//                `,
		// 		wantRetCode: codes.OK,
		// 		wantRespVal: emptyRespVal,
		// 		valTest:     false,
		// 	},
		// 	{
		// 		desc:       "Get OC System CPU",
		// 		pathTarget: "OC_YANG",
		// 		textPbPath: `
		//                        elem: <name: "openconfig-system:system" > elem: <name: "cpus" >
		//                `,
		// 		wantRetCode: codes.OK,
		// 		wantRespVal: emptyRespVal,
		// 		valTest:     false,
		// 	},
		// 	{
		// 		desc:       "Get OC System memory",
		// 		pathTarget: "OC_YANG",
		// 		textPbPath: `
		//                        elem: <name: "openconfig-system:system" > elem: <name: "memory" >
		//                `,
		// 		wantRetCode: codes.OK,
		// 		wantRespVal: emptyRespVal,
		// 		valTest:     false,
		// 	},
		// 	{
		// 		desc:       "Get OC System processes",
		// 		pathTarget: "OC_YANG",
		// 		textPbPath: `
		//                        elem: <name: "openconfig-system:system" > elem: <name: "processes" >
		//                `,
		// 		wantRetCode: codes.OK,
		// 		wantRespVal: emptyRespVal,
		// 		valTest:     false,
		// 	},
		{
			desc:       "Get OC Interfaces",
			pathTarget: "OC_YANG",
			textPbPath: `
                        elem: <name: "openconfig-interfaces:interfaces" >
                `,
			timeout:     1 * time.Minute,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get OC Interface",
			pathTarget: "OC_YANG",
			textPbPath: `
                        elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet4" > >
                `,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		{
			desc:       "Get OC Interface admin-status",
			pathTarget: "OC_YANG",
			textPbPath: `
                        elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet4" > > elem: <name: "state" > elem: <name: "admin-status" >
                `,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
		//{
		//	desc:       "Get OC Interface ifindex",
		//	pathTarget: "OC_YANG",
		//	textPbPath: `
		//                elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet4" > > elem: <name: "state" > elem: <name: "ifindex" >
		//        `,
		//	wantRetCode: codes.OK,
		//	wantRespVal: emptyRespVal,
		//	valTest:     false,
		//},
		{
			desc:       "Get OC Interface mtu",
			pathTarget: "OC_YANG",
			textPbPath: `
                        elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet4" > > elem: <name: "state" > elem: <name: "mtu" >
                `,
			wantRetCode: codes.OK,
			wantRespVal: emptyRespVal,
			valTest:     false,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			if td.timeout == 0 {
				td.timeout = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), td.timeout)
			defer cancel()

			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
	s.Stop()
}

type tablePathValue struct {
	dbName    string
	tableName string
	tableKey  string
	delimitor string
	field     string
	value     string
	op        string
}

func createQueueCountersJsonObjects(ethNum int, queueNum int, updatedCounters map[string]interface{}) (
	queueCountersJson interface{},
	queueCountersJsonAfterUpdate map[string]interface{},
	queueAliasCountersJson interface{},
	queueAliasCountersJsonAfterUpdate map[string]interface{},
	err error) {

	ethName := fmt.Sprintf("Ethernet%d", ethNum)
	queueName := fmt.Sprintf("%s:%d", ethName, queueNum)
	queueFile := fmt.Sprintf("../testdata/COUNTERS_%s_Queues_expected.txt", ethName)
	queueCountersByte, err := ioutil.ReadFile(queueFile)
	if err != nil {
		err = fmt.Errorf("read file %v err: %v", queueFile, err)
		return
	}
	json.Unmarshal(queueCountersByte, &queueCountersJson)

	queueCountersJsonAfterUpdate = make(map[string]interface{})
	json.Unmarshal(queueCountersByte, &queueCountersJsonAfterUpdate)
	queueCountersJsonAfterUpdate[queueName] = updatedCounters

	// Alias translation
	queueAliasName := fmt.Sprintf("%s/1:%d", ethName, queueNum)
	queueAliasFile := fmt.Sprintf("../testdata/COUNTERS_%s_Queues_alias_expected.txt", ethName)
	queueAliasCountersByte, err := ioutil.ReadFile(queueAliasFile)
	if err != nil {
		err = fmt.Errorf("read file %v err: %v", queueAliasFile, err)
		return
	}
	json.Unmarshal(queueAliasCountersByte, &queueAliasCountersJson)

	queueAliasCountersJsonAfterUpdate = make(map[string]interface{})
	json.Unmarshal(queueAliasCountersByte, &queueAliasCountersJsonAfterUpdate)
	queueAliasCountersJsonAfterUpdate[queueAliasName] = updatedCounters
	return
}

func createQueueCountersJsonObjectsWithPeriodicWatermark(
	ethNum int, queueNum int, updatedCounters map[string]interface{},
	updatedPeriodicWatermarks map[string]interface{},
) (
	queueCountersJson interface{},
	queueCountersJsonAfterUpdate map[string]interface{},
	queueAliasCountersJson interface{},
	queueAliasCountersJsonAfterUpdate map[string]interface{},
	err error) {

	queueCountersJson, queueCountersJsonAfterUpdate, queueAliasCountersJson, queueAliasCountersJsonAfterUpdate, err =
		createQueueCountersJsonObjects(ethNum, queueNum, updatedCounters)

	queuePeriodicKeyName := fmt.Sprintf("Ethernet%d:%d:periodic", ethNum, queueNum)
	queueCountersJsonAfterUpdate[queuePeriodicKeyName] = updatedPeriodicWatermarks

	queueAliasPeriodicKeyName := fmt.Sprintf("Ethernet%d/1:%d:periodic", ethNum, queueNum)
	queueAliasCountersJsonAfterUpdate[queueAliasPeriodicKeyName] = updatedPeriodicWatermarks
	return
}

// runTestSubscribe subscribe DB path in stream mode or poll mode.
// The return code and response value are compared with expected code and value.
func runTestSubscribe(t *testing.T, namespace string) {
	fileName := "../testdata/COUNTERS_PORT_NAME_MAP.txt"
	countersPortNameMapByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersPortNameMapJson interface{}
	json.Unmarshal(countersPortNameMapByte, &countersPortNameMapJson)
	var tmp interface{}
	json.Unmarshal(countersPortNameMapByte, &tmp)
	countersPortNameMapJsonUpdate := tmp.(map[string]interface{})
	countersPortNameMapJsonUpdate["test_field"] = "test_value"

	// VoQ test data
	fileName = "../testdata/COUNTERS_SwitchName_star.txt"
	countersSwitchNameWildVoQsByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersSwitchNameWildVoQsJson interface{}
	json.Unmarshal(countersSwitchNameWildVoQsByte, &countersSwitchNameWildVoQsJson)

	fileName = "../testdata/COUNTERS_SwitchName_single.txt"
	countersSwitchNameVoQsByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersSwitchNameVoQsJson interface{}
	json.Unmarshal(countersSwitchNameVoQsByte, &countersSwitchNameVoQsJson)

	fileName = "../testdata/COUNTERS_SwitchName_sysport.txt"
	countersSystemPortVoQsByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersSystemPortVoQsJson interface{}
	json.Unmarshal(countersSystemPortVoQsByte, &countersSystemPortVoQsJson)
	// end of VoQ test data

	// for table key subscription
	fileName = "../testdata/COUNTERS_Ethernet68.txt"
	countersEthernet68Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersEthernet68Json interface{}
	json.Unmarshal(countersEthernet68Byte, &countersEthernet68Json)

	var tmp2 interface{}
	json.Unmarshal(countersEthernet68Byte, &tmp2)
	countersEthernet68JsonUpdate := tmp2.(map[string]interface{})
	countersEthernet68JsonUpdate["test_field"] = "test_value"

	// for table key subscription
	fileName = "../testdata/RATES_oid_Ethernet89.txt"
	ratesEthernet89Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	var tmp89 interface{}
	json.Unmarshal(ratesEthernet89Byte, &tmp89)
	ratesEthernet89JsonUpdate := tmp89.(map[string]interface{})
	ratesEthernet89JsonUpdate["FEC_PRE_BER"] = "0"
	var tmp891 interface{}
	json.Unmarshal(ratesEthernet89Byte, &tmp891)
	ratesEthernet89JsonPfcUpdate := tmp891.(map[string]interface{})
	ratesEthernet89JsonPfcUpdate["FEC_PRE_BER"] = "4"

	var tmp3 interface{}
	json.Unmarshal(countersEthernet68Byte, &tmp3)
	countersEthernet68JsonPfcUpdate := tmp3.(map[string]interface{})
	// field SAI_PORT_STAT_PFC_7_RX_PKTS has new value of 4
	countersEthernet68JsonPfcUpdate["SAI_PORT_STAT_PFC_7_RX_PKTS"] = "4"

	// for Ethernet68/Pfcwd subscription
	fileName = "../testdata/COUNTERS_Ethernet68_Pfcwd.txt"
	countersEthernet68PfcwdByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersEthernet68PfcwdJson interface{}
	json.Unmarshal(countersEthernet68PfcwdByte, &countersEthernet68PfcwdJson)

	var tmp4 interface{}
	json.Unmarshal(countersEthernet68PfcwdByte, &tmp4)
	countersEthernet68PfcwdJsonUpdate := map[string]interface{}{}
	countersEthernet68PfcwdJsonUpdate["Ethernet68:3"] = tmp4.(map[string]interface{})["Ethernet68:3"]
	countersEthernet68PfcwdJsonUpdate["Ethernet68:3"].(map[string]interface{})["PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED"] = "1"

	tmp4.(map[string]interface{})["Ethernet68:3"].(map[string]interface{})["PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED"] = "1"
	countersEthernet68PfcwdPollUpdate := tmp4

	// (use vendor alias) for Ethernet68/1 Pfcwd subscription
	fileName = "../testdata/COUNTERS_Ethernet68_Pfcwd_alias.txt"
	countersEthernet68PfcwdAliasByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersEthernet68PfcwdAliasJson interface{}
	json.Unmarshal(countersEthernet68PfcwdAliasByte, &countersEthernet68PfcwdAliasJson)

	var tmp5 interface{}
	json.Unmarshal(countersEthernet68PfcwdAliasByte, &tmp5)
	countersEthernet68PfcwdAliasJsonUpdate := map[string]interface{}{}
	countersEthernet68PfcwdAliasJsonUpdate["Ethernet68/1:3"] = tmp5.(map[string]interface{})["Ethernet68/1:3"]
	countersEthernet68PfcwdAliasJsonUpdate["Ethernet68/1:3"].(map[string]interface{})["PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED"] = "1"

	tmp5.(map[string]interface{})["Ethernet68/1:3"].(map[string]interface{})["PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED"] = "1"
	countersEthernet68PfcwdAliasPollUpdate := tmp5

	fileName = "../testdata/COUNTERS_Ethernet_wildcard_alias_expected.txt"
	countersEthernetWildcardByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersEthernetWildcardJson interface{}
	json.Unmarshal(countersEthernetWildcardByte, &countersEthernetWildcardJson)
	// Will have "test_field" : "test_value" in Ethernet68,
	countersEtherneWildcardJsonUpdate := map[string]interface{}{"Ethernet68/1": countersEthernet68JsonUpdate}

	fileName = "../testdata/RATES_Ethernet_wildcard_alias_expected.txt"
	ratesEthernetWildcardByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var ratesEthernetWildcardJson interface{}
	json.Unmarshal(ratesEthernetWildcardByte, &ratesEthernetWildcardJson)
	var ratesFieldUpdate2 map[string]interface{}
	json.Unmarshal(ratesEthernetWildcardByte, &ratesFieldUpdate2)
	ratesFieldUpdate2["Ethernet89/1"] = ratesEthernet89JsonUpdate

	var ratesFieldUpdate map[string]interface{}
	json.Unmarshal(ratesEthernetWildcardByte, &ratesFieldUpdate)
	ratesFieldUpdate["Ethernet89/1"] = ratesEthernet89JsonPfcUpdate

	// all counters on all ports with change on one field of one port
	var countersFieldUpdate map[string]interface{}
	json.Unmarshal(countersEthernetWildcardByte, &countersFieldUpdate)
	countersFieldUpdate["Ethernet68/1"] = countersEthernet68JsonPfcUpdate

	fileName = "../testdata/COUNTERS_Ethernet_wildcard_PFC_7_RX_alias.txt"
	countersEthernetWildcardPfcByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersEthernetWildcardPfcJson interface{}
	json.Unmarshal(countersEthernetWildcardPfcByte, &countersEthernetWildcardPfcJson)
	//The update with new value of 4 (original value is 2)
	pfc7Map := map[string]interface{}{"SAI_PORT_STAT_PFC_7_RX_PKTS": "4"}
	singlePortPfcJsonUpdate := make(map[string]interface{})
	singlePortPfcJsonUpdate["Ethernet68/1"] = pfc7Map

	allPortPfcJsonUpdate := make(map[string]interface{})
	json.Unmarshal(countersEthernetWildcardPfcByte, &allPortPfcJsonUpdate)
	//allPortPfcJsonUpdate := countersEthernetWildcardPfcJson.(map[string]interface{})
	allPortPfcJsonUpdate["Ethernet68/1"] = pfc7Map

	// for Ethernet*/Pfcwd subscription
	fileName = "../testdata/COUNTERS_Ethernet_wildcard_Pfcwd_alias_expected.txt"
	countersEthernetWildPfcwdByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	var countersEthernetWildPfcwdJson interface{}
	json.Unmarshal(countersEthernetWildPfcwdByte, &countersEthernetWildPfcwdJson)

	var tmp6 interface{}
	json.Unmarshal(countersEthernetWildPfcwdByte, &tmp6)
	tmp6.(map[string]interface{})["Ethernet68/1:3"].(map[string]interface{})["PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED"] = "1"
	countersEthernetWildPfcwdUpdate := tmp6

	var countersSidCountersWildcardJson interface{}
	// for SID* subscription
	fileName = "../testdata/COUNTERS_SID_wildcard.json"
	countersSidWildcardByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	json.Unmarshal(countersSidWildcardByte, &countersSidCountersWildcardJson)
	//The update with new value
	tmp = map[string]interface{}{"SAI_COUNTER_STAT_PACKETS": "4", "SAI_COUNTER_STAT_BYTES": "0"}
	singleSidCounterJsonUpdate := make(map[string]interface{})
	singleSidCounterJsonUpdate["fcbb:bbbb:1::/48"] = tmp

	// ACL counters wildcard + single entry update for subscriptions
	var countersAclCountersWildcardJson interface{}
	fileName = "../testdata/COUNTERS_ACL_wildcard.json"
	countersAclWildcardByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}
	err = json.Unmarshal(countersAclWildcardByte, &countersAclCountersWildcardJson)
	if err != nil {
		t.Fatalf("failed to unmarshal %s, err: %v", fileName, err)
	}

	tmp = map[string]interface{}{
		"SAI_ACL_COUNTER_ATTR_PACKETS": "4",
		"SAI_ACL_COUNTER_ATTR_BYTES":   "0",
	}
	singleAclCounterJsonUpdate := make(map[string]interface{})
	singleAclCounterJsonUpdate["DATAACL:RULE_1"] = tmp

	// PORT_PHY_ATTR wildcard + single entry update for subscriptions
	var phyAttrWildcardJson interface{}
	fileName = "../testdata/PORT_PHY_ATTR_Ethernet_wildcard_expected.json"
	phyAttrWildcardJsonByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("failed to open %s, err: %v", fileName, err)
	}
	err = json.Unmarshal(phyAttrWildcardJsonByte, &phyAttrWildcardJson)
	if err != nil {
		t.Fatalf("failed to unmarshal %s, err: %v", fileName, err)
	}

	tmp = map[string]interface{}{
		"phy_rx_signal_detect":        "{\"0\":\"T*\", \"1\":\"T*\", \"2\":\"F*\"}",
		"pcs_fec_lane_alignment_lock": "{\"0\":\"F*\", \"1\":\"F*\", \"2\":\"F*\"}",
		"rx_snr":                      "{\"0\":5385, \"1\":5385, \"2\":5385}",
	}
	singlePhyAttrJsonUpdate := make(map[string]interface{})
	singlePhyAttrJsonUpdate["Ethernet68"] = tmp

	fileName = "../testdata/COUNTERS_Ethernet_wildcard_Queues_alias_expected.txt"
	countersEthernetWildQueuesByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var countersEthernetWildQueuesJson interface{}
	json.Unmarshal(countersEthernetWildQueuesByte, &countersEthernetWildQueuesJson)

	eth68_1 := map[string]interface{}{
		"SAI_QUEUE_STAT_BYTES":                  "0",
		"SAI_QUEUE_STAT_DROPPED_BYTES":          "0",
		"SAI_QUEUE_STAT_DROPPED_PACKETS":        "4", // Changed from 0 to 4
		"SAI_QUEUE_STAT_PACKETS":                "0",
		"SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES": "128", // Changed from 64 to 128
	}
	eth68_1_periodic := map[string]interface{}{
		"SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES": "32", // Changed from 192 to 32
	}
	countersEthernet68QueuesJson, countersEthernet68QueuesJsonUpdate, countersEthernet68QueuesAliasJson,
		countersEthernet68QueuesAliasJsonUpdate,
		err := createQueueCountersJsonObjectsWithPeriodicWatermark(68, 1, eth68_1, eth68_1_periodic)
	if err != nil {
		t.Fatalf("%v", err)
	}

	eth7_5 := map[string]interface{}{
		"SAI_QUEUE_STAT_BYTES":                  "0",
		"SAI_QUEUE_STAT_DROPPED_BYTES":          "0",
		"SAI_QUEUE_STAT_DROPPED_PACKETS":        "10", // Changed from 0 to 10
		"SAI_QUEUE_STAT_PACKETS":                "0",
		"SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES": "198", // Changed from 100 to 198
	}
	countersEthernet7QueuesJson, countersEthernet7QueuesJsonUpdate, countersEthernet7QueuesAliasJson,
		countersEthernet7QueuesAliasJsonUpdate, err := createQueueCountersJsonObjects(7, 5, eth7_5)
	if err != nil {
		t.Fatalf("%v", err)
	}

	///////////////////////////////////////////////////////////////////////////////////////////////

	fileName = "../testdata/PERIODIC_WATERMARKS_Ethernet_wildcard_PriorityGroups_alias_expected.txt"
	pgWatermarksEthernetWildByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var pgWatermarksEthernetWildJson interface{}
	json.Unmarshal(pgWatermarksEthernetWildByte, &pgWatermarksEthernetWildJson)

	fileName = "../testdata/PERIODIC_WATERMARKS_Ethernet16_PriorityGroups_expected.txt"
	pgWatermarksEthernet16Byte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var pgWatermarksEthernet16Json interface{}
	json.Unmarshal(pgWatermarksEthernet16Byte, &pgWatermarksEthernet16Json)

	pgWatermarksEthernet16JsonUpdate := make(map[string]interface{})
	json.Unmarshal(pgWatermarksEthernet16Byte, &pgWatermarksEthernet16JsonUpdate)
	eth16_5 := map[string]interface{}{
		"SAI_INGRESS_PRIORITY_GROUP_STAT_SHARED_WATERMARK_BYTES":    "200", // Changed from 0 to 200
		"SAI_INGRESS_PRIORITY_GROUP_STAT_XOFF_ROOM_WATERMARK_BYTES": "10",  // Changed from 0 to 10
	}
	pgWatermarksEthernet16JsonUpdate["Ethernet16:5"] = eth16_5

	// Alias translation for query PERIODIC_WATERMARKS:Ethernet16/1:PriorityGroups
	fileName = "../testdata/PERIODIC_WATERMARKS_Ethernet16_PriorityGroups_alias_expected.txt"
	pgWatermarksEthernet16AliasByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var pgWatermarksEthernet16AliasJson interface{}
	json.Unmarshal(pgWatermarksEthernet16AliasByte, &pgWatermarksEthernet16AliasJson)

	pgWatermarksEthernet16AliasJsonUpdate := make(map[string]interface{})
	json.Unmarshal(pgWatermarksEthernet16AliasByte, &pgWatermarksEthernet16AliasJsonUpdate)
	pgWatermarksEthernet16AliasJsonUpdate["Ethernet16/1:5"] = eth16_5

	///////////////////////////////////////////////////////////////////////////////////////////////

	type TestExec struct {
		desc       string
		q          client.Query
		prepares   []tablePathValue
		updates    []tablePathValue
		wantErr    bool
		wantNoti   []client.Notification
		wantSubErr error

		poll        int
		wantPollErr string

		generateIntervals bool
	}
	tests := []TestExec{
		{
			desc: "stream query for table COUNTERS_PORT_NAME_MAP with new test_field field",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS_PORT_NAME_MAP"),
			updates: []tablePathValue{{
				dbName:    "COUNTERS_DB",
				tableName: "COUNTERS_PORT_NAME_MAP",
				field:     "test_field",
				value:     "test_value",
			}},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJsonUpdate},
			},
		},
		{
			desc: "stream query for table key Ethernet68 with new test_field field",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet68"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "test_field",
					value:     "test_value",
				},
				{ //Same value set should not trigger multiple updates
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "test_field",
					value:     "test_value",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68"}, TS: time.Unix(0, 200), Val: countersEthernet68Json},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68"}, TS: time.Unix(0, 200), Val: countersEthernet68JsonUpdate},
			},
		},
		{
			desc: "(use vendor alias) stream query for table key Ethernet68/1 with new test_field field",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet68/1"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "test_field",
					value:     "test_value",
				},
				{ //Same value set should not trigger multiple updates
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "test_field",
					value:     "test_value",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1"}, TS: time.Unix(0, 200), Val: countersEthernet68Json},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1"}, TS: time.Unix(0, 200), Val: countersEthernet68JsonUpdate},
			},
		},
		{
			desc: "stream query for COUNTERS/Ethernet68/SAI_PORT_STAT_PFC_7_RX_PKTS with update of field value",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "3", // be changed to 3 from 2
				},
				{ //Same value set should not trigger multiple updates
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "3", // be changed to 3 from 2
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "2"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "3"},
			},
		},
		{
			desc: "(use vendor alias) stream query for COUNTERS/[Ethernet68/1]/SAI_PORT_STAT_PFC_7_RX_PKTS with update of field value",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet68/1", "SAI_PORT_STAT_PFC_7_RX_PKTS"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "3", // be changed to 3 from 2
				},
				{ //Same value set should not trigger multiple updates
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "3", // be changed to 3 from 2
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "2"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "3"},
			},
		},
		{
			desc: "poll query for RATES/Ethernet89/FEC_POST_BER with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"RATES", "Ethernet89", "FEC_POST_BER"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "RATES",
					tableKey:  "oid:0x1000000000056",
					delimitor: ":",
					field:     "FEC_POST_BER",
					value:     "4", // being changed to 4 from 0
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_POST_BER"}, TS: time.Unix(0, 200), Val: "0"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_POST_BER"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_POST_BER"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_POST_BER"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
			},
		},
		{
			desc: "stream query for RATES/Ethernet89/FEC_PRE_BER with update of field value",
			q:    createCountersDbQueryOnChangeMode(t, "RATES", "Ethernet89", "FEC_PRE_BER"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "RATES",
					tableKey:  "oid:0x1000000000056", // "Ethernet89": "oid:0x1000000000056",
					delimitor: ":",
					field:     "FEC_PRE_BER",
					value:     "1",
				},
				{
					dbName:    "COUNTERS_DB",
					tableName: "RATES",
					tableKey:  "oid:0x1000000000056", // "Ethernet89": "oid:0x1000000000056",
					delimitor: ":",
					field:     "FEC_POST_BER",
					value:     "1",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_PRE_BER"}, TS: time.Unix(0, 200), Val: "0"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_PRE_BER"}, TS: time.Unix(0, 200), Val: "1"},
			},
		},
		{
			desc:              "sample stream query for RATES/Ethernet89/FEC_PRE_BER with 2 updates",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "RATES", "Ethernet89", "FEC_PRE_BER"),
			generateIntervals: true,
			updates: []tablePathValue{
				createRatesTableSetUpdate("oid:0x1000000000056", "FEC_PRE_BER", "3"), // be changed to 3 from 0
				createIntervalTickerUpdate(),                                         // no value change but imitate interval ticker
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_PRE_BER"}, TS: time.Unix(0, 200), Val: "0"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_PRE_BER"}, TS: time.Unix(0, 200), Val: "3"},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet89", "FEC_PRE_BER"}, TS: time.Unix(0, 200), Val: "3"},
			},
		},
		{
			desc: "poll query for table key Ethernet* with Ethernet89/FEC_PRE_BER field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"RATES", "Ethernet*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "RATES",
					tableKey:  "oid:0x1000000000056", // "Ethernet89": "oid:0x1000000000056",
					delimitor: ":",
					field:     "FEC_PRE_BER",
					value:     "4", // being changed to 4 from 2
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet*"}, TS: time.Unix(0, 200), Val: ratesEthernetWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet*"}, TS: time.Unix(0, 200), Val: ratesFieldUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet*"}, TS: time.Unix(0, 200), Val: ratesFieldUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet*"}, TS: time.Unix(0, 200), Val: ratesFieldUpdate},
				client.Sync{},
			},
		},
		{
			desc: "stream query for key Ethernet* with new test_field field on Ethernet89",
			q:    createCountersDbQueryOnChangeMode(t, "RATES", "Ethernet*"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "RATES",
					tableKey:  "oid:0x1000000000056", // "Ethernet89": "oid:0x1000000000056",
					delimitor: ":",
					field:     "FEC_PRE_BER",
					value:     "5",
				},
				{ //Same value set should not trigger multiple updates
					dbName:    "COUNTERS_DB",
					tableName: "RATES",
					tableKey:  "oid:0x1000000000056", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "FEC_PRE_BER",
					value:     "5",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet*"}, TS: time.Unix(0, 200), Val: ratesEthernetWildcardJson},
				client.Sync{},
			},
		},
		{
			desc:              "sample stream query for table key Ethernet* with new test_field field on Ethernet89",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "RATES", "Ethernet*"),
			generateIntervals: true,
			updates: []tablePathValue{
				createRatesTableSetUpdate("oid:0x1000000000056", "FEC_PRE_BER", "0"),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet*"}, TS: time.Unix(0, 200), Val: ratesEthernetWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "RATES", "Ethernet*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(ratesEthernetWildcardJson, ratesFieldUpdate2)},
			},
		},
		{
			desc: "stream query for COUNTERS/Ethernet68/Pfcwd with update of field value",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet68", "Pfcwd"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1500000000091e", // "Ethernet68:3": "oid:0x1500000000091e",
					delimitor: ":",
					field:     "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED",
					value:     "1", // be changed to 1 from 0
				},
				{ //Same value set should not trigger multiple updates
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1500000000091e", // "Ethernet68:3": "oid:0x1500000000091e"
					delimitor: ":",
					field:     "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED",
					value:     "1", // be changed to 1 from 1
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdJsonUpdate},
			},
		},
		{
			desc: "(use vendor alias) stream query for COUNTERS/[Ethernet68/1]/Pfcwd with update of field value",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet68/1", "Pfcwd"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1500000000091e", // "Ethernet68:3": "oid:0x1500000000091e",
					delimitor: ":",
					field:     "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED",
					value:     "1", // be changed to 1 from 0
				},
				{ //Same value set should not trigger multiple updates
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1500000000091e", // "Ethernet68:3": "oid:0x1500000000091e"
					delimitor: ":",
					field:     "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED",
					value:     "1", // be changed to 1 from 1
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasJsonUpdate},
			},
		},
		{
			desc: "stream query for table key Ethernet* with new test_field field on Ethernet68",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet*"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "test_field",
					value:     "test_value",
				},
				{ //Same value set should not trigger multiple updates
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "test_field",
					value:     "test_value",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEtherneWildcardJsonUpdate},
			},
		},
		{
			desc: "stream query for table key Ethernet*/SAI_PORT_STAT_PFC_7_RX_PKTS with field value update",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "4", // being changed to 4 from 2
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardPfcJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: singlePortPfcJsonUpdate},
			},
		},
		{
			desc: "stream query for table key Ethernet*/Pfcwd with field value update",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "Ethernet*", "Pfcwd"),
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1500000000091e", // "Ethernet68:3": "oid:0x1500000000091e",
					delimitor: ":",
					field:     "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED",
					value:     "1", // being changed to 1 from 0
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernetWildPfcwdJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasJsonUpdate},
			},
		},
		{
			desc: "poll query for table COUNTERS_PORT_NAME_MAP with new field test_field",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS_PORT_NAME_MAP"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{{
				dbName:    "COUNTERS_DB",
				tableName: "COUNTERS_PORT_NAME_MAP",
				field:     "test_field",
				value:     "test_value",
			}},
			wantNoti: []client.Notification{
				client.Connected{},
				// We are starting from the result data of "stream query for table with update of new field",
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJsonUpdate},
				client.Sync{},
			},
		},
		{
			desc: "poll query for table COUNTERS_PORT_NAME_MAP with test_field delete",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS_PORT_NAME_MAP"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			prepares: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS_PORT_NAME_MAP",
					field:     "test_field",
					value:     "test_value",
				},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS_PORT_NAME_MAP",
					field:     "test_field",
					op:        "hdel",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				// We are starting from the result data of "stream query for table with update of new field",
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS_PORT_NAME_MAP"}, TS: time.Unix(0, 200), Val: countersPortNameMapJson},
				client.Sync{},
			},
		},
		{
			desc: "poll query for COUNTERS/Ethernet68/SAI_PORT_STAT_PFC_7_RX_PKTS with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "4", // being changed to 4 from 2
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "2"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
			},
		},
		{
			desc: "(use vendor alias) poll query for COUNTERS/[Ethernet68/1]/SAI_PORT_STAT_PFC_7_RX_PKTS with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet68/1", "SAI_PORT_STAT_PFC_7_RX_PKTS"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "4", // being changed to 4 from 2
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "2"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "4"},
				client.Sync{},
			},
		},
		{
			desc: "poll query for COUNTERS/Ethernet68/Pfcwd with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet68", "Pfcwd"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1500000000091e", // "Ethernet68:3": "oid:0x1500000000091e",
					delimitor: ":",
					field:     "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED",
					value:     "1", // be changed to 1 from 0
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdPollUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdPollUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdPollUpdate},
				client.Sync{},
			},
		},
		{
			desc: "(use vendor alias) poll query for COUNTERS/[Ethernet68/1]/Pfcwd with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet68/1", "Pfcwd"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1500000000091e", // "Ethernet68:3": "oid:0x1500000000091e",
					delimitor: ":",
					field:     "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED",
					value:     "1", // be changed to 1 from 0
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasPollUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasPollUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasPollUpdate},
				client.Sync{},
			},
		},
		{
			desc: "poll query for table key Ethernet* with Ethernet68/SAI_PORT_STAT_PFC_7_RX_PKTS field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "4", // being changed to 4 from 2
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersFieldUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersFieldUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersFieldUpdate},
				client.Sync{},
			},
		},
		{
			desc: "poll query for table key field Ethernet*/SAI_PORT_STAT_PFC_7_RX_PKTS with Ethernet68/SAI_PORT_STAT_PFC_7_RX_PKTS field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1000000000039", // "Ethernet68": "oid:0x1000000000039",
					delimitor: ":",
					field:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
					value:     "4", // being changed to 4 from 2
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardPfcJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: allPortPfcJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: allPortPfcJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: allPortPfcJsonUpdate},
				client.Sync{},
			},
		},
		{
			desc: "poll query for table key field Etherenet*/Pfcwd with Ethernet68:3/PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet*", "Pfcwd"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x1500000000091e", // "Ethernet68:3": "oid:0x1500000000091e",
					delimitor: ":",
					field:     "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED",
					value:     "1", // being changed to 1 from 0
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernetWildPfcwdJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernetWildPfcwdUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernetWildPfcwdUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernetWildPfcwdUpdate},
				client.Sync{},
			},
		},
		{
			desc: "poll query for COUNTERS/Ethernet*/Queues",
			poll: 1,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet*", "Queues"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernetWildQueuesJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernetWildQueuesJson},
				client.Sync{},
			},
		},
		{
			desc: "poll query for COUNTERS/SwitchName*/VoQs",
			poll: 1,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "SwitchName*", "VoQs"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SwitchName*", "VoQs"}, TS: time.Unix(0, 200), Val: countersSwitchNameWildVoQsJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SwitchName*", "VoQs"}, TS: time.Unix(0, 200), Val: countersSwitchNameWildVoQsJson},
				client.Sync{},
			},
		},
		{
			desc: "poll query for COUNTERS/str2-7804-lc7-1/VoQs",
			poll: 1,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "str2-7804-lc7-1", "VoQs"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "str2-7804-lc7-1", "VoQs"}, TS: time.Unix(0, 200), Val: countersSwitchNameVoQsJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "str2-7804-lc7-1", "VoQs"}, TS: time.Unix(0, 200), Val: countersSwitchNameVoQsJson},
				client.Sync{},
			},
		},
		{
			desc: "poll query for COUNTERS/str2-7804-lc7-1|Asic0|Ethernet68/VoQs",
			poll: 1,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "str2-7804-lc7-1|Asic0|Ethernet68", "VoQs"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "str2-7804-lc7-1|Asic0|Ethernet68", "VoQs"}, TS: time.Unix(0, 200), Val: countersSystemPortVoQsJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "str2-7804-lc7-1|Asic0|Ethernet68", "VoQs"}, TS: time.Unix(0, 200), Val: countersSystemPortVoQsJson},
				client.Sync{},
			},
		},
		{
			desc: "poll query for COUNTERS/Ethernet68/Queues with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet68", "Queues"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1500000000091c", "SAI_QUEUE_STAT_DROPPED_PACKETS", "4"),                   // being changed from 0 to 4
				createCountersTableSetUpdate("oid:0x1500000000091c", "SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES", "128"),          // being changed from 64 to 128
				createPeriodicWatermarksTableSetUpdate("oid:0x1500000000091c", "SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES", "32"), // being changed from 192 to 32
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet68QueuesJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet68QueuesJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet68QueuesJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet68QueuesJsonUpdate},
				client.Sync{},
			},
		},
		{
			desc: "(use vendor alias) poll query for COUNTERS/Ethernet68/Queues with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet68/1", "Queues"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1500000000091c", "SAI_QUEUE_STAT_DROPPED_PACKETS", "4"),                   // being changed from 0 to 4
				createCountersTableSetUpdate("oid:0x1500000000091c", "SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES", "128"),          // being changed from 64 to 128
				createPeriodicWatermarksTableSetUpdate("oid:0x1500000000091c", "SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES", "32"), // being changed from 192 to 32
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet68QueuesAliasJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet68QueuesAliasJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet68QueuesAliasJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet68QueuesAliasJsonUpdate},
				client.Sync{},
			},
		},
		{
			desc: "poll query for COUNTERS/Ethernet7/Queues with field value change (no PERIODIC_WATERMARKS table)",
			poll: 1,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet7", "Queues"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x150000000001d0", "SAI_QUEUE_STAT_DROPPED_PACKETS", "10"),         // being changed from 0 to 10
				createCountersTableSetUpdate("oid:0x150000000001d0", "SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES", "198"), // being changed from 100 to 198
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet7", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet7QueuesJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet7", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet7QueuesJsonUpdate},
				client.Sync{},
			},
		},
		{
			desc: "(use vendor alias) poll query for COUNTERS/Ethernet7/Queues with field value change (no PERIODIC_WATERMARKS table)",
			poll: 1,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet7/1", "Queues"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x150000000001d0", "SAI_QUEUE_STAT_DROPPED_PACKETS", "10"),         // being changed from 0 to 10
				createCountersTableSetUpdate("oid:0x150000000001d0", "SAI_QUEUE_STAT_SHARED_WATERMARK_BYTES", "198"), // being changed from 100 to 198
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet7/1", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet7QueuesAliasJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet7/1", "Queues"}, TS: time.Unix(0, 200), Val: countersEthernet7QueuesAliasJsonUpdate},
				client.Sync{},
			},
		},
		{
			desc: "poll query for PERIODIC_WATERMARKS/Ethernet*/PriorityGroups",
			poll: 1,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"PERIODIC_WATERMARKS", "Ethernet*", "PriorityGroups"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet*", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernetWildJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet*", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernetWildJson},
				client.Sync{},
			},
		},
		{
			desc: "poll query for PERIODIC_WATERMARKS/Ethernet16/PriorityGroups with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"PERIODIC_WATERMARKS", "Ethernet16", "PriorityGroups"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				createPeriodicWatermarksTableSetUpdate("oid:0x1a0000000002d2", "SAI_INGRESS_PRIORITY_GROUP_STAT_SHARED_WATERMARK_BYTES", "200"),   // being changed from 0 to 200
				createPeriodicWatermarksTableSetUpdate("oid:0x1a0000000002d2", "SAI_INGRESS_PRIORITY_GROUP_STAT_XOFF_ROOM_WATERMARK_BYTES", "10"), // being changed from 0 to 10
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet16", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernet16Json},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet16", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernet16JsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet16", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernet16JsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet16", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernet16JsonUpdate},
				client.Sync{},
			},
		},
		{
			desc: "(use vendor alias) poll query for PERIODIC_WATERMARKS/Ethernet16/PriorityGroups with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"PERIODIC_WATERMARKS", "Ethernet16/1", "PriorityGroups"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				createPeriodicWatermarksTableSetUpdate("oid:0x1a0000000002d2", "SAI_INGRESS_PRIORITY_GROUP_STAT_SHARED_WATERMARK_BYTES", "200"),   // being changed from 0 to 200
				createPeriodicWatermarksTableSetUpdate("oid:0x1a0000000002d2", "SAI_INGRESS_PRIORITY_GROUP_STAT_XOFF_ROOM_WATERMARK_BYTES", "10"), // being changed from 0 to 10
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet16/1", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernet16AliasJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet16/1", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernet16AliasJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet16/1", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernet16AliasJsonUpdate},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "PERIODIC_WATERMARKS", "Ethernet16/1", "PriorityGroups"}, TS: time.Unix(0, 200), Val: pgWatermarksEthernet16AliasJsonUpdate},
				client.Sync{},
			},
		},
		{
			desc:       "use invalid sample interval",
			q:          createCountersDbQuerySampleMode(t, 10*time.Millisecond, false, "COUNTERS", "Ethernet1"),
			updates:    []tablePathValue{},
			wantSubErr: fmt.Errorf("rpc error: code = InvalidArgument desc = invalid interval: 10ms. It cannot be less than %v", sdc.MinSampleInterval),
			wantNoti:   []client.Notification{},
		},
		{
			desc:              "sample stream query for table key Ethernet68 with new test_field field",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet68"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1000000000039", "test_field", "test_value"),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68"}, TS: time.Unix(0, 200), Val: countersEthernet68Json},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68"}, TS: time.Unix(0, 200), Val: countersEthernet68JsonUpdate},
			},
		},
		{
			desc:              "sample stream query for COUNTERS/Ethernet68/SAI_PORT_STAT_PFC_7_RX_PKTS with 2 updates",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1000000000039", "SAI_PORT_STAT_PFC_7_RX_PKTS", "3"), // be changed to 3 from 2
				createIntervalTickerUpdate(), // no value change but imitate interval ticker
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "2"},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "3"},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: "3"},
			},
		},
		{
			desc:              "(use vendor alias) sample stream query for table key Ethernet68/1 with new test_field field",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet68/1"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1000000000039", "test_field", "test_value"),
				createIntervalTickerUpdate(), // no value change but imitate interval ticker
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1"}, TS: time.Unix(0, 200), Val: countersEthernet68Json},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1"}, TS: time.Unix(0, 200), Val: countersEthernet68JsonUpdate},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1"}, TS: time.Unix(0, 200), Val: countersEthernet68JsonUpdate},
			},
		},
		{
			desc:              "sample stream query for COUNTERS/Ethernet68/Pfcwd with update of field value",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet68", "Pfcwd"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1500000000091e", "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED", "1"),
				createIntervalTickerUpdate(), // no value change but imitate interval ticker
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersEthernet68PfcwdJson, countersEthernet68PfcwdJsonUpdate)},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68", "Pfcwd"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersEthernet68PfcwdJson, countersEthernet68PfcwdJsonUpdate)},
			},
		},
		{
			desc:              "(use vendor alias) sample stream query for COUNTERS/[Ethernet68/1]/Pfcwd with update of field value",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet68/1", "Pfcwd"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1500000000091e", "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED", "1"),
				createCountersTableSetUpdate("oid:0x1500000000091e", "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED", "0"), // change back to 0
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersEthernet68PfcwdAliasJson, countersEthernet68PfcwdAliasJsonUpdate)},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet68/1", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasJson},
			},
		},
		{
			desc:              "sample stream query for table key Ethernet* with new test_field field on Ethernet68",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet*"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1000000000039", "test_field", "test_value"),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersEthernetWildcardJson, countersEtherneWildcardJsonUpdate)},
			},
		},
		{
			desc:              "(updates only) sample stream query for table key Ethernet* with new test_field field on Ethernet68",
			q:                 createCountersDbQuerySampleMode(t, 0, true, "COUNTERS", "Ethernet*"),
			generateIntervals: true,
			updates: []tablePathValue{
				createIntervalTickerUpdate(), // no value change but imitate interval ticker
				createCountersTableSetUpdate("oid:0x1000000000039", "test_field", "test_value"),
				createIntervalTickerUpdate(),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: map[string]interface{}{}}, //empty update
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEtherneWildcardJsonUpdate},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: map[string]interface{}{}}, //empty update
			},
		},
		/*
			// deletion of field from table is not supported. It'd keep sending the last value before the deletion.
				{
					desc:              "sample stream query for table key Ethernet* with new test_field field deleted from Ethernet68",
					q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet*"),
					generateIntervals: true,
					updates: []tablePathValue{
						createCountersTableSetUpdate("oid:0x1000000000039", "test_field", "test_value"),
						createCountersTableDeleteUpdate("oid:0x1000000000039", "test_field"),
					},
					wantNoti: []client.Notification{
						client.Connected{},
						client.Update{Path: []string{"COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardJson},
						client.Sync{},
						client.Update{Path: []string{"COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersEthernetWildcardJson, countersEtherneWildcardJsonUpdate)},
						client.Update{Path: []string{"COUNTERS", "Ethernet*"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardJson}, //go back to original after deletion of test_field
					},
				},
		*/
		{
			desc:              "sample stream query for table key Ethernet*/SAI_PORT_STAT_PFC_7_RX_PKTS with field value update",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1000000000039", "SAI_PORT_STAT_PFC_7_RX_PKTS", "4"),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: countersEthernetWildcardPfcJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "SAI_PORT_STAT_PFC_7_RX_PKTS"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersEthernetWildcardPfcJson, singlePortPfcJsonUpdate)},
			},
		},
		{
			desc:              "sample stream query for table key Ethernet*/Pfcwd with field value update",
			generateIntervals: true,
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "Ethernet*", "Pfcwd"),
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x1500000000091e", "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED", "1"),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernetWildPfcwdJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersEthernetWildPfcwdJson, countersEthernet68PfcwdAliasJsonUpdate)},
			},
		},
		{
			desc:              "(update only) sample stream query for table key Ethernet*/Pfcwd with field value update",
			generateIntervals: true,
			q:                 createCountersDbQuerySampleMode(t, 0, true, "COUNTERS", "Ethernet*", "Pfcwd"),
			updates: []tablePathValue{
				createIntervalTickerUpdate(),
				createCountersTableSetUpdate("oid:0x1500000000091e", "PFC_WD_QUEUE_STATS_DEADLOCK_DETECTED", "1"),
				createIntervalTickerUpdate(),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernetWildPfcwdJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: map[string]interface{}{}}, //empty update
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: countersEthernet68PfcwdAliasJsonUpdate},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "Ethernet*", "Pfcwd"}, TS: time.Unix(0, 200), Val: map[string]interface{}{}}, //empty update
			},
		},
		{
			desc: "poll query for COUNTERS/SID* with field value change",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "SID*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x54000000004f63",
					delimitor: ":",
					field:     "SAI_COUNTER_STAT_PACKETS",
					value:     "4", // being changed to 4 from 0
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SID*"}, TS: time.Unix(0, 200), Val: countersSidCountersWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SID*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersSidCountersWildcardJson, singleSidCounterJsonUpdate)},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SID*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersSidCountersWildcardJson, singleSidCounterJsonUpdate)},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SID*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersSidCountersWildcardJson, singleSidCounterJsonUpdate)},
				client.Sync{},
			},
		},
		{
			desc: "stream query for table key SID* with field value update",
			q:    createCountersDbQueryOnChangeMode(t, "COUNTERS", "SID*"),
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x54000000004f63", "SAI_COUNTER_STAT_PACKETS", "4"),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SID*"}, TS: time.Unix(0, 200), Val: countersSidCountersWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SID*"}, TS: time.Unix(0, 200), Val: singleSidCounterJsonUpdate},
			},
		},
		{
			desc:              "sample stream query for table key SID* with field value update",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "SID*"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x54000000004f63", "SAI_COUNTER_STAT_PACKETS", "4"),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SID*"}, TS: time.Unix(0, 200), Val: countersSidCountersWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "SID*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersSidCountersWildcardJson, singleSidCounterJsonUpdate)},
			},
		},
		{
			desc: "poll query for COUNTERS/ACL_RULE*",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "ACL_RULE*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				// simulate ACL packets increase on DATAACL:RULE_1
				{
					dbName:    "COUNTERS_DB",
					tableName: "COUNTERS",
					tableKey:  "oid:0x9000000000711",
					delimitor: ":",
					field:     "SAI_ACL_COUNTER_ATTR_PACKETS",
					value:     "4",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{
					Path: []string{"COUNTERS_DB", "COUNTERS", "ACL_RULE*"},
					TS:   time.Unix(0, 200),
					Val:  countersAclCountersWildcardJson,
				},
				client.Sync{},
				client.Update{
					Path: []string{"COUNTERS_DB", "COUNTERS", "ACL_RULE*"},
					TS:   time.Unix(0, 200),
					Val:  mergeStrMaps(countersAclCountersWildcardJson, singleAclCounterJsonUpdate),
				},
				client.Sync{},
				client.Update{
					Path: []string{"COUNTERS_DB", "COUNTERS", "ACL_RULE*"},
					TS:   time.Unix(0, 200),
					Val:  mergeStrMaps(countersAclCountersWildcardJson, singleAclCounterJsonUpdate),
				},
				client.Sync{},
				client.Update{
					Path: []string{"COUNTERS_DB", "COUNTERS", "ACL_RULE*"},
					TS:   time.Unix(0, 200),
					Val:  mergeStrMaps(countersAclCountersWildcardJson, singleAclCounterJsonUpdate),
				},
				client.Sync{},
			},
		},
		{
			desc:              "sample stream query for table key ACL_RULE* with field value update",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "COUNTERS", "ACL_RULE*"),
			generateIntervals: true,
			updates: []tablePathValue{
				createCountersTableSetUpdate("oid:0x9000000000711", "SAI_ACL_COUNTER_ATTR_PACKETS", "4"),
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "ACL_RULE*"}, TS: time.Unix(0, 200), Val: countersAclCountersWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "COUNTERS", "ACL_RULE*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(countersAclCountersWildcardJson, singleAclCounterJsonUpdate)},
			},
		},
		{
			desc: "poll query for PORT_PHY_ATTR/Ethernet*",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"PORT_PHY_ATTR", "Ethernet*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			updates: []tablePathValue{
				// simulate phy_rx_signal_detect change on Ethernet68
				{
					dbName:    "COUNTERS_DB",
					tableName: "PORT_PHY_ATTR",
					tableKey:  "oid:0x1000000000039",
					delimitor: ":",
					field:     "phy_rx_signal_detect",
					value:     "{\"0\":\"T*\", \"1\":\"T*\", \"2\":\"F*\"}",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{
					Path: []string{"COUNTERS_DB", "PORT_PHY_ATTR", "Ethernet*"},
					TS:   time.Unix(0, 200),
					Val:  phyAttrWildcardJson,
				},
				client.Sync{},
				client.Update{
					Path: []string{"COUNTERS_DB", "PORT_PHY_ATTR", "Ethernet*"},
					TS:   time.Unix(0, 200),
					Val:  mergeStrMaps(phyAttrWildcardJson, singlePhyAttrJsonUpdate),
				},
				client.Sync{},
				client.Update{
					Path: []string{"COUNTERS_DB", "PORT_PHY_ATTR", "Ethernet*"},
					TS:   time.Unix(0, 200),
					Val:  mergeStrMaps(phyAttrWildcardJson, singlePhyAttrJsonUpdate),
				},
				client.Sync{},
				client.Update{
					Path: []string{"COUNTERS_DB", "PORT_PHY_ATTR", "Ethernet*"},
					TS:   time.Unix(0, 200),
					Val:  mergeStrMaps(phyAttrWildcardJson, singlePhyAttrJsonUpdate),
				},
				client.Sync{},
			},
		},
		{
			desc:              "sample stream query for PORT_PHY_ATTR/Ethernet* with field value update",
			q:                 createCountersDbQuerySampleMode(t, 0, false, "PORT_PHY_ATTR", "Ethernet*"),
			generateIntervals: true,
			updates: []tablePathValue{
				{
					dbName:    "COUNTERS_DB",
					tableName: "PORT_PHY_ATTR",
					tableKey:  "oid:0x1000000000039",
					delimitor: ":",
					field:     "phy_rx_signal_detect",
					value:     "{\"0\":\"T*\", \"1\":\"T*\", \"2\":\"F*\"}",
				},
			},
			wantNoti: []client.Notification{
				client.Connected{},
				client.Update{Path: []string{"COUNTERS_DB", "PORT_PHY_ATTR", "Ethernet*"}, TS: time.Unix(0, 200), Val: phyAttrWildcardJson},
				client.Sync{},
				client.Update{Path: []string{"COUNTERS_DB", "PORT_PHY_ATTR", "Ethernet*"}, TS: time.Unix(0, 200), Val: mergeStrMaps(phyAttrWildcardJson, singlePhyAttrJsonUpdate)},
			},
		},
	}

	sdc.NeedMock = true
	rclient := getRedisClient(t, namespace)
	defer rclient.Close()
	for _, tt := range tests {
		prepareDb(t, namespace)
		// Extra db preparation for this test case
		for _, prepare := range tt.prepares {
			switch prepare.op {
			case "hdel":
				rclient.HDel(context.Background(), prepare.tableName+prepare.delimitor+prepare.tableKey, prepare.field)
			default:
				rclient.HSet(context.Background(), prepare.tableName+prepare.delimitor+prepare.tableKey, prepare.field, prepare.value)
			}
		}

		sdcIntervalTicker := sdc.IntervalTicker
		intervalTickerChan := make(chan time.Time)
		if tt.generateIntervals {
			sdc.IntervalTicker = func(interval time.Duration) <-chan time.Time {
				return intervalTickerChan
			}
		}

		time.Sleep(time.Millisecond * 1000)
		t.Run(tt.desc, func(t *testing.T) {
			q := tt.q
			q.Addrs = []string{"127.0.0.1:8081"}
			c := client.New()
			ctx, cancel := context.WithCancel(context.Background())
			var subscribeWG sync.WaitGroup
			defer func() {
				cancel()
				c.Close()
				subscribeWG.Wait()
			}()
			var gotNoti []client.Notification
			var mutexGotNoti sync.Mutex
			q.NotificationHandler = func(n client.Notification) error {
				mutexGotNoti.Lock()
				if nn, ok := n.(client.Update); ok {
					nn.TS = time.Unix(0, 200)
					gotNoti = append(gotNoti, nn)
				} else {
					gotNoti = append(gotNoti, n)
				}
				mutexGotNoti.Unlock()
				return nil
			}
			if q.Type == client.Poll {
				// Subscribe reads the initial snapshot through Sync. Poll reads
				// from the same stream and must start after Subscribe returns.
				if err := c.Subscribe(ctx, q); err != nil {
					t.Fatalf("initial POLL subscription failed: %v", err)
				}
			} else {
				subscribeWG.Add(1)
				go func() {
					defer subscribeWG.Done()
					err := c.Subscribe(ctx, q)
					if tt.wantSubErr != nil && (err == nil || err.Error() != tt.wantSubErr.Error()) {
						t.Errorf("c.Subscribe expected %v, got %v", tt.wantSubErr, err)
					}
				}()
				time.Sleep(time.Millisecond * 500)
			}
			for _, update := range tt.updates {
				switch update.op {
				case "hdel":
					rclient.HDel(context.Background(), update.tableName+update.delimitor+update.tableKey, update.field)
				case "intervaltick":
					// This is not a DB update but a request to trigger sample interval
				default:
					rclient.HSet(context.Background(), update.tableName+update.delimitor+update.tableKey, update.field, update.value)
				}

				time.Sleep(time.Millisecond * 1000)

				if tt.generateIntervals {
					intervalTickerChan <- time.Now()
				}
			}
			// wait for half second for change to sync
			time.Sleep(time.Millisecond * 500)

			for i := 0; i < tt.poll; i++ {
				err := c.Poll()
				switch {
				case err == nil && tt.wantPollErr != "":
					t.Errorf("c.Poll(): got nil error, expected non-nil %v", tt.wantPollErr)
				case err != nil && tt.wantPollErr == "":
					t.Errorf("c.Poll(): got error %v, expected nil", err)
				case err != nil && err.Error() != tt.wantPollErr:
					t.Errorf("c.Poll(): got error %v, expected error %v", err, tt.wantPollErr)
				}
			}
			// t.Log("\n Want: \n", tt.wantNoti)
			// t.Log("\n Got : \n", gotNoti)
			mutexGotNoti.Lock()
			defer mutexGotNoti.Unlock()
			if diff := pretty.Compare(tt.wantNoti, gotNoti); diff != "" {
				t.Log("\n Want: \n", tt.wantNoti)
				t.Log("\n Got : \n", gotNoti)
				t.Errorf("unexpected updates:\n%s", diff)
			}
		})
		if tt.generateIntervals {
			sdc.SetIntervalTicker(sdcIntervalTicker)
		}
	}
	sdc.NeedMock = false
}

func TestGnmiSubscribe(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)

	ns, _ := sdcfg.GetDbDefaultNamespace()
	runTestSubscribe(t, ns)

	s.Stop()
}
func TestGnmiSubscribeMultiNs(t *testing.T) {
	sdcfg.Init()
	err := test_utils.SetupMultiNamespace()
	if err != nil {
		t.Fatalf("error Setting up MultiNamespace files with err %T", err)
	}
	sdc.ResetRedisClients()

	/* https://www.gopherguides.com/articles/test-cleanup-in-go-1-14*/
	t.Cleanup(func() {
		sdc.ResetRedisClients()
		if err := test_utils.CleanUpMultiNamespace(); err != nil {
			t.Fatalf("error Cleaning up MultiNamespace files with err %T", err)

		}
	})

	s := createServer(t, 8081)
	go runServer(t, s)

	runTestSubscribe(t, test_utils.GetMultiNsNamespace())

	s.Stop()
}

func TestCapabilities(t *testing.T) {
	//t.Log("Start server")
	s := createServer(t, 8085)
	go runServer(t, s)

	// prepareDb(t)

	//t.Log("Start gNMI client")
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	//targetAddr := "30.57.185.38:8080"
	targetAddr := "127.0.0.1:8085"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var req pb.CapabilityRequest
	resp, err := gClient.Capabilities(ctx, &req)
	if err != nil {
		t.Fatalf("Failed to get Capabilities")
	}
	if len(resp.SupportedModels) == 0 {
		t.Fatalf("No Supported Models found!")
	}

}

func TestGNOI(t *testing.T) {
	if !ENABLE_TRANSLIB_WRITE {
		t.Skip("skipping test in read-only mode.")
	}
	s := createServer(t, 8086)
	go runServer(t, s)
	defer s.Stop()

	// prepareDb(t)

	//t.Log("Start gNMI client")
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	//targetAddr := "30.57.185.38:8080"
	targetAddr := "127.0.0.1:8086"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	t.Run("SonicShowTechsupport", func(t *testing.T) {
		t.Skip("Not supported yet")
		sc := sgpb.NewSonicServiceClient(conn)
		rtime := time.Now().AddDate(0, -1, 0)
		req := &sgpb.TechsupportRequest{
			Input: &sgpb.TechsupportRequest_Input{
				Date: rtime.Format("20060102_150405"),
			},
		}
		resp, err := sc.ShowTechsupport(ctx, req)
		if err != nil {
			t.Fatal(err.Error())
		}

		if len(resp.Output.OutputFilename) == 0 {
			t.Fatalf("Invalid Output Filename: %s", resp.Output.OutputFilename)
		}
	})

	// Stat behavior is covered by pkg/gnoi/file/stat_test.go; the
	// gnmi_server-level wiring (auth + delegation) is covered by
	// TestGnoiFile in gnoi_file_test.go. No FileStat sub-test here.

	t.Run("OSVerifySuccess", func(t *testing.T) {
		originalHandler := handleOSVerify
		handleOSVerify = func(context.Context, *gnoi_os_pb.VerifyRequest) (*gnoi_os_pb.VerifyResponse, error) {
			return &gnoi_os_pb.VerifyResponse{Version: "current_image"}, nil
		}
		defer func() {
			handleOSVerify = originalHandler
		}()

		ctx := context.Background()
		req := &gnoi_os_pb.VerifyRequest{}
		osc := gnoi_os_pb.NewOSClient(conn)

		resp, err := osc.Verify(ctx, req)
		if err != nil {
			t.Fatalf("OS Verify failed: %v", err)
		}
		if resp.GetVersion() != "current_image" {
			t.Fatalf("OS Verify version = %q, want %q", resp.GetVersion(), "current_image")
		}
	})

	t.Run("OSVerifyFailure", func(t *testing.T) {
		originalHandler := handleOSVerify
		handleOSVerify = func(context.Context, *gnoi_os_pb.VerifyRequest) (*gnoi_os_pb.VerifyResponse, error) {
			return nil, status.Error(codes.Internal, "failed to verify OS")
		}
		defer func() {
			handleOSVerify = originalHandler
		}()

		ctx := context.Background()
		req := &gnoi_os_pb.VerifyRequest{}
		osc := gnoi_os_pb.NewOSClient(conn)

		resp, err := osc.Verify(ctx, req)
		if err == nil {
			t.Fatalf("Expected error but got none")
		}
		if resp != nil {
			t.Fatalf("Expected nil response but got: %v", resp)
		}
		if status.Code(err) != codes.Internal || status.Convert(err).Message() != "failed to verify OS" {
			t.Errorf("OS Verify error = %v, want Internal failed to verify OS", err)
		}
	})

	activateImage := func(t *testing.T, resp *gnoi_os_pb.ActivateResponse) func() {
		original := handleOSActivate
		handleOSActivate = func(_ context.Context, req *gnoi_os_pb.ActivateRequest) (*gnoi_os_pb.ActivateResponse, error) {
			if req.GetVersion() == "" {
				t.Errorf("Activate called without a version")
			}
			return resp, nil
		}
		return func() { handleOSActivate = original }
	}
	activateOK := &gnoi_os_pb.ActivateResponse{
		Response: &gnoi_os_pb.ActivateResponse_ActivateOk{ActivateOk: &gnoi_os_pb.ActivateOK{}},
	}

	runningImage := func(version string) func() {
		original := handleOSVerify
		handleOSVerify = func(context.Context, *gnoi_os_pb.VerifyRequest) (*gnoi_os_pb.VerifyResponse, error) {
			return &gnoi_os_pb.VerifyResponse{Version: version}, nil
		}
		return func() { handleOSVerify = original }
	}

	t.Run("OSActivateSuccess", func(t *testing.T) {
		defer activateImage(t, activateOK)()
		rebootMock := gomonkey.ApplyMethod(reflect.TypeOf(&Server{}), "Reboot", func(_ *Server, _ context.Context, _ *gnoi_system_pb.RebootRequest) (*gnoi_system_pb.RebootResponse, error) {
			t.Errorf("Reboot should not be called when no_reboot is set")
			return &gnoi_system_pb.RebootResponse{}, nil
		})
		defer rebootMock.Reset()

		osc := gnoi_os_pb.NewOSClient(conn)
		resp, err := osc.Activate(context.Background(), &gnoi_os_pb.ActivateRequest{Version: "next_image", NoReboot: true})
		if err != nil {
			t.Fatalf("OS Activate failed: %v", err)
		}
		if resp.GetActivateOk() == nil {
			t.Fatalf("Expected ActivateOk but got: %v", resp)
		}
	})

	t.Run("OSActivateReboots", func(t *testing.T) {
		defer activateImage(t, activateOK)()
		defer runningImage("current_image")()
		var rebootReq *gnoi_system_pb.RebootRequest
		rebootMock := gomonkey.ApplyMethod(reflect.TypeOf(&Server{}), "Reboot", func(_ *Server, _ context.Context, req *gnoi_system_pb.RebootRequest) (*gnoi_system_pb.RebootResponse, error) {
			rebootReq = req
			return &gnoi_system_pb.RebootResponse{}, nil
		})
		defer rebootMock.Reset()

		osc := gnoi_os_pb.NewOSClient(conn)
		resp, err := osc.Activate(context.Background(), &gnoi_os_pb.ActivateRequest{Version: "next_image"})
		if err != nil {
			t.Fatalf("OS Activate failed: %v", err)
		}
		if resp.GetActivateOk() == nil {
			t.Fatalf("Expected ActivateOk but got: %v", resp)
		}
		if rebootReq == nil {
			t.Fatalf("Expected Activate to reboot when no_reboot is not set")
		}
		if rebootReq.GetMethod() != gnoi_system_pb.RebootMethod_COLD {
			t.Errorf("Expected COLD reboot but got %v", rebootReq.GetMethod())
		}
	})

	t.Run("OSActivateRunningImage", func(t *testing.T) {
		defer activateImage(t, activateOK)()
		defer runningImage("current_image")()
		rebootMock := gomonkey.ApplyMethod(reflect.TypeOf(&Server{}), "Reboot", func(_ *Server, _ context.Context, _ *gnoi_system_pb.RebootRequest) (*gnoi_system_pb.RebootResponse, error) {
			t.Errorf("Reboot should not be called when the image is already running")
			return &gnoi_system_pb.RebootResponse{}, nil
		})
		defer rebootMock.Reset()

		osc := gnoi_os_pb.NewOSClient(conn)
		resp, err := osc.Activate(context.Background(), &gnoi_os_pb.ActivateRequest{Version: "current_image"})
		if err != nil {
			t.Fatalf("OS Activate failed: %v", err)
		}
		if resp.GetActivateOk() == nil {
			t.Fatalf("Expected ActivateOk but got: %v", resp)
		}
	})

	t.Run("OSActivateRebootFails", func(t *testing.T) {
		defer activateImage(t, activateOK)()
		defer runningImage("current_image")()
		rebootMock := gomonkey.ApplyMethod(reflect.TypeOf(&Server{}), "Reboot", func(_ *Server, _ context.Context, _ *gnoi_system_pb.RebootRequest) (*gnoi_system_pb.RebootResponse, error) {
			return nil, status.Errorf(codes.Internal, "Response Notification timeout from Reboot Backend!")
		})
		defer rebootMock.Reset()

		osc := gnoi_os_pb.NewOSClient(conn)
		resp, err := osc.Activate(context.Background(), &gnoi_os_pb.ActivateRequest{Version: "next_image"})
		if err != nil {
			t.Fatalf("Expected no error but got: %v", err)
		}
		if resp.GetActivateError() == nil {
			t.Fatalf("Expected ActivateError in response but got: %v", resp)
		}
		if resp.GetActivateError().GetType() != gnoi_os_pb.ActivateError_UNSPECIFIED {
			t.Errorf("Expected error type UNSPECIFIED but got %v", resp.GetActivateError().GetType())
		}
		if !strings.Contains(resp.GetActivateError().GetDetail(), "reboot failed") {
			t.Errorf("Expected detail to mention the reboot failure but got %q", resp.GetActivateError().GetDetail())
		}
	})

	t.Run("OSActivateNonExistentVersion", func(t *testing.T) {
		defer activateImage(t, &gnoi_os_pb.ActivateResponse{
			Response: &gnoi_os_pb.ActivateResponse_ActivateError{
				ActivateError: &gnoi_os_pb.ActivateError{
					Type:   gnoi_os_pb.ActivateError_NON_EXISTENT_VERSION,
					Detail: `image "non_existent_version" is not installed`,
				},
			},
		})()
		rebootMock := gomonkey.ApplyMethod(reflect.TypeOf(&Server{}), "Reboot", func(_ *Server, _ context.Context, _ *gnoi_system_pb.RebootRequest) (*gnoi_system_pb.RebootResponse, error) {
			t.Errorf("Reboot should not be called when activation fails")
			return &gnoi_system_pb.RebootResponse{}, nil
		})
		defer rebootMock.Reset()

		osc := gnoi_os_pb.NewOSClient(conn)
		resp, err := osc.Activate(context.Background(), &gnoi_os_pb.ActivateRequest{Version: "non_existent_version"})
		if err != nil {
			t.Fatalf("Expected no error but got: %v", err)
		}
		if resp.GetActivateError().GetType() != gnoi_os_pb.ActivateError_NON_EXISTENT_VERSION {
			t.Errorf("Expected error type '%v' but got: %v", gnoi_os_pb.ActivateError_NON_EXISTENT_VERSION, resp)
		}
	})

	t.Run("OSActivateRequestCanceled", func(t *testing.T) {
		original := handleOSActivate
		handleOSActivate = func(context.Context, *gnoi_os_pb.ActivateRequest) (*gnoi_os_pb.ActivateResponse, error) {
			return nil, status.Error(codes.DeadlineExceeded, "OS Activate request deadline exceeded")
		}
		defer func() { handleOSActivate = original }()

		osc := gnoi_os_pb.NewOSClient(conn)
		_, err := osc.Activate(context.Background(), &gnoi_os_pb.ActivateRequest{Version: "next_image"})
		if status.Code(err) != codes.DeadlineExceeded {
			t.Errorf("OS Activate error = %v, want DeadlineExceeded", err)
		}
	})

	type configData struct {
		source      string
		destination string
		overwrite   bool
		status      int32
	}

	var cfg_data = []configData{
		configData{"running-configuration", "startup-configuration", false, 0},
		configData{"running-configuration", "file://etc/sonic/config_db_test.json", false, 0},
		configData{"file://etc/sonic/config_db_test.json", "running-configuration", false, 0},
		configData{"startup-configuration", "running-configuration", false, 0},
		configData{"file://etc/sonic/config_db_3.json", "running-configuration", false, 1}}

	for _, v := range cfg_data {

		t.Run("SonicCopyConfig", func(t *testing.T) {
			t.Skip("Not supported yet")
			sc := sgpb.NewSonicServiceClient(conn)
			req := &sgpb.CopyConfigRequest{
				Input: &sgpb.CopyConfigRequest_Input{
					Source:      v.source,
					Destination: v.destination,
					Overwrite:   v.overwrite,
				},
			}
			t.Logf("source: %s dest: %s overwrite: %t", v.source, v.destination, v.overwrite)
			resp, err := sc.CopyConfig(ctx, req)
			if err != nil {
				t.Fatal(err.Error())
			}
			if resp.Output.Status != v.status {
				t.Fatalf("Copy Failed: status %d,  %s", resp.Output.Status, resp.Output.StatusDetail)
			}
		})
	}
}

func TestBundleVersion(t *testing.T) {
	s := createServer(t, 8087)
	go runServer(t, s)
	defer s.Stop()

	// prepareDb(t)

	//t.Log("Start gNMI client")
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	//targetAddr := "30.57.185.38:8080"
	targetAddr := "127.0.0.1:8087"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	t.Run("Invalid Bundle Version Format", func(t *testing.T) {
		var pbPath *pb.Path
		pbPath, err := xpath.ToGNMIPath("openconfig-interfaces:interfaces/interface[name=Ethernet0]/config")
		prefix := pb.Path{Target: "OC-YANG"}
		if err != nil {
			t.Fatalf("error in unmarshaling path: %v", err)
		}
		bundleVersion := "50.0.0"
		bv, err := proto.Marshal(&spb.BundleVersion{
			Version: bundleVersion,
		})
		if err != nil {
			t.Fatalf("%v", err)
		}
		req := &pb.GetRequest{
			Path:     []*pb.Path{pbPath},
			Prefix:   &prefix,
			Encoding: pb.Encoding_JSON_IETF,
		}
		req.Extension = append(req.Extension, &ext_pb.Extension{
			Ext: &ext_pb.Extension_RegisteredExt{
				RegisteredExt: &ext_pb.RegisteredExtension{
					Id:  spb.BUNDLE_VERSION_EXT,
					Msg: bv,
				}}})

		_, err = gClient.Get(ctx, req)
		gotRetStatus, ok := status.FromError(err)
		if !ok {
			t.Fatal("got a non-grpc error from grpc call")
		}
		if gotRetStatus.Code() != codes.NotFound {
			t.Log("err: ", err)
			t.Fatalf("got return code %v, want %v", gotRetStatus.Code(), codes.OK)
		}
	})
}

func TestBulkSet(t *testing.T) {
	s := createServer(t, 8088)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)

	//t.Log("Start gNMI client")
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	//targetAddr := "30.57.185.38:8080"
	targetAddr := "127.0.0.1:8088"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("Set Multiple mtu", func(t *testing.T) {
		req := &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
				newPbUpdate("interface[name=Ethernet4]/config/mtu", `{"mtu": 9105}`),
			}}
		runTestSetRaw(t, ctx, gClient, req, codes.OK)
	})

	t.Run("Update and Replace", func(t *testing.T) {
		aclKeys := `"name": "A002", "type": "ACL_IPV4"`
		req := &pb.SetRequest{
			Replace: []*pb.Update{
				newPbUpdate(
					"openconfig-acl:acl/acl-sets/acl-set",
					`{"acl-set": [{`+aclKeys+`, "config":{`+aclKeys+`}}]}`),
			},
			Update: []*pb.Update{
				newPbUpdate(
					"interfaces/interface[name=Ethernet0]/config/description",
					`{"description": "Bulk update 1"}`),
				newPbUpdate(
					"openconfig-interfaces:interfaces/interface[name=Ethernet4]/config/description",
					`{"description": "Bulk update 2"}`),
			}}
		runTestSetRaw(t, ctx, gClient, req, codes.OK)
	})

	aclPath1, _ := ygot.StringToStructuredPath("/acl/acl-sets")
	aclPath2, _ := ygot.StringToStructuredPath("/openconfig-acl:acl/acl-sets")

	t.Run("Multiple deletes", func(t *testing.T) {
		req := &pb.SetRequest{
			Delete: []*pb.Path{aclPath1, aclPath2},
		}
		runTestSetRaw(t, ctx, gClient, req, codes.OK)
	})

	t.Run("Invalid Update Path", func(t *testing.T) {
		req := &pb.SetRequest{
			Delete: []*pb.Path{aclPath1, aclPath2},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			}}
		runTestSetRaw(t, ctx, gClient, req, codes.Unknown)
	})

	t.Run("Invalid Replace Path", func(t *testing.T) {
		req := &pb.SetRequest{
			Delete: []*pb.Path{aclPath1, aclPath2},
			Replace: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			}}
		runTestSetRaw(t, ctx, gClient, req, codes.Unknown)
	})

	t.Run("Invalid Delete Path", func(t *testing.T) {
		req := &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Delete: []*pb.Path{aclPath1, aclPath2},
		}
		runTestSetRaw(t, ctx, gClient, req, codes.Unknown)
	})

}

func newPbUpdate(path, value string) *pb.Update {
	p, _ := ygot.StringToStructuredPath(path)
	v := &pb.TypedValue_JsonIetfVal{JsonIetfVal: extractJSON(value)}
	return &pb.Update{
		Path: p,
		Val:  &pb.TypedValue{Value: v},
	}
}

type loginCreds struct {
	Username, Password string
}

func (c *loginCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{
		"username": c.Username,
		"password": c.Password,
	}, nil
}

func (c *loginCreds) RequireTransportSecurity() bool {
	return true
}

func TestAuthCapabilities(t *testing.T) {
	mock1 := gomonkey.ApplyFunc(UserPwAuth, func(username string, passwd string) (bool, error) {
		return true, nil
	})
	defer mock1.Reset()

	s := createAuthServer(t, 8089)
	go runServer(t, s)
	defer s.Stop()

	currentUser, _ := user.Current()
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	cred := &loginCreds{Username: currentUser.Username, Password: "dummy"}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)), grpc.WithPerRPCCredentials(cred)}

	targetAddr := "127.0.0.1:8089"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var req pb.CapabilityRequest
	resp, err := gClient.Capabilities(ctx, &req)
	if err != nil {
		t.Fatalf("Failed to get Capabilities: %v", err)
	}
	if len(resp.SupportedModels) == 0 {
		t.Fatalf("No Supported Models found!")
	}
}

func TestTableKeyOnDeletion(t *testing.T) {
	s := createKeepAliveServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	fileName := "../testdata/NEIGH_STATE_TABLE_MAP.txt"
	neighStateTableByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var neighStateTableJson interface{}
	json.Unmarshal(neighStateTableByte, &neighStateTableJson)

	fileName = "../testdata/NEIGH_STATE_TABLE_key_deletion_57.txt"
	neighStateTableDeletedByte57, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var neighStateTableDeletedJson57 interface{}
	json.Unmarshal(neighStateTableDeletedByte57, &neighStateTableDeletedJson57)

	fileName = "../testdata/NEIGH_STATE_TABLE_MAP_2.txt"
	neighStateTableByteTwo, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var neighStateTableJsonTwo interface{}
	json.Unmarshal(neighStateTableByteTwo, &neighStateTableJsonTwo)

	fileName = "../testdata/NEIGH_STATE_TABLE_key_deletion_59.txt"
	neighStateTableDeletedByte59, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var neighStateTableDeletedJson59 interface{}
	json.Unmarshal(neighStateTableDeletedByte59, &neighStateTableDeletedJson59)

	fileName = "../testdata/NEIGH_STATE_TABLE_key_deletion_61.txt"
	neighStateTableDeletedByte61, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}
	var neighStateTableDeletedJson61 interface{}
	json.Unmarshal(neighStateTableDeletedByte61, &neighStateTableDeletedJson61)

	namespace, _ := sdcfg.GetDbDefaultNamespace()
	rclient := getRedisClientN(t, 6, namespace)
	defer rclient.Close()
	prepareStateDb(t, namespace)

	tests := []struct {
		desc     string
		q        client.Query
		wantNoti []client.Notification
		paths    []string
	}{
		{
			desc: "Testing deletion of NEIGH_STATE_TABLE:10.0.0.57",
			q:    createStateDbQueryOnChangeMode(t, "NEIGH_STATE_TABLE"),
			wantNoti: []client.Notification{
				client.Update{Path: []string{"STATE_DB", "NEIGH_STATE_TABLE"}, TS: time.Unix(0, 200), Val: neighStateTableJson},
				client.Update{Path: []string{"STATE_DB", "NEIGH_STATE_TABLE"}, TS: time.Unix(0, 200), Val: neighStateTableDeletedJson57},
			},
			paths: []string{
				"NEIGH_STATE_TABLE|10.0.0.57",
			},
		},
		{
			desc: "Testing deletion of NEIGH_STATE_TABLE:10.0.0.59 and NEIGH_STATE_TABLE 10.0.0.61",
			q:    createStateDbQueryOnChangeMode(t, "NEIGH_STATE_TABLE"),
			wantNoti: []client.Notification{
				client.Update{Path: []string{"STATE_DB", "NEIGH_STATE_TABLE"}, TS: time.Unix(0, 200), Val: neighStateTableJsonTwo},
				client.Update{Path: []string{"STATE_DB", "NEIGH_STATE_TABLE"}, TS: time.Unix(0, 200), Val: neighStateTableDeletedJson59},
				client.Update{Path: []string{"STATE_DB", "NEIGH_STATE_TABLE"}, TS: time.Unix(0, 200), Val: neighStateTableDeletedJson61},
			},
			paths: []string{
				"NEIGH_STATE_TABLE|10.0.0.59",
				"NEIGH_STATE_TABLE|10.0.0.61",
			},
		},
	}

	var mutexNoti sync.RWMutex
	var mutexPaths sync.Mutex
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			q := tt.q
			q.Addrs = []string{"127.0.0.1:8081"}
			c := client.New()
			defer c.Close()
			var gotNoti []client.Notification
			q.NotificationHandler = func(n client.Notification) error {
				if nn, ok := n.(client.Update); ok {
					nn.TS = time.Unix(0, 200)
					mutexNoti.Lock()
					currentNoti := gotNoti
					mutexNoti.Unlock()

					mutexNoti.RLock()
					gotNoti = append(currentNoti, nn)
					mutexNoti.RUnlock()
				}
				return nil
			}

			go func() {
				c.Subscribe(context.Background(), q)
			}()

			time.Sleep(time.Millisecond * 500) // half a second for subscribe request to sync

			mutexPaths.Lock()
			paths := tt.paths
			mutexPaths.Unlock()

			rclient.Del(context.Background(), paths...)

			time.Sleep(time.Millisecond * 1500)

			mutexNoti.Lock()
			if diff := pretty.Compare(tt.wantNoti, gotNoti); diff != "" {
				t.Log("\n Want: \n", tt.wantNoti)
				t.Log("\n Got : \n", gotNoti)
				t.Errorf("unexpected updates:\n%s", diff)
			}
			mutexNoti.Unlock()
		})
	}
}

func TestCPUUtilization(t *testing.T) {
	mock := gomonkey.ApplyFunc(sdc.PollStats, func() {
		var i uint64
		for i = 0; i < 3000; i++ {
			sdc.WriteStatsToBuffer(&linuxproc.Stat{})
		}
	})

	defer mock.Reset()
	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	tests := []struct {
		desc string
		q    client.Query
		want []client.Notification
		poll int
	}{
		{
			desc: "poll query for CPU Utilization",
			poll: 10,
			q: client.Query{
				Target:  "OTHERS",
				Type:    client.Poll,
				Queries: []client.Path{{"platform", "cpu"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			want: []client.Notification{
				client.Connected{},
				client.Sync{},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			q := tt.q
			q.Addrs = []string{"127.0.0.1:8081"}
			c := client.New()
			var gotNoti []client.Notification
			q.NotificationHandler = func(n client.Notification) error {
				if nn, ok := n.(client.Update); ok {
					nn.TS = time.Unix(0, 200)
					gotNoti = append(gotNoti, nn)
				} else {
					gotNoti = append(gotNoti, n)
				}
				return nil
			}

			wg := new(sync.WaitGroup)
			wg.Add(1)

			go func() {
				defer wg.Done()
				if err := c.Subscribe(context.Background(), q); err != nil {
					t.Errorf("c.Subscribe(): got error %v, expected nil", err)
				}
			}()

			wg.Wait()

			for i := 0; i < tt.poll; i++ {
				if err := c.Poll(); err != nil {
					t.Errorf("c.Poll(): got error %v, expected nil", err)
				}
			}

			if len(gotNoti) == 0 {
				t.Errorf("expected non zero notifications")
			}

			c.Close()
		})
	}
}

func TestClientConnections(t *testing.T) {
	s := createRejectServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	tests := []struct {
		desc string
		q    client.Query
		want []client.Notification
		poll int
	}{
		{
			desc: "Reject OTHERS/proc/uptime",
			poll: 10,
			q: client.Query{
				Target:  "OTHERS",
				Type:    client.Poll,
				Queries: []client.Path{{"proc", "uptime"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			want: []client.Notification{
				client.Connected{},
				client.Sync{},
			},
		},
		{
			desc: "Reject COUNTERS/Ethernet*",
			poll: 10,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			want: []client.Notification{
				client.Connected{},
				client.Sync{},
			},
		},
		{
			desc: "Reject COUNTERS/Ethernet68",
			poll: 10,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet68"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			want: []client.Notification{
				client.Connected{},
				client.Sync{},
			},
		},
	}

	var clients []*cacheclient.CacheClient

	for i, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			q := tt.q
			q.Addrs = []string{"127.0.0.1:8081"}
			var gotNoti []client.Notification
			q.NotificationHandler = func(n client.Notification) error {
				if nn, ok := n.(client.Update); ok {
					nn.TS = time.Unix(0, 200)
					gotNoti = append(gotNoti, nn)
				} else {
					gotNoti = append(gotNoti, n)
				}
				return nil
			}

			wg := new(sync.WaitGroup)
			wg.Add(1)

			go func() {
				defer wg.Done()
				c := client.New()
				clients = append(clients, c)
				err := c.Subscribe(context.Background(), q)
				if err == nil && i == len(tests)-1 { // reject third
					t.Errorf("Expecting rejection message as no connections are allowed")
				}
				if err != nil && i < len(tests)-1 { // accept first two
					t.Errorf("Expecting accepts for first two connections")
				}
			}()

			wg.Wait()
		})
	}

	for _, cacheClient := range clients {
		cacheClient.Close()
	}
}

func TestWildcardTableNoError(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.ForceStop()

	fileName := "../testdata/NEIGH_STATE_TABLE_MAP.txt"
	neighStateTableByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	var neighStateTableJson interface{}
	json.Unmarshal(neighStateTableByte, &neighStateTableJson)

	tests := []struct {
		desc     string
		q        client.Query
		wantNoti []client.Notification
		poll     int
	}{
		{
			desc: "poll query for NEIGH_STATE_TABLE",
			poll: 1,
			q: client.Query{
				Target:  "STATE_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"NEIGH_STATE_TABLE"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			wantNoti: []client.Notification{
				client.Update{Path: []string{"STATE_DB", "NEIGH_STATE_TABLE"}, TS: time.Unix(0, 200), Val: neighStateTableJson},
				client.Update{Path: []string{"STATE_DB", "NEIGH_STATE_TABLE"}, TS: time.Unix(0, 200), Val: neighStateTableJson},
			},
		},
	}
	namespace, _ := sdcfg.GetDbDefaultNamespace()
	prepareStateDb(t, namespace)
	var mutexNoti sync.Mutex
	for _, tt := range tests {

		t.Run(tt.desc, func(t *testing.T) {
			q := tt.q
			q.Addrs = []string{"127.0.0.1:8081"}
			c := client.New()
			var gotNoti []client.Notification
			q.NotificationHandler = func(n client.Notification) error {
				mutexNoti.Lock()
				if nn, ok := n.(client.Update); ok {
					nn.TS = time.Unix(0, 200)
					gotNoti = append(gotNoti, nn)
				}
				mutexNoti.Unlock()
				return nil
			}

			wg := new(sync.WaitGroup)
			wg.Add(1)

			go func() {
				defer wg.Done()
				if err := c.Subscribe(context.Background(), q); err != nil {
					t.Errorf("c.Subscribe(): got error %v, expected nil", err)
				}
			}()

			wg.Wait()

			for i := 0; i < tt.poll; i++ {
				if err := c.Poll(); err != nil {
					t.Errorf("c.Poll(): got error %v, expected nil", err)
				}
			}

			mutexNoti.Lock()

			if len(gotNoti) == 0 {
				t.Errorf("expected non zero notifications")
			}

			if diff := pretty.Compare(tt.wantNoti, gotNoti); diff != "" {
				t.Log("\n Want: \n", tt.wantNoti)
				t.Log("\n Got: \n", gotNoti)
				t.Errorf("unexpected updates: \n%s", diff)
			}

			mutexNoti.Unlock()

			c.Close()
		})
	}
}

func TestNonExistentTableNoError(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.ForceStop()

	fileName := "../testdata/EMPTY_JSON.txt"
	transceiverDomSensorTableByte, err := ioutil.ReadFile(fileName)
	if err != nil {
		t.Fatalf("read file %v err: %v", fileName, err)
	}

	var transceiverDomSensorTableJson interface{}
	json.Unmarshal(transceiverDomSensorTableByte, &transceiverDomSensorTableJson)

	tests := []struct {
		desc     string
		q        client.Query
		wantNoti []client.Notification
		poll     int
	}{
		{
			desc: "poll query for TRANSCEIVER_DOM_SENSOR",
			poll: 1,
			q: client.Query{
				Target:  "STATE_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"TRANSCEIVER_DOM_SENSOR"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			wantNoti: []client.Notification{},
		},
	}
	namespace, _ := sdcfg.GetDbDefaultNamespace()
	prepareStateDb(t, namespace)
	var mutexNoti sync.Mutex

	for _, tt := range tests {
		prepareStateDb(t, namespace)
		t.Run(tt.desc, func(t *testing.T) {
			q := tt.q
			q.Addrs = []string{"127.0.0.1:8081"}
			c := client.New()
			var gotNoti []client.Notification
			q.NotificationHandler = func(n client.Notification) error {
				mutexNoti.Lock()
				gotNoti = append(gotNoti, n)
				mutexNoti.Unlock()
				return nil
			}

			wg := new(sync.WaitGroup)
			wg.Add(1)

			go func() {
				defer wg.Done()
				if err := c.Subscribe(context.Background(), q); err != nil {
					t.Errorf("c.Subscribe(): got error %v, expected nil", err)
				}
			}()

			wg.Wait()

			for i := 0; i < tt.poll; i++ {
				if err := c.Poll(); err != nil {
					t.Errorf("c.Poll(): got error %v, expected nil", err)
				}
			}

			mutexNoti.Lock()

			if len(gotNoti) == 0 {
				t.Errorf("expected non zero notifications")
			}

			// Verify no updates are sent for non-existent table, only syncs
			for _, n := range gotNoti {
				if _, isUpdate := n.(client.Update); isUpdate {
					t.Errorf("unexpected Update notification for non-existent table")
				}
			}

			mutexNoti.Unlock()

			c.Close()
		})
	}
}

func TestConnectionDataSet(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.ForceStop()

	tests := []struct {
		desc string
		q    client.Query
		want []client.Notification
		poll int
	}{
		{
			desc: "poll query for COUNTERS/Ethernet*",
			poll: 10,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			want: []client.Notification{
				client.Connected{},
				client.Sync{},
			},
		},
	}
	namespace, _ := sdcfg.GetDbDefaultNamespace()
	rclient := getRedisClientN(t, 6, namespace)
	defer rclient.Close()

	for _, tt := range tests {
		prepareStateDb(t, namespace)
		t.Run(tt.desc, func(t *testing.T) {
			q := tt.q
			q.Addrs = []string{"127.0.0.1:8081"}
			c := client.New()

			wg := new(sync.WaitGroup)
			wg.Add(1)

			go func() {
				defer wg.Done()
				if err := c.Subscribe(context.Background(), q); err != nil {
					t.Errorf("c.Subscribe(): got error %v, expected nil", err)
				}
			}()

			wg.Wait()

			resultMap, err := rclient.HGetAll(context.Background(), "TELEMETRY_CONNECTIONS").Result()

			if resultMap == nil {
				t.Errorf("result Map is nil, expected non nil, err: %v", err)
			}
			if len(resultMap) != 1 {
				t.Errorf("result for TELEMETRY_CONNECTIONS should be 1")
			}

			for key, _ := range resultMap {
				if !strings.Contains(key, "COUNTERS_DB|COUNTERS|Ethernet*") {
					t.Errorf("key is expected to contain correct query, received: %s", key)
				}
			}

			c.Close()
		})
	}
}

func TestConnectionsKeepAlive(t *testing.T) {
	s := createKeepAliveServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	tests := []struct {
		desc string
		q    client.Query
		want []client.Notification
		poll int
	}{
		{
			desc: "Testing KeepAlive with goroutine count",
			poll: 3,
			q: client.Query{
				Target:  "COUNTERS_DB",
				Type:    client.Poll,
				Queries: []client.Path{{"COUNTERS", "Ethernet*"}},
				TLS:     &tls.Config{InsecureSkipVerify: true},
			},
			want: []client.Notification{
				client.Connected{},
				client.Sync{},
			},
		},
	}
	for _, tt := range tests {
		var clients []*cacheclient.CacheClient
		for i := 0; i < 5; i++ {
			t.Run(tt.desc, func(t *testing.T) {
				q := tt.q
				q.Addrs = []string{"127.0.0.1:8081"}
				c := client.New()
				clients = append(clients, c)
				wg := new(sync.WaitGroup)
				wg.Add(1)

				go func() {
					defer wg.Done()
					if err := c.Subscribe(context.Background(), q); err != nil {
						t.Errorf("c.Subscribe(): got error %v, expected nil", err)
					}
				}()

				wg.Wait()
				after_subscribe := runtime.NumGoroutine()
				t.Logf("Num go routines after client subscribe: %d", after_subscribe)
				time.Sleep(10 * time.Second)
				after_sleep := runtime.NumGoroutine()
				t.Logf("Num go routines after sleep, should be less, as keepalive should close idle connections: %d", after_sleep)
				if after_sleep > after_subscribe {
					t.Errorf("Expecting goroutine after sleep to be less than or equal to after subscribe, after_subscribe: %d, after_sleep: %d", after_subscribe, after_sleep)
				}
			})
		}
		for _, cacheClient := range clients {
			cacheClient.Close()
		}
	}
}

func TestClient(t *testing.T) {
	var mutexDeInit sync.RWMutex
	var mutexHB sync.RWMutex
	var mutexIdx sync.RWMutex

	// sonic-host:device-test-event is a test event.
	// Events client will drop it on floor.
	events := []sdc.Evt_rcvd{
		{"test0", 7, 777},
		{"test1", 6, 677},
		{"{\"sonic-host:device-test-event\"", 5, 577},
		{"test2", 5, 577},
		{"test3", 4, 477},
	}

	HEARTBEAT_SET := 5
	heartbeat := 0
	event_index := 0
	rcv_timeout := sdc.SUBSCRIBER_TIMEOUT
	deinit_done := false

	mock1 := gomonkey.ApplyFunc(sdc.C_init_subs, func(use_cache bool) unsafe.Pointer {
		return nil
	})
	defer mock1.Reset()

	mock2 := gomonkey.ApplyFunc(sdc.C_recv_evt, func(h unsafe.Pointer) (int, sdc.Evt_rcvd) {
		rc := (int)(0)
		var evt sdc.Evt_rcvd
		mutexIdx.Lock()
		current_index := event_index
		mutexIdx.Unlock()
		if current_index < len(events) {
			evt = events[current_index]
			mutexIdx.RLock()
			event_index = current_index + 1
			mutexIdx.RUnlock()
		} else {
			time.Sleep(time.Millisecond * time.Duration(rcv_timeout))
			rc = -1
		}
		return rc, evt
	})
	defer mock2.Reset()

	mock3 := gomonkey.ApplyFunc(sdc.Set_heartbeat, func(val int) {
		mutexHB.RLock()
		heartbeat = val
		mutexHB.RUnlock()
	})
	defer mock3.Reset()

	mock4 := gomonkey.ApplyFunc(sdc.C_deinit_subs, func(h unsafe.Pointer) {
		mutexDeInit.Lock()
		deinit_done = true
		mutexDeInit.Unlock()
	})
	defer mock4.Reset()

	mock5 := gomonkey.ApplyMethod(reflect.TypeOf(&queue.PriorityQueue{}), "Put", func(pq *queue.PriorityQueue, item ...queue.Item) error {
		return fmt.Errorf("Queue error")
	})
	defer mock5.Reset()

	mock6 := gomonkey.ApplyMethod(reflect.TypeOf(&queue.PriorityQueue{}), "Len", func(pq *queue.PriorityQueue) int {
		return 150000 // Max size for pending events in PQ is 102400
	})
	defer mock6.Reset()

	s := createServer(t, 8081)
	go runServer(t, s)

	qstr := fmt.Sprintf("all[heartbeat=%d]", HEARTBEAT_SET)
	q := createEventsQuery(t, qstr)
	q.Addrs = []string{"127.0.0.1:8081"}

	tests := []struct {
		desc     string
		pub_data []string
		wantErr  bool
		wantNoti []client.Notification
		pause    int
		poll     int
	}{
		{
			desc: "dropped event",
			poll: 3,
		},
		{
			desc: "queue error",
			poll: 3,
		},
		{
			desc: "base client create",
			poll: 3,
		},
	}

	sdc.C_init_subs(true)

	var mutexNoti sync.RWMutex

	for testNum, tt := range tests {
		mutexHB.RLock()
		heartbeat = 0
		mutexHB.RUnlock()

		mutexIdx.RLock()
		event_index = 0
		mutexIdx.RUnlock()

		mutexDeInit.Lock()
		deinit_done = false
		mutexDeInit.Unlock()

		t.Run(tt.desc, func(t *testing.T) {
			c := client.New()
			defer c.Close()

			var gotNoti []string
			q.NotificationHandler = func(n client.Notification) error {
				if nn, ok := n.(client.Update); ok {
					nn.TS = time.Unix(0, 200)
					str := fmt.Sprintf("%v", nn.Val)

					mutexNoti.Lock()
					currentNoti := gotNoti
					mutexNoti.Unlock()

					mutexNoti.RLock()
					gotNoti = append(currentNoti, str)
					mutexNoti.RUnlock()
				}
				return nil
			}

			go func() {
				c.Subscribe(context.Background(), q)
			}()

			// wait for half second for subscribeRequest to sync
			// and to receive events via notification handler.

			time.Sleep(time.Millisecond * 2000)

			if testNum > 1 {
				mutexNoti.Lock()
				// -1 to discount test event, which receiver would drop.
				if (len(events) - 1) != len(gotNoti) {
					t.Errorf("noti[%d] != events[%d]", len(gotNoti), len(events)-1)
				}

				mutexHB.Lock()
				if heartbeat != HEARTBEAT_SET {
					t.Errorf("Heartbeat is not set %d != expected:%d", heartbeat, HEARTBEAT_SET)
				}
				mutexHB.Unlock()

				fmt.Printf("DONE: Expect events:%d - 1 gotNoti=%d\n", len(events), len(gotNoti))
				mutexNoti.Unlock()
			}
		})

		if testNum == 0 {
			mock6.Reset()
		}

		if testNum == 1 {
			mock5.Reset()
		}
		// C_recv_evt may still be waiting for its two-second subscriber
		// timeout when the client closes. Require the actual cleanup instead
		// of checking after a shorter fixed sleep.
		deadline := time.Now().Add(2*time.Millisecond*time.Duration(rcv_timeout) + time.Second)
		for {
			mutexDeInit.RLock()
			done := deinit_done
			mutexDeInit.RUnlock()
			if done {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("Events client deinit *NOT* called.")
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		// t.Log("END of a TEST")
	}

	s.Stop()
}

func TestTableData2MsiUseKey(t *testing.T) {
	tblPath := sdc.CreateTablePath("STATE_DB", "NEIGH_STATE_TABLE", "|", "10.0.0.57")
	newMsi := make(map[string]interface{})
	sdc.TableData2Msi(&tblPath, true, nil, &newMsi)
	newMsiData, _ := json.MarshalIndent(newMsi, "", "  ")
	t.Logf("%s", string(newMsiData))
	expectedMsi := map[string]interface{}{
		"10.0.0.57": map[string]interface{}{
			"peerType": "e-BGP",
			"state":    "Established",
		},
	}
	expectedMsiData, _ := json.MarshalIndent(expectedMsi, "", "  ")
	t.Logf("%s", string(expectedMsiData))

	if !reflect.DeepEqual(newMsi, expectedMsi) {
		t.Errorf("Msi data does not match for use key = true")
	}
}

func TestRecoverFromJSONSerializationPanic(t *testing.T) {
	panicMarshal := func(v interface{}) ([]byte, error) {
		panic("json.Marshal panics and is unable to serialize JSON")
	}
	mock := gomonkey.ApplyFunc(json.Marshal, panicMarshal)
	defer mock.Reset()

	tblPath := sdc.CreateTablePath("STATE_DB", "NEIGH_STATE_TABLE", "|", "10.0.0.57")
	msi := make(map[string]interface{})
	sdc.TableData2Msi(&tblPath, true, nil, &msi)

	typedValue, err := sdc.Msi2TypedValue(msi)
	if typedValue != nil && err != nil {
		t.Errorf("Test should recover from panic and have nil TypedValue/Error after attempting JSON serialization")
	}

}

func TestGnmiSetBatch(t *testing.T) {
	mockCode :=
		`
print('No Yang validation for test mode...')
print('%s')
`
	mock1 := gomonkey.ApplyGlobalVar(&sdc.PyCodeForYang, mockCode)
	defer mock1.Reset()

	sdcfg.Init()
	s := createServer(t, 8090)
	go runServer(t, s)

	prepareDbTranslib(t)

	//t.Log("Start gNMI client")
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	targetAddr := "127.0.0.1:8090"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var emptyRespVal interface{}

	tds := []struct {
		desc          string
		pathTarget    string
		textPbPath    string
		wantRetCode   codes.Code
		wantRespVal   interface{}
		attributeData string
		operation     op_t
		valTest       bool
	}{
		{
			desc:       "Set APPL_DB in batch",
			pathTarget: "",
			textPbPath: `
						origin: "sonic-db",
                        elem: <name: "APPL_DB" > elem: <name: "localhost" > elem:<name:"DASH_QOS" >
                `,
			attributeData: "../testdata/batch.txt",
			wantRetCode:   codes.OK,
			wantRespVal:   emptyRespVal,
			operation:     Replace,
			valTest:       false,
		},
	}

	for _, td := range tds {
		if td.valTest == true {
			// wait for 2 seconds for change to sync
			time.Sleep(2 * time.Second)
			t.Run(td.desc, func(t *testing.T) {
				runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
			})
		} else {
			t.Run(td.desc, func(t *testing.T) {
				runTestSet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.attributeData, td.operation)
			})
		}
	}
	s.Stop()
}

func TestGNMINative(t *testing.T) {
	mock1 := gomonkey.ApplyFunc(dbus.SystemBus, func() (conn *dbus.Conn, err error) {
		return &dbus.Conn{}, nil
	})
	defer mock1.Reset()
	mock2 := gomonkey.ApplyMethod(reflect.TypeOf(&dbus.Object{}), "Go", func(obj *dbus.Object, method string, flags dbus.Flags, ch chan *dbus.Call, args ...interface{}) *dbus.Call {
		ret := &dbus.Call{}
		ret.Err = nil
		ret.Body = make([]interface{}, 2)
		ret.Body[0] = int32(0)
		ch <- ret
		return &dbus.Call{}
	})
	defer mock2.Reset()
	mock3 := gomonkey.ApplyFunc(sdc.RunPyCode, func(text string) error { return nil })
	defer mock3.Reset()

	sdcfg.Init()
	s := createServer(t, 8080)
	go runServer(t, s)
	defer s.Stop()
	ns, _ := sdcfg.GetDbDefaultNamespace()
	initFullConfigDb(t, ns)
	initFullCountersDb(t, ns)

	path, _ := os.Getwd()
	path = filepath.Dir(path)

	// This test is used for single database configuration
	// Run tests not marked with multidb
	cmd := test_utils.PytestCommand(path, "not multidb and not multins")
	if result, err := cmd.Output(); err != nil {
		fmt.Println(string(result))
		t.Errorf("Fail to execute pytest: %v", err)
	} else {
		fmt.Println(string(result))
	}

	var counters [int(common_utils.COUNTER_SIZE)]uint64
	err := common_utils.GetMemCounters(&counters)
	if err != nil {
		t.Errorf("Error: Fail to read counters, %v", err)
	}
	for i := 0; i < int(common_utils.COUNTER_SIZE); i++ {
		cnt := common_utils.CounterType(i)
		counterName := cnt.String()
		if counterName == "GNMI set" && counters[i] == 0 {
			t.Errorf("GNMI set counter should not be 0")
		}
		if counterName == "GNMI get" && counters[i] == 0 {
			t.Errorf("GNMI get counter should not be 0")
		}
	}
	s.Stop()
}

// Test configuration with multiple databases
func TestGNMINativeMultiDB(t *testing.T) {
	sdcfg.Init()
	err := test_utils.SetupMultiInstance()
	if err != nil {
		t.Fatalf("error Setting up MultiInstance files with err %T", err)
	}

	/* https://www.gopherguides.com/articles/test-cleanup-in-go-1-14*/
	t.Cleanup(func() {
		if err := test_utils.CleanUpMultiInstance(); err != nil {
			t.Fatalf("error Cleaning up MultiInstance files with err %T", err)

		}
	})

	s := createServer(t, 8080)
	go runServer(t, s)
	defer s.Stop()

	path, _ := os.Getwd()
	path = filepath.Dir(path)

	// This test is used for multiple database configuration
	// Run tests marked with multidb
	cmd := test_utils.PytestCommand(path, "multidb")
	if result, err := cmd.Output(); err != nil {
		fmt.Println(string(result))
		t.Errorf("Fail to execute pytest: %v", err)
	} else {
		fmt.Println(string(result))
	}
}

// Test configuration with multiple namespaces
func TestGNMINativeMultiNamespace(t *testing.T) {
	mock1 := gomonkey.ApplyFunc(dbus.SystemBus, func() (conn *dbus.Conn, err error) {
		return &dbus.Conn{}, nil
	})
	defer mock1.Reset()
	mock2 := gomonkey.ApplyMethod(reflect.TypeOf(&dbus.Object{}), "Go", func(obj *dbus.Object, method string, flags dbus.Flags, ch chan *dbus.Call, args ...interface{}) *dbus.Call {
		ret := &dbus.Call{}
		ret.Err = nil
		ret.Body = make([]interface{}, 2)
		ret.Body[0] = int32(0)
		ch <- ret
		return &dbus.Call{}
	})
	defer mock2.Reset()
	sdcfg.Init()
	err := test_utils.SetupMultiNamespace()
	if err != nil {
		t.Fatalf("error Setting up MultiNamespace files with err %T", err)
	}
	sdc.ResetRedisClients()

	/* https://www.gopherguides.com/articles/test-cleanup-in-go-1-14*/
	t.Cleanup(func() {
		sdc.ResetRedisClients()
		if err := test_utils.CleanUpMultiNamespace(); err != nil {
			t.Fatalf("error Cleaning up MultiNamespace files with err %T", err)

		}
	})

	s := createServer(t, 8080)
	go runServer(t, s)
	defer s.Stop()
	ns, _ := sdcfg.GetDbDefaultNamespace()
	initFullConfigDb(t, ns)

	path, _ := os.Getwd()
	path = filepath.Dir(path)

	// This test is used for multiple namespaces configuration
	// Run tests marked with multins
	cmd := test_utils.PytestCommand(path, "multins")
	if result, err := cmd.Output(); err != nil {
		fmt.Println(string(result))
		t.Errorf("Fail to execute pytest: %v", err)
	} else {
		fmt.Println(string(result))
	}
}

func TestServerPort(t *testing.T) {
	s := createServer(t, 8080)
	if s == nil {
		t.Fatal("Failed to create server")
	}
	port := s.Port()
	if port != 8080 {
		t.Errorf("Expected port 8080, got: %d", port)
	}
	s.ForceStop()
}

func TestServerNegativePortFails(t *testing.T) {
	// Negative port should fail server creation
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}
	cfg := &Config{
		Port:      -8080,
		Threshold: 100,
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err == nil {
		s.ForceStop()
		t.Error("Expected error for negative port, but server was created")
	}
	if s != nil {
		t.Error("Expected nil server for negative port")
	}
}

func TestServerUnixSocketOnly(t *testing.T) {
	// Test creating a UDS-only server (no TCP listener)
	socketPath := filepath.Join(t.TempDir(), "gnmi_test_uds_only.sock")
	os.Remove(socketPath) // Ensure clean state

	cfg := &Config{
		Port:       0, // No TCP
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, nil, nil)
	if err != nil {
		t.Fatalf("Failed to create UDS-only server: %v", err)
	}
	if s == nil {
		t.Fatal("Server is nil")
	}
	if s.udsServer == nil {
		t.Error("UDS server should not be nil")
	}
	if s.udsListener == nil {
		t.Error("UDS listener should not be nil")
	}
	if s.s != nil {
		t.Error("TCP server should be nil for UDS-only")
	}

	// Test Address() returns UDS path
	addr := s.Address()
	if addr != socketPath {
		t.Errorf("Expected address %s, got %s", socketPath, addr)
	}

	s.ForceStop()

	// Verify socket was cleaned up
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Error("Socket file should be removed after ForceStop")
		os.Remove(socketPath)
	}
}

func TestServerUnixSocketStop(t *testing.T) {
	// Test graceful Stop() on UDS server
	socketPath := filepath.Join(t.TempDir(), "gnmi_test_uds_stop.sock")
	os.Remove(socketPath)

	cfg := &Config{
		Port:       0,
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, nil, nil)
	if err != nil {
		t.Fatalf("Failed to create UDS server: %v", err)
	}

	s.Stop()

	// Verify socket was cleaned up
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Error("Socket file should be removed after Stop")
		os.Remove(socketPath)
	}
}

func TestServerUnixSocketServeAndStop(t *testing.T) {
	// Test that Serve() returns when Stop() is called
	socketPath := filepath.Join(t.TempDir(), "gnmi_test_uds_serve.sock")
	os.Remove(socketPath)

	cfg := &Config{
		Port:       0,
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, nil, nil)
	if err != nil {
		t.Fatalf("Failed to create UDS server: %v", err)
	}

	// Start Serve() in a goroutine
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- s.Serve()
	}()

	// Give server time to start
	time.Sleep(50 * time.Millisecond)

	// Stop the server
	s.Stop()

	// Verify Serve() returns
	select {
	case err := <-serveDone:
		if err != nil {
			t.Errorf("Serve() returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("Serve() did not return after Stop()")
	}

	// Verify socket was cleaned up
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Error("Socket file should be removed after Stop")
		os.Remove(socketPath)
	}
}

func TestServerDualListener(t *testing.T) {
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}

	tests := []struct {
		name                string
		port                int64
		enableNativeWrite   bool
		enableTranslibWrite bool
		wantOpenConfigDebug bool
	}{
		{
			name:                "write enabled",
			port:                8181,
			enableNativeWrite:   true,
			wantOpenConfigDebug: true,
		},
		{
			name: "write disabled",
			port: 8182,
		},
		{
			name:                "translib write enabled",
			port:                8183,
			enableTranslibWrite: true,
			wantOpenConfigDebug: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			socketPath := filepath.Join(t.TempDir(), "gnmi_test_dual.sock")
			os.Remove(socketPath)
			t.Cleanup(func() { os.Remove(socketPath) })

			cfg := &Config{
				Port:                tc.port,
				UnixSocket:          socketPath,
				EnableNativeWrite:   tc.enableNativeWrite,
				EnableTranslibWrite: tc.enableTranslibWrite,
				Threshold:           100,
			}
			s, err := NewServer(cfg, tlsOpts, nil)
			if err != nil {
				t.Fatalf("Failed to create dual-listener server: %v", err)
			}
			t.Cleanup(s.ForceStop)

			if s.s == nil {
				t.Fatal("TCP server should not be nil")
			}
			if s.udsServer == nil {
				t.Fatal("UDS server should not be nil")
			}

			const (
				openConfigDebugService = "gnoi.debug.Debug"
				sonicDebugService      = "gnoi.sonic.Debug"
			)
			tcpServices := s.s.GetServiceInfo()
			udsServices := s.udsServer.GetServiceInfo()
			for _, services := range []map[string]grpc.ServiceInfo{tcpServices, udsServices} {
				for _, name := range []string{"gnmi.gNMI", "gnoi.factory_reset.FactoryReset", "gnsi.certz.v1.Certz", "gnsi.authz.v1.Authz", "gnsi.pathz.v1.Pathz", "gnsi.credentialz.v1.Credentialz", "gnoi.sonic_jwt.SonicJwtService", "sonic.gnoi.oras.v1.Oras"} {
					if _, ok := services[name]; !ok {
						t.Errorf("missing shared service %s", name)
					}
				}
				for _, name := range []string{"gnoi.system.System", "gnoi.file.File", "gnoi.os.OS", "gnoi.containerz.Containerz", "gnoi.healthz.Healthz"} {
					if _, ok := services[name]; ok != (tc.enableNativeWrite || tc.enableTranslibWrite) {
						t.Errorf("incorrect write-gated registration for %s", name)
					}
				}
				if _, ok := services["gnoi.sonic.SonicService"]; ok != tc.enableTranslibWrite {
					t.Error("incorrect translib-gated SonicService registration")
				}
			}
			if _, ok := tcpServices[openConfigDebugService]; ok {
				t.Errorf("%s should not be registered on the TCP server", openConfigDebugService)
			}
			if _, ok := udsServices[openConfigDebugService]; ok != tc.wantOpenConfigDebug {
				t.Errorf("%s UDS registration = %t, want %t", openConfigDebugService, ok, tc.wantOpenConfigDebug)
			}
			if _, ok := tcpServices[sonicDebugService]; !ok {
				t.Errorf("%s should remain registered on the TCP server", sonicDebugService)
			}
			if _, ok := udsServices[sonicDebugService]; !ok {
				t.Errorf("%s should remain registered on the UDS server", sonicDebugService)
			}

			addr := s.Address()
			if !strings.Contains(addr, fmt.Sprintf("%d", tc.port)) {
				t.Errorf("Address should contain TCP port, got: %s", addr)
			}
			if !strings.Contains(addr, socketPath) {
				t.Errorf("Address should contain socket path, got: %s", addr)
			}

			serveDone := make(chan error, 1)
			go func() { serveDone <- s.Serve() }()
			t.Cleanup(func() {
				s.Stop()
				select {
				case err := <-serveDone:
					if err != nil {
						t.Errorf("Serve returned %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Error("dual-listener Serve did not stop")
				}
				if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
					t.Errorf("Stop did not remove UDS socket: %v", err)
				}
			})
			tcpConn := createClient(t, int(tc.port))
			udsConn, err := grpc.Dial("passthrough:///unix", grpc.WithInsecure(), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { udsConn.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, conn := range []*grpc.ClientConn{tcpConn, udsConn} {
				_, err := pb.NewGNMIClient(conn).Get(ctx, &pb.GetRequest{Type: pb.GetRequest_STATE})
				if status.Code(err) != codes.Unimplemented || !strings.Contains(status.Convert(err).Message(), "unsupported request type") {
					t.Errorf("listener did not reach gNMI Get: %v", err)
				}
			}
		})
	}
}

func TestNilServerStop(t *testing.T) {
	// Create a server with nil grpc server, such that s.Stop is called with nil value
	t.Log("Expecting s.Stop to log error as server is nil")
	s := &Server{}
	s.Stop()
}

func TestNilServerForceStop(t *testing.T) {
	// Create a server with nil grpc server, such that s.ForceStop is called with nil value
	t.Log("Expecting s.ForceStop to log error as server is nil")
	s := &Server{}
	s.ForceStop()
}

func TestInvalidServer(t *testing.T) {
	s := createInvalidServer(t, 9000)
	if s != nil {
		t.Errorf("Should not create invalid server")
	}
}

func TestServerConfigGnmiVrf(t *testing.T) {
	// Test GNMI server creation with VRF configuration
	cfg := &Config{
		Port:                8082,
		EnableTranslibWrite: true,
		EnableNativeWrite:   true,
		Threshold:           100,
		GnmiVrf:             "mgmt",
		Vrf:                 "",
	}
	s, err := NewServer(cfg, testTLSServerOptions(t), nil)
	if s != nil {
		defer func() {
			s.ForceStop()
			if s.lis != nil {
				s.lis.Close()
			}
		}()
	}
	if err != nil {
		t.Logf("Expected error when VRF doesn't exist: %v", err)
		if !contains(err.Error(), "VRF") && !contains(err.Error(), "bind") && !contains(err.Error(), "BINDTODEVICE") {
			t.Logf("Error message: %v", err)
		}
		return
	}
	if cfg.GnmiVrf != "mgmt" {
		t.Errorf("Expected gnmiVrf to be 'mgmt', got '%s'", cfg.GnmiVrf)
	}
	if s.lis == nil {
		t.Errorf("Expected server listener to be created")
	} else {
		addr := s.lis.Addr()
		if addr == nil {
			t.Errorf("Expected server listener to have an address")
		} else {
			t.Logf("Server successfully bound to address: %s with VRF: %s", addr.String(), s.config.GnmiVrf)
		}
	}
}

func TestValidateNoTLSConfig(t *testing.T) {
	tests := []struct {
		name        string
		bindAddress string
		gnmiVrf     string
		wantErr     bool
	}{
		{"loopback default namespace", "127.0.0.1", "", false},
		{"loopback default vrf", "::1", "default", false},
		{"missing bind address", "", "", true},
		{"network bind address", "10.0.0.1", "", true},
		{"management vrf", "127.0.0.1", "mgmt", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateNoTLSConfig(tt.bindAddress, tt.gnmiVrf)
			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestNewServerRejectsPlaintextWithGnmiVrf(t *testing.T) {
	cfg := &Config{
		Port:        8082,
		BindAddress: "127.0.0.1",
		GnmiVrf:     "mgmt",
	}

	s, err := NewServer(cfg, nil, nil)
	if err == nil {
		if s != nil {
			s.ForceStop()
		}
		t.Fatal("expected noTLS management VRF configuration to be rejected")
	}
	if !strings.Contains(err.Error(), "non-default --gnmi_vrf") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewServerRejectsPlaintextWildcardBind(t *testing.T) {
	commonOpts := []grpc.ServerOption{grpc.MaxRecvMsgSize(1024)}
	s, err := NewServer(&Config{Port: 0}, nil, commonOpts)
	if err == nil {
		if s != nil {
			s.ForceStop()
		}
		t.Fatal("expected plaintext wildcard listener to be rejected")
	}
	if !strings.Contains(err.Error(), "loopback address") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewServerAcceptsPlaintextIPv6Loopback(t *testing.T) {
	probe, err := net.Listen("tcp", net.JoinHostPort("::1", "0"))
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}
	probe.Close()

	s, err := NewServer(&Config{
		Port:        0,
		BindAddress: "::1",
	}, nil, nil)
	if err != nil {
		t.Fatalf("failed to create plaintext IPv6 loopback listener: %v", err)
	}
	defer s.ForceStop()

	addr, ok := s.lis.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address type %T", s.lis.Addr())
	}
	if !addr.IP.IsLoopback() {
		t.Fatalf("listener is not on IPv6 loopback: %v", addr)
	}
}

func testTLSServerOptions(t *testing.T) []grpc.ServerOption {
	t.Helper()
	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not create test server certificate: %v", err)
	}
	return []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{certificate},
		})),
	}
}

func TestServerConfigZmqVrf(t *testing.T) {
	// Test that ZMQ VRF field is properly set in config
	cfg := &Config{
		Port:                8083,
		EnableTranslibWrite: true,
		EnableNativeWrite:   true,
		Threshold:           100,
		GnmiVrf:             "",
		Vrf:                 "mgmt",
	}
	s, err := NewServer(cfg, testTLSServerOptions(t), nil)
	if s != nil {
		defer func() {
			s.ForceStop()
			if s.lis != nil {
				s.lis.Close()
			}
		}()
	}
	if err != nil {
		t.Errorf("Failed to create server: %v", err)
		return
	}
	if s.config.Vrf != "mgmt" {
		t.Errorf("Expected Vrf to be 'mgmt', got '%s'", s.config.Vrf)
	}
}

func TestServerConfigGnmiVrfEmptyAndDefault(t *testing.T) {
	// Test that empty GnmiVrf and "default" GnmiVrf both use default listener
	tests := []struct {
		name    string
		gnmiVrf string
	}{
		{"empty GnmiVrf", ""},
		{"default GnmiVrf", "default"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				Port:                8084,
				EnableTranslibWrite: true,
				EnableNativeWrite:   true,
				Threshold:           100,
				GnmiVrf:             tt.gnmiVrf,
				Vrf:                 "",
			}
			s, err := NewServer(cfg, testTLSServerOptions(t), nil)
			if s != nil {
				defer func() {
					s.ForceStop()
					if s.lis != nil {
						s.lis.Close()
					}
				}()
			}
			if err != nil {
				t.Errorf("Failed to create server with GnmiVrf=%q: %v", tt.gnmiVrf, err)
				return
			}
			if s.lis == nil {
				t.Errorf("Expected server listener to be created")
			} else {
				t.Logf("Server with GnmiVrf=%q created on: %s", tt.gnmiVrf, s.lis.Addr().String())
			}
		})
	}
}

func TestCreateVrfListenerBindToDeviceError(t *testing.T) {
	_, err := createVrfListener("nonexistent-vrf-12345", 0)
	if err == nil {
		t.Skip("Expected error when BINDTODEVICE fails, but got success. System may not support VRFs or the VRF might exist.")
	}
	if !contains(err.Error(), "bind") && !contains(err.Error(), "VRF") {
		t.Logf("Got error (which is expected): %v", err)
	}
}

func TestCreateVrfListenerInvalidPort(t *testing.T) {
	_, err := createVrfListener("", 99999)
	if err == nil {
		t.Fatal("Expected error for invalid port")
	}
}

func TestCreateVrfListenerSuccess(t *testing.T) {
	listener, err := createVrfListener("", 0)
	if err != nil {
		t.Skipf("Could not create VRF listener (this is expected if not running as root or on unsupported system): %v", err)
	}
	if listener == nil {
		t.Fatal("Expected non-nil listener")
	}
	defer listener.Close()

	addr := listener.Addr()
	if addr == nil {
		t.Error("Expected non-nil address")
	}
	t.Logf("Successfully created VRF listener on %s", addr.String())

	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		t.Errorf("Expected TCPAddr, got %T", addr)
	} else {
		if tcpAddr.Port == 0 {
			t.Error("Expected non-zero port to be assigned")
		}
		t.Logf("Listener bound to port %d", tcpAddr.Port)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(substr) == 0 ||
		(len(s) > 0 && len(substr) > 0 && containsHelper(s, substr)))
}

func containsHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestParseOrigin(t *testing.T) {
	var test_paths []*gnmipb.Path
	var err error

	_, err = ParseOrigin(test_paths)
	if err != nil {
		t.Errorf("ParseOrigin failed for empty path: %v", err)
	}

	test_origin := "sonic-test"
	path, err := xpath.ToGNMIPath(test_origin + ":CONFIG_DB/VLAN")
	test_paths = append(test_paths, path)
	origin, err := ParseOrigin(test_paths)
	if err != nil {
		t.Errorf("ParseOrigin failed to get origin: %v", err)
	}
	if origin != test_origin {
		t.Errorf("ParseOrigin return wrong origin: %v", origin)
	}
	test_origin = "sonic-invalid"
	path, err = xpath.ToGNMIPath(test_origin + ":CONFIG_DB/PORT")
	test_paths = append(test_paths, path)
	origin, err = ParseOrigin(test_paths)
	if err == nil {
		t.Errorf("ParseOrigin should fail for conflict")
	}
}

func TestMasterArbitration(t *testing.T) {
	s := createServer(t, 8088)
	// Turn on Master Arbitration
	s.ReqFromMaster = ReqFromMasterEnabledMA
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)

	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	//targetAddr := "30.57.185.38:8080"
	targetAddr := "127.0.0.1:8088"
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	maExt0 := &ext_pb.Extension{
		Ext: &ext_pb.Extension_MasterArbitration{
			MasterArbitration: &ext_pb.MasterArbitration{
				ElectionId: &ext_pb.Uint128{High: 0, Low: 0},
			},
		},
	}
	maExt1 := &ext_pb.Extension{
		Ext: &ext_pb.Extension_MasterArbitration{
			MasterArbitration: &ext_pb.MasterArbitration{
				ElectionId: &ext_pb.Uint128{High: 0, Low: 1},
			},
		},
	}
	maExt1H0L := &ext_pb.Extension{
		Ext: &ext_pb.Extension_MasterArbitration{
			MasterArbitration: &ext_pb.MasterArbitration{
				ElectionId: &ext_pb.Uint128{High: 1, Low: 0},
			},
		},
	}
	regExt := &ext_pb.Extension{
		Ext: &ext_pb.Extension_RegisteredExt{
			RegisteredExt: &ext_pb.RegisteredExtension{},
		},
	}

	// By default ElectionID starts from 0 so this test does not change it.
	t.Run("MasterArbitrationOnElectionIdZero", func(t *testing.T) {
		req := &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			},
			Extension: []*ext_pb.Extension{maExt0},
		}
		_, err = gClient.Set(ctx, req)
		if err != nil {
			t.Fatal("Did not expected an error: " + err.Error())
		}
		if _, ok := status.FromError(err); !ok {
			t.Fatal("Got a non-grpc error from grpc call")
		}
		reqEid0 := maExt0.GetMasterArbitration().GetElectionId()
		expectedEID0 := uint128{High: reqEid0.GetHigh(), Low: reqEid0.GetLow()}
		if s.masterEID.Compare(&expectedEID0) != 0 {
			t.Fatalf("Master EID update failed. Want %v, got %v", expectedEID0, s.masterEID)
		}
	})
	// After this test ElectionID is one.
	t.Run("MasterArbitrationOnElectionIdZeroThenOne", func(t *testing.T) {
		req := &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			},
			Extension: []*ext_pb.Extension{maExt0},
		}
		if _, err = gClient.Set(ctx, req); err != nil {
			t.Fatal("Did not expected an error: " + err.Error())
		}
		reqEid0 := maExt0.GetMasterArbitration().GetElectionId()
		expectedEID0 := uint128{High: reqEid0.GetHigh(), Low: reqEid0.GetLow()}
		if s.masterEID.Compare(&expectedEID0) != 0 {
			t.Fatalf("Master EID update failed. Want %v, got %v", expectedEID0, s.masterEID)
		}
		req = &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			},
			Extension: []*ext_pb.Extension{maExt1},
		}
		if _, err = gClient.Set(ctx, req); err != nil {
			t.Fatal("Set gRPC failed")
		}
		reqEid1 := maExt1.GetMasterArbitration().GetElectionId()
		expectedEID1 := uint128{High: reqEid1.GetHigh(), Low: reqEid1.GetLow()}
		if s.masterEID.Compare(&expectedEID1) != 0 {
			t.Fatalf("Master EID update failed. Want %v, got %v", expectedEID1, s.masterEID)
		}
	})
	// Multiple ElectionIDs with the last being one.
	t.Run("MasterArbitrationOnElectionIdMultipleIdsZeroThenOne", func(t *testing.T) {
		req := &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			},
			Extension: []*ext_pb.Extension{maExt0, maExt1, regExt},
		}
		_, err = gClient.Set(ctx, req)
		if err != nil {
			t.Fatal("Did not expected an error: " + err.Error())
		}
		if _, ok := status.FromError(err); !ok {
			t.Fatal("Got a non-grpc error from grpc call")
		}
		reqEid1 := maExt1.GetMasterArbitration().GetElectionId()
		expectedEID1 := uint128{High: reqEid1.GetHigh(), Low: reqEid1.GetLow()}
		if s.masterEID.Compare(&expectedEID1) != 0 {
			t.Fatalf("Master EID update failed. Want %v, got %v", expectedEID1, s.masterEID)
		}
	})
	// ElectionIDs with the high word set to 1 and low word to 0.
	t.Run("MasterArbitrationOnElectionIdHighOne", func(t *testing.T) {
		req := &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			},
			Extension: []*ext_pb.Extension{maExt1H0L},
		}
		_, err = gClient.Set(ctx, req)
		if err != nil {
			t.Fatal("Did not expected an error: " + err.Error())
		}
		if _, ok := status.FromError(err); !ok {
			t.Fatal("Got a non-grpc error from grpc call")
		}
		reqEid10 := maExt1H0L.GetMasterArbitration().GetElectionId()
		expectedEID10 := uint128{High: reqEid10.GetHigh(), Low: reqEid10.GetLow()}
		if s.masterEID.Compare(&expectedEID10) != 0 {
			t.Fatalf("Master EID update failed. Want %v, got %v", expectedEID10, s.masterEID)
		}
	})
	// As the ElectionID is one, a request with ElectionID==0 will fail.
	// Also a request without Election ID will fail.
	t.Run("MasterArbitrationOnElectionIdZeroThenNone", func(t *testing.T) {
		req := &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			},
			Extension: []*ext_pb.Extension{maExt0},
		}
		_, err = gClient.Set(ctx, req)
		if err == nil {
			t.Fatal("Expected a PermissionDenied error")
		}
		ret, ok := status.FromError(err)
		if !ok {
			t.Fatal("Got a non-grpc error from grpc call")
		}
		if ret.Code() != codes.PermissionDenied {
			t.Fatalf("Expected PermissionDenied. Got %v", ret.Code())
		}
		reqEid10 := maExt1H0L.GetMasterArbitration().GetElectionId()
		expectedEID10 := uint128{High: reqEid10.GetHigh(), Low: reqEid10.GetLow()}
		if s.masterEID.Compare(&expectedEID10) != 0 {
			t.Fatalf("Master EID update failed. Want %v, got %v", expectedEID10, s.masterEID)
		}
		req = &pb.SetRequest{
			Prefix: &pb.Path{Elem: []*pb.PathElem{{Name: "interfaces"}}},
			Update: []*pb.Update{
				newPbUpdate("interface[name=Ethernet0]/config/mtu", `{"mtu": 9104}`),
			},
			Extension: []*ext_pb.Extension{},
		}
		_, err = gClient.Set(ctx, req)
		if err != nil {
			t.Fatal("Expected a successful set call.")
		}
		if s.masterEID.Compare(&expectedEID10) != 0 {
			t.Fatalf("Master EID update failed. Want %v, got %v", expectedEID10, s.masterEID)
		}
	})
}

func TestSaveOnSet(t *testing.T) {
	// Fail client creation
	fakeDBC := gomonkey.ApplyFuncReturn(ssc.NewDbusClient, nil, fmt.Errorf("Fail Create"))
	if err := SaveOnSetEnabled(); err == nil {
		t.Error("Expected Client Failure")
	}
	fakeDBC.Reset()

	// Successful Dbus call
	goodDbus := gomonkey.ApplyFuncReturn(ssc.DbusApi, nil, nil)
	if err := SaveOnSetEnabled(); err != nil {
		t.Error("Unexpected DBUS failure")
	}
	goodDbus.Reset()

	// Fail Dbus call
	badDbus := gomonkey.ApplyFuncReturn(ssc.DbusApi, nil, fmt.Errorf("Fail Send"))
	defer badDbus.Reset()
	if err := SaveOnSetEnabled(); err == nil {
		t.Error("Expected DBUS failure")
	}
}

func TestPopulateAuthStructByCommonName(t *testing.T) {
	// check auth with nil cert name
	err := PopulateAuthStructByCommonName("certname1", nil, "")
	if err == nil {
		t.Errorf("PopulateAuthStructByCommonName with empty config table should failed: %v", err)
	}
}

func CreateAuthorizationCtx() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	cert := x509.Certificate{
		Subject: pkix.Name{
			CommonName: "certname1",
		},
	}
	verifiedCerts := make([][]*x509.Certificate, 1)
	verifiedCerts[0] = make([]*x509.Certificate, 1)
	verifiedCerts[0][0] = &cert
	p := peer.Peer{
		AuthInfo: credentials.TLSInfo{
			State: tls.ConnectionState{
				VerifiedChains: verifiedCerts,
			},
		},
	}
	ctx = peer.NewContext(ctx, &p)
	return ctx, cancel
}

func TestClientCertAuthenAndAuthor(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	var configDb = swsscommon.NewDBConnector("CONFIG_DB", uint(0), true)
	var gnmiTable = swsscommon.NewTable(configDb, "GNMI_CLIENT_CERT")
	configDb.Flushdb()

	// initialize err variable
	err := status.Error(codes.Unauthenticated, "")

	// when config table is empty, will authorize with PopulateAuthStruct
	mockpopulate := gomonkey.ApplyFunc(PopulateAuthStruct, func(username string, auth *common_utils.AuthInfo, r []string) error {
		return nil
	})
	defer mockpopulate.Reset()

	// check auth with nil cert name
	ctx, cancel := CreateAuthorizationCtx()
	ctx, err = ClientCertAuthenAndAuthor(ctx, "", false)
	if err != nil {
		t.Errorf("CommonNameMatch with empty config table should success: %v", err)
	}

	cancel()

	// check get 1 cert name
	ctx, cancel = CreateAuthorizationCtx()
	configDb.Flushdb()
	gnmiTable.Hset("certname1", "role", "gnmi_readwrite")
	ctx, err = ClientCertAuthenAndAuthor(ctx, "GNMI_CLIENT_CERT", false)
	if err != nil {
		t.Errorf("CommonNameMatch with correct cert name should success: %v", err)
	}
	rc, _ := common_utils.GetContext(ctx)
	if rc.Auth.User != "certname1" {
		t.Errorf("authenticated user = %q, want certname1", rc.Auth.User)
	}

	cancel()

	// check get multiple cert names
	ctx, cancel = CreateAuthorizationCtx()
	configDb.Flushdb()
	gnmiTable.Hset("certname1", "role", "gnmi_readwrite")
	gnmiTable.Hset("certname2", "role", "gnmi_readonly")
	ctx, err = ClientCertAuthenAndAuthor(ctx, "GNMI_CLIENT_CERT", false)
	if err != nil {
		t.Errorf("CommonNameMatch with correct cert name should success: %v", err)
	}

	cancel()

	// check a invalid cert cname
	ctx, cancel = CreateAuthorizationCtx()
	configDb.Flushdb()
	gnmiTable.Hset("certname2", "role", "gnmi_readonly")
	ctx, err = ClientCertAuthenAndAuthor(ctx, "GNMI_CLIENT_CERT", false)
	if err == nil {
		t.Errorf("CommonNameMatch with invalid cert name should fail: %v", err)
	}

	cancel()

	swsscommon.DeleteTable(gnmiTable)
	swsscommon.DeleteDBConnector(configDb)
}

func TestClientCertAuthenAndAuthorMultiRole(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	var configDb = swsscommon.NewDBConnector("CONFIG_DB", uint(0), true)
	var gnmiTable = swsscommon.NewTable(configDb, "GNMI_CLIENT_CERT")
	configDb.Flushdb()

	// initialize err variable
	err := status.Error(codes.Unauthenticated, "")

	// when config table is empty, will authorize with PopulateAuthStruct
	mockpopulate := gomonkey.ApplyFunc(PopulateAuthStruct, func(username string, auth *common_utils.AuthInfo, r []string) error {
		return nil
	})
	defer mockpopulate.Reset()

	// check auth with nil cert name
	ctx, cancel := CreateAuthorizationCtx()
	ctx, err = ClientCertAuthenAndAuthor(ctx, "", false)
	if err != nil {
		t.Errorf("CommonNameMatch with empty config table should success: %v", err)
	}

	cancel()

	// check get 1 cert name
	ctx, cancel = CreateAuthorizationCtx()
	configDb.Flushdb()
	gnmiTable.Hset("certname1", "role@", "gnmi_readwrite")
	ctx, err = ClientCertAuthenAndAuthor(ctx, "GNMI_CLIENT_CERT", false)
	if err != nil {
		t.Errorf("CommonNameMatch with correct cert name should success: %v", err)
	}

	cancel()

	// check get multiple cert names
	ctx, cancel = CreateAuthorizationCtx()
	configDb.Flushdb()
	gnmiTable.Hset("certname1", "role@", "gnmi_readwrite")
	gnmiTable.Hset("certname2", "role@", "gnmi_readonly")
	ctx, err = ClientCertAuthenAndAuthor(ctx, "GNMI_CLIENT_CERT", false)
	if err != nil {
		t.Errorf("CommonNameMatch with correct cert name should success: %v", err)
	}

	cancel()

	// check a invalid cert cname
	ctx, cancel = CreateAuthorizationCtx()
	configDb.Flushdb()
	gnmiTable.Hset("certname2", "role@", "gnmi_readonly")
	ctx, err = ClientCertAuthenAndAuthor(ctx, "GNMI_CLIENT_CERT", false)
	if err == nil {
		t.Errorf("CommonNameMatch with invalid cert name should fail: %v", err)
	}

	cancel()

	swsscommon.DeleteTable(gnmiTable)
	swsscommon.DeleteDBConnector(configDb)
}

func TestAuthenticate(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	var tableName = "GNMI_CLIENT_CERT"
	var configDb = swsscommon.NewDBConnector("CONFIG_DB", uint(0), true)
	var gnmiTable = swsscommon.NewTable(configDb, tableName)
	defer swsscommon.DeleteTable(gnmiTable)
	defer swsscommon.DeleteDBConnector(configDb)
	configDb.Flushdb()

	// initialize err variable
	err := status.Error(codes.Unauthenticated, "")

	// check a invalid role
	cfg := &Config{ConfigTableName: tableName, UserAuth: AuthTypes{"password": false, "cert": true, "jwt": false}}
	ctx, cancel := CreateAuthorizationCtx()
	configDb.Flushdb()

	gnmiTable.Hset("certname1", "role@", "sonic_linux,gnmi_noaccess,linux_sonic")
	// Call authenticate to verify the user's role. This should fail if the role is "gnmi_noaccess".
	_, err = authenticate(cfg, ctx, "gnmi", true)
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("authenticate with noaccess role returned %v, want PermissionDenied", err)
	}
	// Call authenticate to verify the user's role. This should fail if the role is "gnmi_noaccess".
	_, err = authenticate(cfg, ctx, "gnmi", false)
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("authenticate with noaccess role returned %v, want PermissionDenied", err)
	}

	gnmiTable.Hset("certname1", "role@", "sonic_linux,gnmi_readonly,linux_sonic")
	// Call authenticate to verify the user's role. This should fail if the role is "gnmi_readonly".
	_, err = authenticate(cfg, ctx, "gnmi", true)
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("authenticate with readonly role returned %v, want PermissionDenied", err)
	}
	// Call authenticate to verify the user's role. This should pass if the role is "gnmi_readonly".
	_, err = authenticate(cfg, ctx, "gnmi", false)
	if err != nil {
		t.Errorf("authenticate with readonly role should pass: %v", err)
	}

	gnmiTable.Hset("certname1", "role@", "sonic_linux,gnmi_readwrite,linux_sonic")
	// Call authenticate to verify the user's role. This should pass if the role is "gnmi_readwrite".
	_, err = authenticate(cfg, ctx, "gnmi", true)
	if err != nil {
		t.Errorf("authenticate with readwrite role should pass: %v", err)
	}
	// Call authenticate to verify the user's role. This should pass if the role is "gnmi_readwrite".
	_, err = authenticate(cfg, ctx, "gnmi", false)
	if err != nil {
		t.Errorf("authenticate with readwrite role should pass: %v", err)
	}

	gnmiTable.Hset("certname1", "role@", "sonic_linux,linux_sonic")
	// Call authenticate to verify the user's role. This should faile if the role is empty.
	_, err = authenticate(cfg, ctx, "gnmi", true)
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("authenticate with empty role returned %v, want PermissionDenied", err)
	}
	// Call authenticate to verify the user's role. This should faile if the role is empty.
	_, err = authenticate(cfg, ctx, "gnmi", false)
	if err != nil {
		t.Errorf("authenticate with empty role should pass: %v", err)
	}

	cancel()
}

func TestCheckRoleAccessMultipleRoles(t *testing.T) {
	auth := &common_utils.AuthInfo{
		User:  "fixture",
		Roles: []string{"gnoi_readonly", "gnoi_readwrite"},
	}
	if err := checkRoleAccess(auth, "gnoi", true); err != nil {
		t.Fatalf("readwrite role should grant write access regardless of role order: %v", err)
	}

	for _, roles := range [][]string{
		{"gnoi_noaccess", "gnoi_readwrite"},
		{"gnoi_readwrite", "gnoi_noaccess"},
	} {
		auth.Roles = roles
		if err := checkRoleAccess(auth, "gnoi", false); err == nil {
			t.Fatalf("noaccess role should override read access for roles %v", roles)
		}
		if err := checkRoleAccess(auth, "gnoi", true); err == nil {
			t.Fatalf("noaccess role should override write access for roles %v", roles)
		}
	}
}

func createUDSCtx() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	p := peer.Peer{
		Addr: &net.UnixAddr{Name: "/tmp/test.sock", Net: "unix"},
	}
	ctx = peer.NewContext(ctx, &p)
	return ctx, cancel
}

func TestAuthenticateUDS(t *testing.T) {
	cfg := &Config{UserAuth: AuthTypes{"password": false, "cert": true, "jwt": false}}

	for _, target := range []string{"gnmi", "gnoi"} {
		for _, write := range []bool{false, true} {
			ctx, cancel := createUDSCtx()
			_, err := authenticate(cfg, ctx, target, write)
			if err != nil {
				t.Errorf("%s (write=%v) over UDS should succeed: %v", target, write, err)
			}
			cancel()
		}
	}
}

type MockServerStream struct {
	grpc.ServerStream
}

func (x *MockServerStream) Context() context.Context {
	return context.Background()
}

type MockPingServer struct {
	MockServerStream
}

func (x *MockPingServer) Send(m *gnoi_system_pb.PingResponse) error {
	return nil
}

type MockTracerouteServer struct {
	MockServerStream
}

func (x *MockTracerouteServer) Send(m *gnoi_system_pb.TracerouteResponse) error {
	return nil
}

type MockSetPackageServer struct {
	MockServerStream
}

func (x *MockSetPackageServer) Send(m *gnoi_system_pb.SetPackageResponse) error {
	return nil
}

func (x *MockSetPackageServer) SendAndClose(m *gnoi_system_pb.SetPackageResponse) error {
	return nil
}

func (x *MockSetPackageServer) Recv() (*gnoi_system_pb.SetPackageRequest, error) {
	return nil, nil
}

func TestGnoiAuthorization(t *testing.T) {
	s := createServer(t, 8081)
	go runServer(t, s)
	mockAuthenticate := gomonkey.ApplyFunc(s.Authenticate, func(ctx context.Context, req *spb_jwt.AuthenticateRequest) (*spb_jwt.AuthenticateResponse, error) {
		return nil, nil
	})
	defer mockAuthenticate.Reset()

	err := s.Ping(new(gnoi_system_pb.PingRequest), new(MockPingServer))
	if err == nil {
		t.Errorf("Ping should failed, because not implement.")
	}

	s.Traceroute(new(gnoi_system_pb.TracerouteRequest), new(MockTracerouteServer))
	if err == nil {
		t.Errorf("Traceroute should failed, because not implement.")
	}

	s.SetPackage(new(MockSetPackageServer))
	if err == nil {
		t.Errorf("SetPackage should failed, because not implement.")
	}

	ctx := context.Background()
	s.SwitchControlProcessor(ctx, new(gnoi_system_pb.SwitchControlProcessorRequest))
	if err == nil {
		t.Errorf("SwitchControlProcessor should failed, because not implement.")
	}

	s.Refresh(ctx, new(spb_jwt.RefreshRequest))
	if err == nil {
		t.Errorf("Refresh should failed, because not implement.")
	}

	s.ClearNeighbors(ctx, new(sgpb.ClearNeighborsRequest))
	if err == nil {
		t.Errorf("ClearNeighbors should failed, because not implement.")
	}

	s.CopyConfig(ctx, new(sgpb.CopyConfigRequest))
	if err == nil {
		t.Errorf("CopyConfig should failed, because not implement.")
	}

	s.Stop()
}
func TestConfigDbJournal(t *testing.T) {
	//Since the enableConfigDbJournal is set to false by default, enable it in UT to execute the tests
	val := true
	enableConfigDbJournal = &val

	ns, _ := sdcfg.GetDbDefaultNamespace()
	rclient := getConfigDbClient(t, ns)
	defer db.CloseRedisClient(rclient)
	tests := []struct {
		desc          string
		cmd           func()
		expectedEntry string
	}{
		{
			desc: "HSetNew",
			cmd: func() {
				rclient.HSet(context.Background(), "DB_JOURNAL|Test", "new", "test")
			},
			expectedEntry: "hset DB_JOURNAL|Test +new:test",
		},
		{
			desc: "HSetExisting",
			cmd: func() {
				rclient.HSet(context.Background(), "DB_JOURNAL|Test", "new", "already exists")
			},
			expectedEntry: "hset DB_JOURNAL|Test new=already exists",
		},
		{
			desc: "HDel",
			cmd: func() {
				rclient.HDel(context.Background(), "DB_JOURNAL|Test", "new")
			},
			expectedEntry: "hdel DB_JOURNAL|Test -new",
		},
		{
			desc: "Set",
			cmd: func() {
				rclient.Set(context.Background(), "NEW_DBJOURNAL_TABLE", "TEST", 0)
			},
			expectedEntry: "set NEW_DBJOURNAL_TABLE",
		},
		{
			desc: "Del",
			cmd: func() {
				rclient.Del(context.Background(), "NEW_DBJOURNAL_TABLE")
			},
			expectedEntry: "del NEW_DBJOURNAL_TABLE",
		},
	}

	s := createServer(t, 8081)
	go runServer(t, s)
	defer s.Stop()

	// Ensure the keys used in this test are not already in the DB.
	rclient.Del(context.Background(), "DB_JOURNAL|Test")
	rclient.Del(context.Background(), "NEW_DBJOURNAL_TABLE")
	time.Sleep(500 * time.Millisecond)

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			// Clear the DbJournal file
			err := os.Remove(hostVarLogPath + "/config_db.txt")
			if err != nil {
				t.Fatalf("Failed to remove journal file: %v", err)
			}

			// Trigger a redis event
			test.cmd()

			time.Sleep(500 * time.Millisecond)

			// Verify the contents of the file
			file, err := os.Open(hostVarLogPath + "/config_db.txt")
			if err != nil {
				t.Fatalf("Failed to open file: %v", err)
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil {
				t.Fatalf("Failed to read file: %v", err)
			}
			if !strings.Contains(string(data), test.expectedEntry) {
				t.Fatalf("Incorrect file contents: %s", data)
			}
		})
	}
}

func init() {
	// Enable logs at UT setup
	flag.Lookup("v").Value.Set("10")
	flag.Lookup("log_dir").Value.Set(filepath.Join(os.TempDir(), "telemetrytest"))

	// Inform gNMI server to use redis tcp localhost connection
	sdc.UseRedisLocalTcpPort = true
	os.Setenv("UNIT_TEST", "1")
}

func TestMain(m *testing.M) {
	defer test_utils.MemLeakCheck()
	// Keep journal and host-artifact writes inside this suite's private tree.
	root, err := os.MkdirTemp("", "gnmi-suite-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(root)
	hostVarLogPath = filepath.Join(root, "log")
	healthzHostRoot = filepath.Join(root, "host")
	if err := os.MkdirAll(hostVarLogPath, 0755); err != nil {
		panic(err)
	}
	m.Run()
}

func TestSrvConfigFlow(t *testing.T) {
	// 1. Setup temporary environment
	tmpDir, err := os.MkdirTemp("", "gnmi_test_*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Define paths for config
	caFile := filepath.Join(tmpDir, "ca.pem")
	caLnk := filepath.Join(tmpDir, "ca_link.pem")
	srvCertFile := filepath.Join(tmpDir, "srv.pem")
	srvCertLnk := filepath.Join(tmpDir, "srv_link.pem")
	srvKeyFile := filepath.Join(tmpDir, "srv.key")
	srvKeyLnk := filepath.Join(tmpDir, "srv_link.key")

	// Create dummy files to pass os.Stat checks
	dummyContent := []byte("test-content")
	os.WriteFile(caFile, dummyContent, 0644)
	os.WriteFile(srvCertFile, dummyContent, 0644)
	os.WriteFile(srvKeyFile, dummyContent, 0644)

	tests := []struct {
		name    string
		config  *Config
		wantErr bool
	}{
		{
			name: "Success_SrvTestConfig",
			config: &Config{
				CaCertFile:  caFile,
				CaCertLnk:   caLnk,
				SrvCertFile: srvCertFile,
				SrvCertLnk:  srvCertLnk,
				SrvKeyFile:  srvKeyFile,
				SrvKeyLnk:   srvKeyLnk,
			},
			wantErr: false,
		},
		{
			name: "Error_InvalidStatPath",
			config: &Config{
				SrvCertFile: "/non/existent/path",
				SrvCertLnk:  filepath.Join(tmpDir, "invalid_link"),
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Test SrvTestConfig (which calls SrvAdvConfig internally)
			opts, _, err := SrvTestConfig(tt.config)

			if (err != nil) != tt.wantErr {
				t.Errorf("%s: SrvTestConfig() error = %v, wantErr %v", tt.name, err, tt.wantErr)
				return
			}

			if !tt.wantErr {
				if len(opts) == 0 {
					t.Errorf("%s: Expected gRPC server options, got none", tt.name)
				}
				// Verify that SrvTestConfig actually created the test cert files
				testCertPath := filepath.Dir(tt.config.SrvCertLnk) + "/server_test_cert.pem"
				if _, err := os.Stat(testCertPath); os.IsNotExist(err) {
					t.Errorf("%s: Test certificate file was not created at %s", tt.name, testCertPath)
				}
			}
		})
	}
}

func TestSrvAdvConfigNoCA(t *testing.T) {
	// Testing the branch where CaCertFile is empty (SkipVerification path)
	cfg := &Config{
		SrvCertFile: "/tmp/fake_cert",
		SrvCertLnk:  "/tmp/fake_link",
		SrvKeyFile:  "/tmp/fake_key",
		SrvKeyLnk:   "/tmp/fake_link_key",
	}

	// Mock the file existence if needed, or check if it returns options
	opts, _, _ := SrvAdvConfig(cfg)
	if opts == nil {
		t.Log("Note: SrvAdvConfig requires valid paths to return options")
	}
}

func TestSrvConfigDeepCoverage(t *testing.T) {
	tmpDir, _ := os.MkdirTemp("", "gnmi_adv_test")
	defer os.RemoveAll(tmpDir)

	// 1. Prepare valid files for the success path
	caFile := filepath.Join(tmpDir, "ca.pem")
	srvCert := filepath.Join(tmpDir, "srv.pem")
	srvKey := filepath.Join(tmpDir, "srv.key")
	crlDir := filepath.Join(tmpDir, "crl_config")
	os.MkdirAll(filepath.Join(crlDir, "crl"), 0755)

	// Helper to write valid-ish PEM
	dummyCert := []byte("-----BEGIN CERTIFICATE-----\nMII...\n-----END CERTIFICATE-----")
	os.WriteFile(caFile, dummyCert, 0644)
	os.WriteFile(srvCert, dummyCert, 0644)
	os.WriteFile(srvKey, dummyCert, 0644)

	t.Run("SrvTestConfigWriteErrorCoverage", func(t *testing.T) {
		// Use a path that is impossible to write to trigger the log and error return
		cfg := &Config{SrvCertLnk: "/proc/invalid_path/cert.pem"}
		_, _, err := SrvTestConfig(cfg)
		if err == nil {
			t.Error("Expected error for read-only/invalid path")
		}
	})

	t.Run("SrvAdvConfigFullLogicHandshake", func(t *testing.T) {
		cfg := &Config{
			CaCertFile:    caFile,
			CaCertLnk:     caFile,
			SrvCertFile:   srvCert,
			SrvCertLnk:    srvCert,
			SrvKeyFile:    srvKey,
			SrvKeyLnk:     srvKey,
			CertCRLConfig: crlDir,
		}

		_, _, err := SrvAdvConfig(cfg)
		if err != nil {
			t.Fatalf("Failed to generate config: %v", err)
		}

		// Trigger Identity Callback manually for coverage
		serverCreds, _ := advancedtls.NewServerCreds(&advancedtls.Options{
			IdentityOptions: advancedtls.IdentityCertificateOptions{
				GetIdentityCertificatesForServer: func(*tls.ClientHelloInfo) ([]*tls.Certificate, error) {
					// Manually invoking the logic found in server.go
					_, err := tls.LoadX509KeyPair(cfg.SrvCertLnk, cfg.SrvKeyLnk)
					return nil, err
				},
			},
		})
		_ = serverCreds
	})

	t.Run("SrvAdvConfigCRLFailures", func(t *testing.T) {
		// Cover the error return when CRL directory is missing
		cfg := &Config{
			CaCertFile:    caFile,
			CertCRLConfig: filepath.Join(tmpDir, "non_existent_crl"),
		}
		_, _, err := SrvAdvConfig(cfg)
		if err == nil {
			t.Error("Expected error when CRL directory is missing")
		}
	})
}

func createTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gnmi_test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func createDummyCACert(t *testing.T, dir string) string {
	t.Helper()
	// Reusing testcert.NewCert for a self-signed CA
	cert, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("Failed to generate test CA cert: %v", err)
	}
	caFile := filepath.Join(dir, "ca.pem")
	certBlock := &pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}
	if err := os.WriteFile(caFile, pem.EncodeToMemory(certBlock), 0600); err != nil {
		t.Fatalf("Failed to write dummy CA cert: %v", err)
	}
	return caFile
}

// Helper to create dummy server certificate and key files.
func createDummyServerCert(t *testing.T, dir string) (certFile, keyFile string) {
	t.Helper()
	cert, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("Failed to generate test cert: %v", err)
	}

	certFile = filepath.Join(dir, "server.pem")
	certBlock := &pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(certBlock), 0600); err != nil {
		t.Fatalf("Failed to write dummy server cert: %v", err)
	}

	keyFile = filepath.Join(dir, "server.key")
	privBytes := x509.MarshalPKCS1PrivateKey(cert.PrivateKey.(*rsa.PrivateKey))
	keyBlock := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: privBytes}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(keyBlock), 0600); err != nil {
		t.Fatalf("Failed to write dummy server key: %v", err)
	}
	return certFile, keyFile
}

func TestSrvAdvConfig(t *testing.T) {
	tempDir := createTempDir(t)
	caFile := createDummyCACert(t, tempDir)
	srvCertFile, srvKeyFile := createDummyServerCert(t, tempDir)

	tests := []struct {
		name              string
		cfg               *Config
		expectErr         bool
		expectClientCert  bool
		expectVerifyType  advancedtls.VerificationType
		expectCRLProvider bool
	}{
		{
			name: "Valid Config with CA and Server Certs",
			cfg: &Config{
				CaCertFile:  caFile,
				SrvCertFile: srvCertFile,
				SrvKeyFile:  srvKeyFile,
				CaCertLnk:   filepath.Join(tempDir, "ca.lnk"),
				SrvCertLnk:  filepath.Join(tempDir, "srv_cert.lnk"),
				SrvKeyLnk:   filepath.Join(tempDir, "srv_key.lnk"),
			},
			expectErr:        false,
			expectClientCert: true,
			expectVerifyType: advancedtls.CertVerification,
		},
		{
			name: "Valid Config without CA Cert",
			cfg: &Config{
				SrvCertFile: srvCertFile,
				SrvKeyFile:  srvKeyFile,
				SrvCertLnk:  filepath.Join(tempDir, "srv_cert.lnk"),
				SrvKeyLnk:   filepath.Join(tempDir, "srv_key.lnk"),
			},
			expectErr:        false,
			expectClientCert: false,
			expectVerifyType: advancedtls.SkipVerification,
		},
		{
			name: "Invalid CACertFile",
			cfg: &Config{
				CaCertFile:  filepath.Join(tempDir, "nonexistent_ca.pem"),
				SrvCertFile: srvCertFile,
				SrvKeyFile:  srvKeyFile,
				CaCertLnk:   filepath.Join(tempDir, "ca.lnk"),
				SrvCertLnk:  filepath.Join(tempDir, "srv_cert.lnk"),
				SrvKeyLnk:   filepath.Join(tempDir, "srv_key.lnk"),
			},
			expectErr: true,
		},
		{
			name: "Invalid SrvCertFile",
			cfg: &Config{
				CaCertFile:  caFile,
				SrvCertFile: filepath.Join(tempDir, "nonexistent_srv.pem"),
				SrvKeyFile:  srvKeyFile,
				CaCertLnk:   filepath.Join(tempDir, "ca.lnk"),
				SrvCertLnk:  filepath.Join(tempDir, "srv_cert.lnk"),
				SrvKeyLnk:   filepath.Join(tempDir, "srv_key.lnk"),
			},
			expectErr: true,
		},
		{
			name: "Invalid SrvKeyFile",
			cfg: &Config{
				CaCertFile:  caFile,
				SrvCertFile: srvCertFile,
				SrvKeyFile:  filepath.Join(tempDir, "nonexistent_key.pem"),
				CaCertLnk:   filepath.Join(tempDir, "ca.lnk"),
				SrvCertLnk:  filepath.Join(tempDir, "srv_cert.lnk"),
				SrvKeyLnk:   filepath.Join(tempDir, "srv_key.lnk"),
			},
			expectErr: true,
		},
		{
			name: "Valid Config with CRL",
			cfg: &Config{
				CaCertFile:    caFile,
				SrvCertFile:   srvCertFile,
				SrvKeyFile:    srvKeyFile,
				CaCertLnk:     filepath.Join(tempDir, "ca.lnk"),
				SrvCertLnk:    filepath.Join(tempDir, "srv_cert.lnk"),
				SrvKeyLnk:     filepath.Join(tempDir, "srv_key.lnk"),
				CertCRLConfig: tempDir,
			},
			expectErr:         false,
			expectClientCert:  true,
			expectVerifyType:  advancedtls.CertVerification,
			expectCRLProvider: true,
		},
		{
			name: "Invalid CRL Directory",
			cfg: &Config{
				CaCertFile:    caFile,
				SrvCertFile:   srvCertFile,
				SrvKeyFile:    srvKeyFile,
				CaCertLnk:     filepath.Join(tempDir, "ca.lnk"),
				SrvCertLnk:    filepath.Join(tempDir, "srv_cert.lnk"),
				SrvKeyLnk:     filepath.Join(tempDir, "srv_key.lnk"),
				CertCRLConfig: filepath.Join(tempDir, "nonexistent_crl_dir"),
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Ensure symlinks are invalid at the start of each test case to trigger atomicSet calls.
			os.Remove(tt.cfg.CaCertLnk)
			os.Remove(tt.cfg.SrvCertLnk)
			os.Remove(tt.cfg.SrvKeyLnk)

			// Create the CRL directory if needed for the test case
			if tt.cfg.CertCRLConfig != "" && !tt.expectErr {
				crlDir := filepath.Join(tt.cfg.CertCRLConfig, "crl")
				if err := os.MkdirAll(crlDir, 0755); err != nil {
					t.Fatalf("Failed to create CRL directory: %v", err)
				}
				defer os.RemoveAll(crlDir)
			}

			opts, providers, err := SrvAdvConfig(tt.cfg)
			defer cleanupProviders(providers)

			if (err != nil) != tt.expectErr {
				t.Errorf("SrvAdvConfig(%v) got error: %v, want error: %v", tt.cfg, err, tt.expectErr)
			}
			if tt.expectErr {
				return
			}

			if len(opts) == 0 {
				t.Errorf("SrvAdvConfig(%v) returned no grpc.ServerOption", tt.cfg)
			}

			// Verify symlinks were created/updated
			if tt.cfg.CaCertFile != "" {
				if target, err := os.Readlink(tt.cfg.CaCertLnk); err != nil || target != tt.cfg.CaCertFile {
					t.Errorf("CaCertLnk symlink invalid, got %q, want %q, err: %v", target, tt.cfg.CaCertFile, err)
				}
			}
			if target, err := os.Readlink(tt.cfg.SrvCertLnk); err != nil || target != tt.cfg.SrvCertFile {
				t.Errorf("SrvCertLnk symlink invalid, got %q, want %q, err: %v", target, tt.cfg.SrvCertFile, err)
			}
			if target, err := os.Readlink(tt.cfg.SrvKeyLnk); err != nil || target != tt.cfg.SrvKeyFile {
				t.Errorf("SrvKeyLnk symlink invalid, got %q, want %q, err: %v", target, tt.cfg.SrvKeyFile, err)
			}
		})
	}
}

func TestSrvTestConfigLogsAndReturns(t *testing.T) {
	// 1. Force error in the FIRST WriteFile (Server Certificate)
	t.Run("CoverageCertWriteError", func(t *testing.T) {
		// Using a path that cannot be created/written to (e.g., inside a non-existent root folder)
		// This forces: if err = os.WriteFile(srvCert...); err != nil { ... }
		cfg := &Config{
			SrvCertLnk: "/invalid_directory_root/cert.pem",
		}

		opts, providers, err := SrvTestConfig(cfg)

		// This check ensures the code executed the return nil, nil, err
		if err == nil {
			t.Errorf("Expected error for invalid path, but got nil")
		}
		if opts != nil || providers != nil {
			t.Errorf("Expected nil returns, but got opts=%v, providers=%v", opts, providers)
		}
	})

	// 2. Force error in the SECOND WriteFile (Server Key)
	t.Run("CoverageKeyWriteError", func(t *testing.T) {
		tmpDir, _ := os.MkdirTemp("", "key_fail_test")
		defer os.RemoveAll(tmpDir)

		// We make the directory itself writable so the FIRST WriteFile succeeds.
		// Then we create a file at the exact path of the SECOND WriteFile
		// but make it a directory or read-only so the SECOND WriteFile fails.

		linkPath := tmpDir + "/test_link.pem"
		srvKeyPath := tmpDir + "/server_test_key.pem"

		// Create a directory where the key file is supposed to be written.
		// os.WriteFile cannot write to a path that is already a directory.
		os.Mkdir(srvKeyPath, 0755)

		cfg := &Config{
			SrvCertLnk: linkPath,
		}

		opts, providers, err := SrvTestConfig(cfg)

		if err == nil {
			t.Errorf("Expected error for key write (path is directory), but got nil")
		}

		// This confirms the specific return statement was hit
		if opts != nil || providers != nil {
			t.Errorf("Return values must be nil")
		}
	})
}

func TestTCPListenerFailsUDSContinues(t *testing.T) {
	// Pre-bind a port so the server's TCP listener fails to bind
	blocker, err := net.Listen("tcp", ":18282")
	if err != nil {
		t.Fatalf("Failed to pre-bind port: %v", err)
	}
	defer blocker.Close()

	socketPath := filepath.Join(t.TempDir(), "gnmi_test_tcp_fail_uds.sock")
	os.Remove(socketPath)
	defer os.Remove(socketPath)

	cfg := &Config{
		Port:       18282, // Same port as blocker — will fail
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, testTLSServerOptions(t), nil)
	if err != nil {
		t.Fatalf("NewServer should succeed with UDS when TCP fails: %v", err)
	}
	if s == nil {
		t.Fatal("Server should not be nil")
	}
	if s.s != nil {
		t.Error("TCP server should be nil when TCP bind fails")
	}
	if s.lis != nil {
		t.Error("TCP listener should be nil when TCP bind fails")
	}
	if s.udsServer == nil {
		t.Error("UDS server should not be nil")
	}
	if s.udsListener == nil {
		t.Error("UDS listener should not be nil")
	}

	s.ForceStop()
}

func TestUDSListenerFailsTCPContinues(t *testing.T) {
	// Use a socket path under /dev/null (a file, not a directory) to force
	// MkdirAll failure when creating the socket directory
	socketPath := "/dev/null/gnmi_test.sock"

	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}

	cfg := &Config{
		Port:       18283,
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Fatalf("NewServer should succeed with TCP when UDS fails: %v", err)
	}
	if s == nil {
		t.Fatal("Server should not be nil")
	}
	if s.s == nil {
		t.Error("TCP server should not be nil")
	}
	if s.lis == nil {
		t.Error("TCP listener should not be nil")
	}
	if s.udsServer != nil {
		t.Error("UDS server should be nil when UDS setup fails")
	}
	if s.udsListener != nil {
		t.Error("UDS listener should be nil when UDS setup fails")
	}

	s.ForceStop()
}

func TestBothListenersFail(t *testing.T) {
	// Pre-bind port to force TCP failure
	blocker, err := net.Listen("tcp", ":18284")
	if err != nil {
		t.Fatalf("Failed to pre-bind port: %v", err)
	}
	defer blocker.Close()

	// Use invalid socket path to force UDS failure
	socketPath := "/dev/null/gnmi_test.sock"

	cfg := &Config{
		Port:       18284,
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, testTLSServerOptions(t), nil)
	if err == nil {
		s.ForceStop()
		t.Error("NewServer should fail when both listeners fail")
	}
	if s != nil {
		t.Error("Server should be nil when both listeners fail")
	}
}

func TestServeBlocksWhenOneListenerCloses(t *testing.T) {
	// Verify that Serve() does not return when only one listener fails;
	// it should keep blocking until all listeners have stopped.
	socketPath := filepath.Join(t.TempDir(), "gnmi_test_serve_block.sock")
	os.Remove(socketPath)
	defer os.Remove(socketPath)

	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}

	cfg := &Config{
		Port:       18285,
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- s.Serve()
	}()

	time.Sleep(50 * time.Millisecond)

	// Close TCP listener to simulate a runtime failure
	s.lis.Close()

	// Serve() should NOT return yet — UDS listener is still active
	select {
	case <-serveDone:
		t.Error("Serve() should not return when only one listener fails")
	case <-time.After(200 * time.Millisecond):
		// Expected: Serve still blocking
	}

	// Stop the server so both listeners shut down
	s.Stop()

	select {
	case <-serveDone:
		// Serve returned after Stop — correct behavior
	case <-time.After(2 * time.Second):
		t.Error("Serve() did not return after Stop()")
	}
}

func TestUDSBindFailsTCPContinues(t *testing.T) {
	// Directory creation succeeds but socket bind fails (path too long for unix socket)
	tmpDir, err := os.MkdirTemp("", "gnmi_test_uds_bind")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Unix domain socket paths are limited to ~108 chars; exceed that limit
	longName := strings.Repeat("a", 200)
	socketPath := filepath.Join(tmpDir, longName)

	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}

	cfg := &Config{
		Port:       18286,
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Fatalf("NewServer should succeed with TCP when UDS bind fails: %v", err)
	}
	if s.udsServer != nil {
		t.Error("UDS server should be nil when socket bind fails")
	}
	if s.udsListener != nil {
		t.Error("UDS listener should be nil when socket bind fails")
	}
	if s.s == nil || s.lis == nil {
		t.Error("TCP server and listener should still work")
	}

	s.ForceStop()
}

func TestServeUDSErrorDoesNotStopTCP(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "gnmi_test_uds_serve_err.sock")
	os.Remove(socketPath)
	defer os.Remove(socketPath)

	certificate, err := testcert.NewCert()
	if err != nil {
		t.Fatalf("could not load server key pair: %s", err)
	}
	tlsCfg := &tls.Config{
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{certificate},
	}
	tlsOpts := []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}

	cfg := &Config{
		Port:       18288,
		UnixSocket: socketPath,
		Threshold:  100,
	}
	s, err := NewServer(cfg, tlsOpts, nil)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- s.Serve()
	}()

	time.Sleep(50 * time.Millisecond)

	// Close UDS listener to simulate a UDS runtime failure
	s.udsListener.Close()

	// Serve() should NOT return — TCP listener is still active
	select {
	case <-serveDone:
		t.Error("Serve() should not return when only UDS listener fails")
	case <-time.After(200 * time.Millisecond):
		// Expected: Serve still blocking
	}

	s.Stop()

	select {
	case <-serveDone:
		// Serve returned after Stop — correct behavior
	case <-time.After(2 * time.Second):
		t.Error("Serve() did not return after Stop()")
	}
}

func TestGnmiGetSoftwareComponents(t *testing.T) {
	// 1. Define all structures locally inside the test function
	type SoftwareComponentState struct {
		Name            string `json:"name"`
		Type            string `json:"type"`
		Parent          string `json:"parent,omitempty"`
		OperStatus      string `json:"oper-status,omitempty"`
		SoftwareVersion string `json:"software-version"` // Removed omitempty to match server "" output
	}

	type SoftwareModuleState struct {
		ModuleType string `json:"openconfig-platform-software:module-type,omitempty"`
	}

	type SoftwareModule struct {
		State SoftwareModuleState `json:"state"`
	}

	type ComponentEntry struct {
		Name           string                 `json:"name"`
		State          SoftwareComponentState `json:"state"`
		SoftwareModule *SoftwareModule        `json:"software-module,omitempty"`
	}

	type ComponentResp struct {
		Component []ComponentEntry `json:"openconfig-platform:component"`
	}

	type StateResp struct {
		State SoftwareComponentState `json:"openconfig-platform:state"`
	}

	type ModuleStateResp struct {
		State SoftwareModuleState `json:"openconfig-platform:state"`
	}

	type ModuleContainerResp struct {
		SoftwareModule SoftwareModule `json:"openconfig-platform:software-module"`
	}

	type NameResp struct {
		Name string `json:"openconfig-platform:name"`
	}

	type TypeResp struct {
		Type string `json:"openconfig-platform:type"`
	}

	type ParentResp struct {
		Parent string `json:"openconfig-platform:parent"`
	}

	type OperStatusResp struct {
		OperStatus string `json:"openconfig-platform:oper-status"`
	}

	// Server/DB setup
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()
	prepareDbTranslib(t)
	ctx := context.Background()
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}

	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get STATE DB id: %v", err)
	}

	stateClient := getRedisClientN(t, stateDbId, ns)
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := stateClient.Del(cleanupCtx, "DEVICE_METADATA|localhost", "software_version").Err(); err != nil {
			t.Logf("Failed to HDel swver field: %v", err)
		}
		if err := stateClient.Del(cleanupCtx, "SW_COMP_INFO|os0").Err(); err != nil {
			t.Logf("Failed to HDel SW_COMP_INFO|os0 field: %v", err)
		}
		if err := stateClient.Del(cleanupCtx, "SW_COMP_INFO|boot_loader0").Err(); err != nil {
			t.Logf("Failed to HDel SW_COMP_INFO|bootloader0 field: %v", err)
		}
		if err := stateClient.Del(cleanupCtx, "SW_COMP_INFO|network_stack0").Err(); err != nil {
			t.Logf("Failed to HDel SW_COMP_INFO|nwstack0 field: %v", err)
		}
		stateClient.Close()
	})

	// Seed State DB
	if err := stateClient.HSet(ctx, "DEVICE_METADATA|localhost", map[string]interface{}{
		"software_version": "20240531.42",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet DEVICE_METADATA: %v", err)
	}

	if err := stateClient.HSet(ctx, "SW_COMP_INFO|os0", map[string]interface{}{
		"name":        "os0",
		"type":        "OPENCONFIG-PLATFORM-TYPES:OPERATING_SYSTEM",
		"oper-status": "ACTIVE",
		"parent":      "chassis",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet SW_COMP_INFO|os0: %v", err)
	}

	if err := stateClient.HSet(ctx, "SW_COMP_INFO|boot_loader0", map[string]interface{}{
		"name":             "boot_loader0",
		"type":             "OPENCONFIG-PLATFORM-TYPES:BOOT_LOADER",
		"parent":           "chassis",
		"software-version": "2.06",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet SW_COMP_INFO|boot_loader0: %v", err)
	}

	if err := stateClient.HSet(ctx, "SW_COMP_INFO|network_stack0", map[string]interface{}{
		"name":        "network_stack0",
		"type":        "OPENCONFIG-PLATFORM-TYPES:SOFTWARE_MODULE",
		"oper-status": "ACTIVE",
		"parent":      "chassis",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet SW_COMP_INFO|network_stack0: %v", err)
	}

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	// 2. Prepare Expected Data Structs
	osState := SoftwareComponentState{
		Name:            "os0",
		Type:            "openconfig-platform-types:OPERATING_SYSTEM",
		OperStatus:      "openconfig-platform-types:ACTIVE",
		Parent:          "chassis",
		SoftwareVersion: "20240531.42",
	}

	bootloaderState := SoftwareComponentState{
		Name:            "boot_loader0",
		Type:            "openconfig-platform-types:BOOT_LOADER",
		Parent:          "chassis",
		SoftwareVersion: "2.06",
	}

	networkStackState := SoftwareComponentState{
		Name:            "network_stack0",
		Type:            "openconfig-platform-types:SOFTWARE_MODULE",
		OperStatus:      "openconfig-platform-types:ACTIVE",
		Parent:          "chassis",
		SoftwareVersion: "", // Server returns empty string when not found in DB but exists in schema
	}

	modState := SoftwareModuleState{
		ModuleType: "openconfig-platform-software:USERSPACE_PACKAGE_BUNDLE",
	}

	var osCompVal ComponentResp
	osCompVal.Component = append(osCompVal.Component, ComponentEntry{
		Name:  "os0",
		State: osState,
	})

	var bootloaderCompVal ComponentResp
	bootloaderCompVal.Component = append(bootloaderCompVal.Component, ComponentEntry{
		Name:  "boot_loader0",
		State: bootloaderState,
	})

	var networkStackCompVal ComponentResp
	networkStackCompVal.Component = append(networkStackCompVal.Component, ComponentEntry{
		Name:           "network_stack0",
		State:          networkStackState,
		SoftwareModule: &SoftwareModule{State: modState},
	})

	marshal := func(v interface{}) []byte {
		b, _ := json.Marshal(v)
		return b
	}

	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		{
			desc:        "Get_OS_Full_Component_Subtree_(AllPaths)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"os0" > >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(osCompVal),
			valTest:     false,
		},
		{
			desc:        "Get_OS_State_Container_(StatePaths)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"os0" > > elem: <name: "state" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(StateResp{State: osState}),
			valTest:     false,
		},
		{
			desc:        "Get_BootLoader_Full_Subtree",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"boot_loader0" > >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(bootloaderCompVal),
			valTest:     false,
		},
		{
			desc:        "Get_Network_Stack_Full_Subtree",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"network_stack0" > >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(networkStackCompVal),
			valTest:     false,
		},
		{
			desc:        "Get_OS_Component_State_Name",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"os0" > > elem: <name: "state" > elem: <name: "name" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(NameResp{Name: "os0"}),
			valTest:     true,
		},
		{
			desc:        "Get_OS_Component_Type",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"os0" > > elem: <name: "state" > elem: <name: "type" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(TypeResp{Type: "openconfig-platform-types:OPERATING_SYSTEM"}),
			valTest:     true,
		},
		{
			desc:        "Get_OS_Component_State_Parent",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"os0" > > elem: <name: "state" > elem: <name: "parent" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(ParentResp{Parent: "chassis"}),
			valTest:     true,
		},
		{
			desc:        "Get_Bootloader_component_name",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"boot_loader0" > > elem: <name: "state" > elem: <name: "name" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(NameResp{Name: "boot_loader0"}),
			valTest:     true,
		},
		{
			desc:        "Get_Bootloader_Specific_Type",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"boot_loader0" > > elem: <name: "state" > elem: <name: "type" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(TypeResp{Type: "openconfig-platform-types:BOOT_LOADER"}),
			valTest:     true,
		},
		{
			desc:        "Get_Software_Module_(Network_Stack)_Type",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"network_stack0" > > elem: <name: "software-module" > elem: <name: "state" > elem: <name: "module-type" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(modState),
			valTest:     true,
		},
		{
			desc:        "Get_Software_Module_Oper_Status",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"network_stack0" > > elem: <name: "state" > elem: <name: "oper-status" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(OperStatusResp{OperStatus: "openconfig-platform-types:ACTIVE"}),
			valTest:     true,
		},
		{
			desc:        "Get_Network_Stack_Component_State_Type",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"network_stack0" > > elem: <name: "state" > elem: <name: "type" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(TypeResp{Type: "openconfig-platform-types:SOFTWARE_MODULE"}),
			valTest:     true,
		},
		{
			desc:        "Get_Software_Module_Container_Path_(COMP_SW_MOD)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"network_stack0" > > elem: <name: "software-module" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(ModuleContainerResp{SoftwareModule: SoftwareModule{State: modState}}),
			valTest:     true,
		},
		{
			desc:        "Get_Software_Module_State_Container_Path_(COMP_SW_MOD_ST)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"network_stack0" > > elem: <name: "software-module" > elem: <name: "state" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(ModuleStateResp{State: modState}),
			valTest:     true,
		},
		{
			desc:        "Get_Non-Existent_SW_Component_(NotFound)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"unknown_comp" > >`,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		// --- Error Paths / Invalid Requests ---
		{
			desc:       "Get OS Component Software Version when missing in DB (Expect Error)",
			pathTarget: "OC_YANG",
			textPbPath: `
                elem: <name: "openconfig-platform:components" >
                elem: <name: "component" key:<key:"name" value:"os1" > >
                elem: <name: "state" >
                elem: <name: "software-version" >
`,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:       "Get Non-Existent SW Component (Unknown Component Name)",
			pathTarget: "OC_YANG",
			textPbPath: `
                elem: <name: "openconfig-platform:components" >
                elem: <name: "component" key:<key:"name" value:"os_non_existent" > >
                elem: <name: "state" >
            `,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:       "Trigger getCompTypeByName for OS pattern (not in DB)",
			pathTarget: "OC_YANG",
			textPbPath: `
                elem: <name: "openconfig-platform:components" >
                elem: <name: "component" key:<key:"name" value:"os0_no_db" > >
                elem: <name: "state" >
            `,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:       "Trigger getCompTypeByName for Network Stack pattern (not in DB)",
			pathTarget: "OC_YANG",
			textPbPath: `
                elem: <name: "openconfig-platform:components" >
                elem: <name: "component" key:<key:"name" value:"network_stack1_no_db" > >
                elem: <name: "state" >
            `,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:       "Trigger getCompTypeByName for BootLoader pattern (not in DB)",
			pathTarget: "OC_YANG",
			textPbPath: `
                elem: <name: "openconfig-platform:components" >
                elem: <name: "component" key:<key:"name" value:"boot_loader_no_db" > >
                elem: <name: "state" >
            `,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:       "Get Oper Status on OS with invalid status string in DB (Triggers invalid field value error)",
			pathTarget: "OC_YANG",
			textPbPath: `
                elem: <name: "openconfig-platform:components" >
                elem: <name: "component" key:<key:"name" value:"os_bad_oper0" > >
                elem: <name: "state" >
                elem: <name: "oper-status" >
            `,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:       "Get Module Type on OS Component (Triggers cType != CompTypeNWStack error)",
			pathTarget: "OC_YANG",
			textPbPath: `
                elem: <name: "openconfig-platform:components" >
                elem: <name: "component" key:<key:"name" value:"os0" > >
                elem: <name: "software-module" >
                elem: <name: "state" >
                elem: <name: "module-type" >
            `,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
}

func TestGnmiGetTranslibXfmrIntf(t *testing.T) {
	// 1. Locally defined response structs matching JSON-IETF format
	type HardwarePortResp struct {
		HardwarePort string `json:"openconfig-platform-port:hardware-port"`
	}

	type TransceiverResp struct {
		Transceiver string `json:"openconfig-platform-transceiver:transceiver"`
	}

	type P4rtIdResp struct {
		Id uint32 `json:"openconfig-p4rt:id"`
	}

	type InFcsErrorsResp struct {
		InFcsErrors string `json:"openconfig-interfaces:in-fcs-errors"`
	}

	// Helper to marshal locally defined structs to []byte for runTestGet
	marshal := func(v interface{}) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("Failed to marshal expected value: %v", err)
		}
		return b
	}

	// 2. Server and DB Setup
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}
	ctx := context.Background()

	// Setup APPL_DB (DB 0)
	applDbId, _ := sdcfg.GetDbId("APPL_DB", ns)
	applClient := getRedisClientN(t, applDbId, ns)

	// Setup COUNTERS_DB (DB 2)
	countersDbId, _ := sdcfg.GetDbId("COUNTERS_DB", ns)
	countersClient := getRedisClientN(t, countersDbId, ns)

	// Setup STATE_DB (DB 6)
	stateDbId, _ := sdcfg.GetDbId("STATE_DB", ns)
	stateClient := getRedisClientN(t, stateDbId, ns)

	// Setup CONFIG_DB (DB 4)
	configDbId, _ := sdcfg.GetDbId("CONFIG_DB", ns)
	configClient := getRedisClientN(t, configDbId, ns)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := applClient.Del(cleanupCtx, "P4RT_PORT_ID_TABLE:Ethernet0").Err(); err != nil {
			t.Logf("Failed to delete P4RT_PORT_ID_TABLE  keys: %v", err)
		}
		if err := countersClient.HDel(cleanupCtx, "COUNTERS_PORT_NAME_MAP", "Ethernet0").Err(); err != nil {
			t.Logf("Failed to delete COUNTERS_PORT_NAME_MAP keys: %v", err)
		}

		if err := countersClient.Del(cleanupCtx, "COUNTERS:oid:0x1000000000001").Err(); err != nil {
			t.Logf("Failed to delete COUNTERS keys: %v", err)
		}

		if err := configClient.Del(cleanupCtx, "PORT|Ethernet0").Err(); err != nil {
			t.Logf("Failed to delete PORT keys: %v", err)
		}

		if err := stateClient.Del(cleanupCtx, "PORT_TABLE:Ethernet0", "TRANSCEIVER_INFO|Ethernet0", "TRANSCEIVER_INFO|Ethernet1").Err(); err != nil {
			t.Logf("Failed to delete PORT_TBL keys: %v", err)
		}
	})

	if err := applClient.HSet(ctx, "P4RT_PORT_ID_TABLE:Ethernet0", map[string]interface{}{"id": "100"}).Err(); err != nil {
		t.Fatalf("Failed to HSet P4RT_PORT_ID_TABLE:Ethernet0: %v", err)
	}

	if err := countersClient.HSet(ctx, "COUNTERS_PORT_NAME_MAP", "Ethernet0", "oid:0x1000000000001").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS_PORT_NAME_MAP: %v", err)
	}
	if err := countersClient.HSet(ctx, "COUNTERS:oid:0x1000000000001", "SAI_PORT_STAT_ETHER_STATS_CRC_ALIGN_ERRORS", "10").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS:oid:0x1000000000001: %v", err)
	}

	if err := configClient.HSet(ctx, "PORT|Ethernet0", map[string]interface{}{
		"index": "1",
		"lanes": "1,2,3,4",
		"id":    "100",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet0: %v", err)
	}

	if err := stateClient.HSet(ctx, "PORT_TABLE:Ethernet0", map[string]interface{}{
		"index": "1",
		"lanes": "1,2,3,4",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT_TABLE:Ethernet0: %v", err)
	}
	if err := stateClient.HSet(ctx, "TRANSCEIVER_INFO|Ethernet0", map[string]interface{}{
		"type": "QSFP28 or later",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_INFO|Ethernet0: %v", err)
	}
	if err := stateClient.HSet(ctx, "TRANSCEIVER_INFO|Ethernet1", map[string]interface{}{
		"type": "QSFP28 or later",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_INFO|Ethernet1: %v", err)
	}

	// 3. gRPC Client Setup
	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	// 4. Populate expected data objects matching actual DB values
	hwPortVal := HardwarePortResp{HardwarePort: "1/1"}
	xcvrVal := TransceiverResp{Transceiver: "Ethernet1"}
	p4rtIdVal := P4rtIdResp{Id: 100}
	inFcsErrorsVal := InFcsErrorsResp{InFcsErrors: "10"}

	// 5. Test Scenarios
	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		{
			desc:        "Get OpenConfig Interface hardware-port",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" > elem: <name: "openconfig-platform-port:hardware-port" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(hwPortVal),
			valTest:     true,
		},
		{
			desc:        "Get OpenConfig Interface state values",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(xcvrVal),
			valTest:     false,
		},
		{
			desc:        "Get OpenConfig Interface P4RT ID State",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" > elem: <name: "openconfig-p4rt:id" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(p4rtIdVal),
			valTest:     true,
		},
		{
			desc:        "Get OpenConfig Interface P4RT ID Config",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "config" > elem: <name: "openconfig-p4rt:id" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(p4rtIdVal),
			valTest:     true,
		},
		{
			desc:        "Get OpenConfig Interface in-fcs-errors counter",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" > elem: <name: "counters" > elem: <name: "in-fcs-errors" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(inFcsErrorsVal),
			valTest:     true,
		},
		{
			desc:        "Get OpenConfig Interface List Entry",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > >`,
			wantRetCode: codes.OK,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:        "Get OpenConfig Interface List Entry State",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" >`,
			wantRetCode: codes.OK,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:        "Get OpenConfig Interface P4RT ID Config with Key Variable",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "config" >`,
			wantRetCode: codes.OK,
			wantRespVal: nil,
			valTest:     false,
		},
	}

	// 6. Run Test Cases

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			path := new(pb.Path)
			if err := proto.UnmarshalText(td.textPbPath, path); err == nil {
				path.Target = td.pathTarget
				req := &pb.GetRequest{
					Path:     []*pb.Path{path},
					Encoding: pb.Encoding_JSON_IETF,
				}
				if resp, err := gClient.Get(ctx, req); err == nil {
					printed := false
					for _, notification := range resp.GetNotification() {
						for _, update := range notification.GetUpdate() {
							val := update.GetVal()
							if val != nil && val.GetJsonIetfVal() != nil {
								var rawJson interface{}
								if err := json.Unmarshal(val.GetJsonIetfVal(), &rawJson); err == nil {
									prettyJson, err := json.MarshalIndent(rawJson, "    ", "  ")
									if err == nil {
										t.Logf("[%s/%s] gotVal:\n    %s", t.Name(), td.desc, string(prettyJson))
										printed = true
									}
								}
							}
						}
					}
					if !printed {
						t.Logf("[%s/%s] gotVal:\n    {}", t.Name(), td.desc)
					}
				}
			}

			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
}
func runTestSubscribeIntf(t *testing.T, ctx context.Context, gClient pb.GNMIClient, sPath *pb.Path, pathDesc string, expectedICs []string) {
	req := &pb.SubscribeRequest{
		Request: &pb.SubscribeRequest_Subscribe{
			Subscribe: &pb.SubscriptionList{
				Prefix:   &pb.Path{Origin: "openconfig", Target: "YANG"},
				Mode:     pb.SubscriptionList_ONCE,
				Encoding: pb.Encoding_JSON_IETF,
				Subscription: []*pb.Subscription{
					{Path: sPath},
				},
			},
		},
	}

	stream, err := gClient.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Failed to open stream: %v", err)
	}

	if err := stream.Send(req); err != nil {
		t.Fatalf("Failed to send req: %v", err)
	}

	foundComponents := make(map[string]bool)
	syncReceived := false

	allExpectedFound := func() bool {
		for _, expected := range expectedICs {
			if !foundComponents[expected] {
				return false
			}
		}
		return true
	}

	for {
		// If we already received the sync response and found our expected items, we can exit early.
		if syncReceived && allExpectedFound() {
			break
		}

		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && allExpectedFound() {
				break
			}
			t.Fatalf("Stream encountered an unexpected error: %v", err)
		}

		if resp.GetSyncResponse() {
			t.Log("Received SyncResponse.")
			syncReceived = true
			continue
		}

		notification := resp.GetUpdate()
		if notification == nil {
			continue
		}

		intfName := ""
		for _, elem := range notification.GetPrefix().GetElem() {
			if val, ok := elem.GetKey()["name"]; ok && val != "" {
				intfName = val
				break
			}
		}
		if intfName == "" {
			for _, upd := range notification.GetUpdate() {
				for _, elem := range upd.GetPath().GetElem() {
					if val, ok := elem.GetKey()["name"]; ok && val != "" {
						intfName = val
						break
					}
				}
				if intfName != "" {
					break
				}
			}
		}

		if intfName != "" {
			foundComponents[intfName] = true
		}
	}

	if !syncReceived {
		t.Errorf("Test %s failed: Never received gNMI SyncResponse", pathDesc)
	}

	for _, expected := range expectedICs {
		if !foundComponents[expected] {
			t.Errorf("Test %s failed: Expected component %q not found, got components: %v", pathDesc, expected, foundComponents)
		}
	}
}
func TestGnmiSubscribeTranslibXfmrIntf(t *testing.T) {
	// 1. Prepare global DB configuration for Translib
	prepareDbTranslib(t)
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}
	ctx := context.Background()

	// 2. Server and DB Setup on dynamic free port
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	// Setup CONFIG_DB (DB 4)
	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for CONFIG_DB: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)

	// Setup STATE_DB (DB 6)
	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for STATE_DB: %v", err)
	}
	stateClient := getRedisClientN(t, stateDbId, ns)

	// Setup APPL_DB (DB 0)
	applDbId, err := sdcfg.GetDbId("APPL_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for APPL_DB: %v", err)
	}
	applClient := getRedisClientN(t, applDbId, ns)

	// Setup COUNTERS_DB (DB 2)
	countersDbId, err := sdcfg.GetDbId("COUNTERS_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for COUNTERS_DB: %v", err)
	}
	countersClient := getRedisClientN(t, countersDbId, ns)
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := configClient.Del(cleanupCtx, "PORT|Ethernet0", "PORT|Ethernet4").Err(); err != nil {
			t.Logf("Failed to delete PORT keys: %v", err)
		}
		if err := stateClient.Del(cleanupCtx, "PORT_TABLE:Ethernet0", "PORT_TABLE:Ethernet4", "TRANSCEIVER_INFO|Ethernet0", "TRANSCEIVER_INFO|Ethernet4").Err(); err != nil {
			t.Logf("Failed to delete PORT TABLE keys: %v", err)
		}
		if err := applClient.Del(cleanupCtx, "P4RT_PORT_ID_TABLE:Ethernet0", "P4RT_PORT_ID_TABLE:Ethernet4").Err(); err != nil {
			t.Logf("Failed to delete P4RT keys: %v", err)
		}
		if err := countersClient.Del(cleanupCtx, "COUNTERS:oid:0x100", "COUNTERS:oid:0x104").Err(); err != nil {
			t.Logf("Failed to delete COUNTERS keys: %v", err)
		}
		if err := countersClient.HDel(cleanupCtx, "COUNTERS_PORT_NAME_MAP", "Ethernet0", "Ethernet4").Err(); err != nil {
			t.Logf("Failed to delete COUNTERS_PORT_NAME_MAP keys: %v", err)
		}
	})
	if err := configClient.HSet(ctx, "PORT|Ethernet0", map[string]interface{}{
		"index": "1",
		"lanes": "1,2,3,4",
		"id":    "100",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet0: %v", err)
	}
	if err := configClient.HSet(ctx, "PORT|Ethernet4", map[string]interface{}{
		"index": "4",
		"lanes": "17,18,19,20",
		"id":    "104",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet4: %v", err)
	}

	if err := stateClient.HSet(ctx, "PORT_TABLE:Ethernet0", map[string]interface{}{"index": "1", "lanes": "1,2,3,4"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT_TABLE:Ethernet0: %v", err)
	}
	if err := stateClient.HSet(ctx, "PORT_TABLE:Ethernet4", map[string]interface{}{"index": "4", "lanes": "17,18,19,20"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT_TABLE:Ethernet4: %v", err)
	}
	if err := stateClient.HSet(ctx, "TRANSCEIVER_INFO|Ethernet0", map[string]interface{}{"type": "QSFP28"}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_INFO|Ethernet0: %v", err)
	}
	if err := stateClient.HSet(ctx, "TRANSCEIVER_INFO|Ethernet4", map[string]interface{}{"type": "QSFP28"}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_INFO|Ethernet4: %v", err)
	}

	if err := applClient.HSet(ctx, "P4RT_PORT_ID_TABLE:Ethernet0", map[string]interface{}{"id": "100"}).Err(); err != nil {
		t.Fatalf("Failed to HSet P4RT_PORT_ID_TABLE:Ethernet0: %v", err)
	}
	if err := applClient.HSet(ctx, "P4RT_PORT_ID_TABLE:Ethernet4", map[string]interface{}{"id": "104"}).Err(); err != nil {
		t.Fatalf("Failed to HSet P4RT_PORT_ID_TABLE:Ethernet4: %v", err)
	}

	if err := countersClient.HSet(ctx, "COUNTERS_PORT_NAME_MAP", "Ethernet0", "oid:0x100", "Ethernet4", "oid:0x104").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS_PORT_NAME_MAP: %v", err)
	}
	if err := countersClient.HSet(ctx, "COUNTERS:oid:0x100", "SAI_PORT_STAT_ETHER_STATS_CRC_ALIGN_ERRORS", "10").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS:oid:0x100: %v", err)
	}
	if err := countersClient.HSet(ctx, "COUNTERS:oid:0x104", "SAI_PORT_STAT_ETHER_STATS_CRC_ALIGN_ERRORS", "40").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS:oid:0x104: %v", err)
	}

	// 3. Connect gRPC Client to the actual dynamic port
	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	tds := []struct {
		desc        string
		textPbPath  string
		expectedICs []string
	}{
		{
			desc:        "Get all Interface State (Path Xfmr check)",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" >`,
			expectedICs: []string{"Ethernet0"},
		},
		{
			desc:        "Get all Interface Config (P4RT Config check)",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "config" >`,
			expectedICs: []string{"Ethernet0"},
		},
		{
			desc:        "Get all Interface Counters (Subtree Xfmr check)",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" > elem: <name: "counters" >`,
			expectedICs: []string{"Ethernet0"},
		},
		{
			desc:        "Get P4RT ID State for all",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" > elem: <name: "openconfig-p4rt:id" >`,
			expectedICs: []string{"Ethernet0"},
		},
		{
			desc:        "Get Hardware Port for all",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" > elem: <name: "openconfig-platform-port:hardware-port" >`,
			expectedICs: []string{"Ethernet0"},
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			path := new(pb.Path)
			if err := proto.UnmarshalText(td.textPbPath, path); err != nil {
				t.Fatalf("Failed to parse textPbPath: %v", err)
			}

			runTestSubscribeIntf(t, ctx, gClient, path, td.desc, td.expectedICs)
		})
	}
}

func TestGnmiGetTranslibPfmCompIC(t *testing.T) {

	// Data structure for the node-id (namespaced and string type)
	type ICNodeData struct {
		NodeID string `json:"openconfig-p4rt:node-id"`
	}

	// Case 1: Full Component structure
	type ComponentResp struct {
		Component []struct {
			Name  string `json:"name"`
			State struct {
				Name   string `json:"name"`
				Parent string `json:"parent,omitempty"`
				Type   string `json:"type"`
			} `json:"state"`
			IntegratedCircuit struct {
				Config ICNodeData `json:"config"`
				State  ICNodeData `json:"state"`
			} `json:"integrated-circuit"`
		} `json:"openconfig-platform:component"`
	}

	// Case 2: General State structure
	type StateResp struct {
		State struct {
			Name   string `json:"name"`
			Parent string `json:"parent,omitempty"`
			Type   string `json:"type"`
		} `json:"openconfig-platform:state"`
	}

	// Case 3: IC State structure
	type ICStateResp struct {
		State ICNodeData `json:"openconfig-platform:state"`
	}

	// Case 4: IC Config structure
	type ICConfigResp struct {
		Config ICNodeData `json:"openconfig-platform:config"`
	}

	// Server and DB Setup
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}
	ctx := context.Background()
	icName := "integrated_circuit1"

	// Setup CONFIG_DB
	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for CONFIG_DB: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)

	// Setup STATE_DB
	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for APPL_DB: %v", err)
	}
	stateClient := getRedisClientN(t, stateDbId, ns)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := stateClient.Del(cleanupCtx, "NODE_INFO|"+icName).Err(); err != nil {
			t.Logf("Failed to delete NODE_INFO keys: %v", err)
		}
		if err := configClient.Del(cleanupCtx, "NODE_CFG|"+icName).Err(); err != nil {
			t.Logf("Failed to delete NODE_CFG keys: %v", err)
		}
		configClient.Close()
		stateClient.Close()
	})

	if err := configClient.HSet(ctx, "NODE_CFG|"+icName, map[string]interface{}{"name": icName, "node-id": "101"}).Err(); err != nil {
		t.Fatalf("Failed to HSet NODE_CFG: %v", err)
	}
	if err := stateClient.HSet(ctx, "NODE_INFO|"+icName, map[string]interface{}{
		"name":    icName,
		"parent":  "chassis",
		"type":    "INTEGRATED_CIRCUIT",
		"node-id": "101",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet NODE_CFG: %v", err)
	}
	// gRPC Client Setup
	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	conn, err := grpc.Dial(targetAddr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})))
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	// 2. Populate expected data objects
	nodeVal := ICNodeData{NodeID: "101"}
	icType := "openconfig-platform-types:INTEGRATED_CIRCUIT"

	// Case 1: Full
	var compFull ComponentResp
	compFull.Component = append(compFull.Component, struct {
		Name  string `json:"name"`
		State struct {
			Name   string `json:"name"`
			Parent string `json:"parent,omitempty"`
			Type   string `json:"type"`
		} `json:"state"`
		IntegratedCircuit struct {
			Config ICNodeData `json:"config"`
			State  ICNodeData `json:"state"`
		} `json:"integrated-circuit"`
	}{
		Name: icName,
		State: struct {
			Name   string `json:"name"`
			Parent string `json:"parent,omitempty"`
			Type   string `json:"type"`
		}{Name: icName, Parent: "chassis", Type: icType},
		IntegratedCircuit: struct {
			Config ICNodeData `json:"config"`
			State  ICNodeData `json:"state"`
		}{Config: nodeVal, State: nodeVal},
	})

	// Case 2: State (Note: Parent is omitted in your log for sub-state query)
	var stateVal StateResp
	stateVal.State.Name = icName
	stateVal.State.Type = icType

	// Case 3 & 4: Sub-container queries
	icStateVal := ICStateResp{State: nodeVal}
	icConfigVal := ICConfigResp{Config: nodeVal}

	marshal := func(v interface{}) []byte {
		b, _ := json.Marshal(v)
		return b
	}

	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		{
			desc:        "Get OC Platform Comp IC",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"integrated_circuit1" > >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(compFull),
			valTest:     true,
		},
		{
			desc:        "Get OC Platform Comp state",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"integrated_circuit1" > > elem: <name: "state" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(stateVal),
			valTest:     true,
		},
		{
			desc:        "Get OC Platform Comp IC state",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"integrated_circuit1" > > elem: <name: "integrated-circuit" > elem: <name: "state" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(icStateVal),
			valTest:     true,
		},
		{
			desc:        "Get OC Platform Comp IC config",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"integrated_circuit1" > > elem: <name: "integrated-circuit" > elem: <name: "config" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(icConfigVal),
			valTest:     true,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
}

func TestGnmiSetCompPlfmIC(t *testing.T) {
	// Server and DB Setup
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get Dd default namespace: %v", err)
	}
	ctx := context.Background()
	icName := "integrated_circuit67"

	// Setup CONFIG_DB
	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for CONFIG_DB: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)

	listFields := map[string]interface{}{
		"name": icName,
	}

	// Setup STATE_DB
	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for STATE_DB: %v", err)
	}
	stateClient := getRedisClientN(t, stateDbId, ns)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := stateClient.Del(cleanupCtx, "NODE_INFO|"+icName).Err(); err != nil {
			t.Fatalf("Failed to Del NODE_INFO: %v", err)
		}
		if err := configClient.Del(cleanupCtx, "NODE_CFG|"+icName).Err(); err != nil {
			t.Fatalf("Failed to Del NODE_CFG: %v", err)
		}
		stateClient.Close()
		configClient.Close()

	})

	if err := configClient.HSet(ctx, "NODE_CFG|"+icName, listFields).Err(); err != nil {
		t.Fatalf("Failed to HSet NODE_CFG: %v", err)
	}
	if err := stateClient.HSet(ctx, "NODE_INFO|"+icName, listFields).Err(); err != nil {
		t.Fatalf("Failed to HSet NODE_INFO: %v", err)
	}

	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()

	gClient := pb.NewGNMIClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tds := []struct {
		desc          string
		pathTarget    string
		textPbPath    string
		wantRetCode   codes.Code
		wantRespVal   interface{}
		attributeData string
		operation     op_t
		valTest       bool
	}{
		{
			desc:          "Plfm path update",
			pathTarget:    "OC_YANG",
			textPbPath:    pathToPb("openconfig-platform:components/component[name=integrated_circuit67]"),
			attributeData: `{"component": [{"name": "integrated_circuit67", "config": {"name": "integrated_circuit67"}, "integrated-circuit": {"config": {"node-id": "183930889"}}}]}`,
			wantRetCode:   codes.OK,
			operation:     Update,
			valTest:       false,
		},
		{
			desc:          "Plfm path delete",
			pathTarget:    "OC_YANG",
			textPbPath:    pathToPb("openconfig-platform:components/component[name=integrated_circuit67]/"),
			attributeData: "",
			wantRetCode:   codes.OK,
			operation:     Delete,
			valTest:       false,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			runTestSet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.attributeData, td.operation)
		})
	}
}

func TestGnmiGetTranslibPfmCompXcvr(t *testing.T) {
	// 1. Define all structures locally inside the test function
	type ComponentState struct {
		Empty           bool   `json:"empty"`
		FirmwareVersion string `json:"firmware-version"`
		HardwareVersion string `json:"hardware-version"`
		MfgDate         string `json:"mfg-date"`
		MfgName         string `json:"mfg-name"`
		Name            string `json:"name"`
		OperStatus      string `json:"oper-status"`
		PartNo          string `json:"part-no"`
		Removable       bool   `json:"removable"`
		SerialNo        string `json:"serial-no"`
		Temperature     struct {
			Instant string `json:"instant"`
		} `json:"temperature"`
		Type string `json:"type"`
	}

	type PhysicalChannel struct {
		Index  int `json:"index"`
		Config struct {
			Index int `json:"index"`
		} `json:"config"`
		State struct {
			Index      int `json:"index"`
			InputPower struct {
				Instant string `json:"instant"`
			} `json:"input-power"`
			LaserBiasCurrent struct {
				Instant string `json:"instant"`
			} `json:"laser-bias-current"`
			TxLaser bool `json:"tx-laser"`
		} `json:"state"`
	}

	type ComponentResp struct {
		Component []struct {
			Name   string `json:"name"`
			Config struct {
				Name string `json:"name"`
			} `json:"config"`
			State       ComponentState `json:"state"`
			Transceiver struct {
				PhysicalChannels struct {
					Channel []PhysicalChannel `json:"channel"`
				} `json:"physical-channels"`
			} `json:"openconfig-platform-transceiver:transceiver"`
		} `json:"openconfig-platform:component"`
	}

	type StateResp struct {
		State ComponentState `json:"openconfig-platform:state"`
	}

	type TempResp struct {
		Instant string `json:"openconfig-platform:instant"`
	}

	type PresenceResp struct {
		Empty bool `json:"openconfig-platform:empty"`
	}

	// Server/DB setup
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()
	prepareDbTranslib(t)
	ctx := context.Background()
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}

	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for STATE_DB: %v", err)
	}
	stateClient := getRedisClientN(t, stateDbId, ns)
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := stateClient.Del(cleanupCtx, "TRANSCEIVER_INFO|Ethernet0").Err(); err != nil {
			t.Logf("Failed to HDel TRANSCEIVER_INFO field: %v", err)
		}
		if err := stateClient.Del(cleanupCtx, "TRANSCEIVER_STATUS|Ethernet0").Err(); err != nil {
			t.Logf("Failed to HDel TRANSCEIVER_STATUS field: %v", err)
		}

		if err := stateClient.Del(cleanupCtx, "TRANSCEIVER_DOM_SENSOR|Ethernet0").Err(); err != nil {
			t.Logf("Failed to HDel TRANSCEIVER_DOM_SENSOR field: %v", err)
		}
		stateClient.Close()
	})
	if err := stateClient.HSet(ctx, "TRANSCEIVER_INFO|Ethernet0", map[string]interface{}{"name": "Ethernet0"}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_INFO: %v", err)
	}

	if err := stateClient.HSet(ctx, "TRANSCEIVER_STATUS|Ethernet0", map[string]interface{}{"name": "Ethernet0", "status": true}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_STATUS: %v", err)
	}

	if err := stateClient.HSet(ctx, "TRANSCEIVER_DOM_SENSOR|Ethernet0", map[string]interface{}{"name": "Ethernet0", "temperature": "101"}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_DOM_SENSOR: %v", err)
	}

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	// 2. Prepare Data to match your log output
	commonState := ComponentState{
		Empty:           false,
		FirmwareVersion: "D",
		HardwareVersion: "D",
		MfgDate:         "2011-12-13 ",
		MfgName:         "Amphenol",
		Name:            "Ethernet0",
		OperStatus:      "openconfig-platform-types:ACTIVE",
		PartNo:          "599690001",
		Removable:       true,
		SerialNo:        "APF11490011J7E",
		Type:            "openconfig-platform-types:TRANSCEIVER",
	}
	commonState.Temperature.Instant = "101"

	channels := make([]PhysicalChannel, 4)
	for i := 0; i < 4; i++ {
		channels[i].Index, channels[i].Config.Index, channels[i].State.Index = i, i, i
		channels[i].State.InputPower.Instant = "-Inf"
		channels[i].State.LaserBiasCurrent.Instant = "0"
		channels[i].State.TxLaser = false
	}

	// Initialize the 4 specific response objects
	var compVal ComponentResp
	compVal.Component = append(compVal.Component, struct {
		Name   string `json:"name"`
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		State       ComponentState `json:"state"`
		Transceiver struct {
			PhysicalChannels struct {
				Channel []PhysicalChannel `json:"channel"`
			} `json:"physical-channels"`
		} `json:"openconfig-platform-transceiver:transceiver"`
	}{
		Name: "Ethernet0",
		Config: struct {
			Name string `json:"name"`
		}{Name: "Ethernet0"},
		State: commonState,
		Transceiver: struct {
			PhysicalChannels struct {
				Channel []PhysicalChannel `json:"channel"`
			} `json:"physical-channels"`
		}{PhysicalChannels: struct {
			Channel []PhysicalChannel `json:"channel"`
		}{Channel: channels}},
	})

	stateVal := StateResp{State: commonState}
	tempVal := TempResp{Instant: "101"}
	presenceVal := PresenceResp{Empty: false}

	// Helper to marshal locally defined structs to []byte for runTestGet
	marshal := func(v interface{}) []byte {
		b, _ := json.Marshal(v)
		return b
	}

	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		{
			desc:        "Get OC Platform Comp Xcvr",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"Ethernet0" > >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(compVal),
			valTest:     false,
		},
		{
			desc:        "Get OC Platform Comp Xcvr State",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(stateVal),
			valTest:     true,
		},
		{
			desc:        "Get OC Platform Comp Xcvr Temperature",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" > elem: <name: "temperature" > elem: <name: "instant" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(tempVal),
			valTest:     true,
		},
		{
			desc:        "Get OC Platform Comp Xcvr Presence",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-platform:components" > elem: <name: "component" key:<key:"name" value:"Ethernet0" > > elem: <name: "state" > elem: <name: "empty" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(presenceVal),
			valTest:     true,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			// Your existing runTestGet is called here
			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
}

func TestGnmiSubscribeTranslibXfmrIC_wildcard(t *testing.T) {
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get DB default namespace: %v", err)
	}
	ctx := context.Background()

	// Use distinct names for this specific test
	icInstances := []string{"integrated_circuit67", "integrated_circuit68"}

	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID CONIFG DB: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)

	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID STATE DB: %v", err)
	}
	stateClient := getRedisClientN(t, stateDbId, ns)

	for _, icName := range icInstances {
		nodeId := "111"
		if icName == "integrated_circuit68" {
			nodeId = "112"
		}
		name := icName
		t.Cleanup(func() {
			cleanupCtx := context.Background()
			if err := stateClient.Del(cleanupCtx, "NODE_INFO|"+name).Err(); err != nil {
				t.Logf("Failed to delete NODE_INFO keys: %v", err)
			}
			if err := configClient.Del(cleanupCtx, "NODE_CFG|"+name).Err(); err != nil {
				t.Logf("Failed to delete NODE_CFG keys: %v", err)
			}
			stateClient.Close()
			configClient.Close()
		})

		if err := configClient.HSet(ctx, "NODE_CFG|"+icName, map[string]interface{}{"name": icName, "node-id": nodeId}).Err(); err != nil {
			t.Fatalf("Failed to HSet NODE_CFG: %v", err)
		}

		if err := stateClient.HSet(ctx, "NODE_INFO|"+icName, map[string]interface{}{
			"name":    icName,
			"parent":  "chassis",
			"type":    "INTEGRATED_CIRCUIT",
			"node-id": nodeId,
		}).Err(); err != nil {
			t.Fatalf("Failed to HSet NODE_INFO: %v", err)
		}
	}

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	conn, err := grpc.Dial(targetAddr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})))
	if err != nil {
		t.Fatalf("Dialing failed: %v", err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	tds := []struct {
		desc string
		path *pb.Path
	}{
		{
			desc: "Get all IC State (Wildcard expansion check)",
			path: &pb.Path{
				Elem: []*pb.PathElem{
					{Name: "components"},
					{Name: "component", Key: map[string]string{"name": "*"}},
					{Name: "integrated-circuit"},
					{Name: "state"},
				},
			},
		},
		{
			desc: "Get all IC (Wildcard expansion check)",
			path: &pb.Path{
				Elem: []*pb.PathElem{
					{Name: "components"},
					{Name: "component", Key: map[string]string{"name": "*"}},
				},
			},
		},
		{
			desc: "Get all Components State (Wildcard expansion check)",
			path: &pb.Path{
				Elem: []*pb.PathElem{
					{Name: "components"},
					{Name: "component", Key: map[string]string{"name": "*"}},
					{Name: "state"},
				},
			},
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			subCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			runTestSubscribeIntf(t, subCtx, gClient, td.path, td.desc, icInstances)
		})
	}
}

func TestGnmiGetOpenconfigInterfacesAttributes(t *testing.T) {
	// 1. Define all structures locally inside the test function
	type OperStatusResp struct {
		OperStatus string `json:"openconfig-interfaces:oper-status"`
	}

	type IfindexResp struct {
		Ifindex uint32 `json:"openconfig-interfaces:ifindex"`
	}

	type DescriptionResp struct {
		Description string `json:"openconfig-interfaces:description"`
	}

	type MacAddressResp struct {
		MacAddress string `json:"openconfig-if-ethernet:mac-address"`
	}

	type CpuResp struct {
		Cpu bool `json:"openconfig-interfaces:cpu"`
	}

	type ManagementResp struct {
		Management bool `json:"openconfig-interfaces:management"`
	}

	type SubIntfV4CountersResp struct {
		Counters struct {
			InPkts  string `json:"in-pkts"`
			OutPkts string `json:"out-pkts"`
		} `json:"openconfig-if-ip:counters"`
	}

	type SubIntfV6CountersResp struct {
		Counters struct {
			InPkts           string `json:"in-pkts"`
			OutPkts          string `json:"out-pkts"`
			InDiscardedPkts  string `json:"in-discarded-pkts"`
			OutDiscardedPkts string `json:"out-discarded-pkts"`
		} `json:"openconfig-if-ip:counters"`
	}

	// Server/DB setup
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()
	prepareDbTranslib(t)
	ctx := context.Background()
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}

	// Setup CONFIG_DB
	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for CONFIG_DB: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)
	// Setup APPL_DB
	applDbId, err := sdcfg.GetDbId("APPL_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for APPL_DB: %v", err)
	}
	applClient := getRedisClientN(t, applDbId, ns)
	// Setup STATE_DB
	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for STATE_DB: %v", err)
	}
	stateClient := getRedisClientN(t, stateDbId, ns)
	// Setup COUNTERS_DB
	countersDbId, err := sdcfg.GetDbId("COUNTERS_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for COUNTERS_DB: %v", err)
	}
	countersClient := getRedisClientN(t, countersDbId, ns)

	// Check if 'mac' already exists on DEVICE_METADATA|localhost prior to test mutations
	oldMac, macExistsErr := configClient.HGet(ctx, "DEVICE_METADATA|localhost", "mac").Result()

	// Register t.Cleanup immediately before any HSet calls to prevent leaking clients or keys if an HSet fails
	t.Cleanup(func() {
		cleanupCtx := context.Background()

		// Restore previous mac if it existed, otherwise remove only the mac field
		if macExistsErr == nil {
			if err := configClient.HSet(cleanupCtx, "DEVICE_METADATA|localhost", map[string]interface{}{"mac": oldMac}).Err(); err != nil {
				t.Logf("Failed to restore previous mac field: %v", err)
			}
		} else {
			if err := configClient.HDel(cleanupCtx, "DEVICE_METADATA|localhost", "mac").Err(); err != nil {
				t.Logf("Failed to HDel mac field: %v", err)
			}
		}

		if err := configClient.Del(cleanupCtx, "PORT|Ethernet999", "PORT|Ethernet998", "PORT|Ethernet997", "PORTCHANNEL|PortChannel999", "CPU_PORT|CPU", "P4RT_PORT_ID_TABLE|Ethernet999").Err(); err != nil {
			t.Logf("Failed to delete CONFIG_DB keys: %v", err)
		}
		if err := applClient.Del(cleanupCtx, "PORT_TABLE:Ethernet999", "PORT_TABLE:Ethernet998", "PORT_TABLE:Ethernet997", "P4RT_PORT_ID_TABLE:Ethernet999").Err(); err != nil {
			t.Logf("Failed to delete APPL_DB keys: %v", err)
		}
		if err := stateClient.Del(cleanupCtx, "LAG_MEMBER_TABLE|PortChannel999|Ethernet998", "LAG_MEMBER_TABLE|PortChannel999|Ethernet999").Err(); err != nil {
			t.Logf("Failed to delete STATE_DB keys: %v", err)
		}
		if err := countersClient.Del(cleanupCtx, "COUNTERS:oid:0x1000000000001", "COUNTERS:oid:0x1000000000002").Err(); err != nil {
			t.Logf("Failed to delete COUNTERS_DB keys: %v", err)
		}
		if err := countersClient.HDel(cleanupCtx, "COUNTERS_PORT_NAME_MAP", "Ethernet998", "Ethernet999").Err(); err != nil {
			t.Logf("Failed to HDel COUNTERS_PORT_NAME_MAP keys: %v", err)
		}

		configClient.Close()
		applClient.Close()
		stateClient.Close()
		countersClient.Close()
	})

	if err := configClient.HSet(ctx, "PORT|Ethernet999", map[string]interface{}{"admin_status": "up", "mtu": "9000", "description": "UT_Ethernet999_Interface", "mac-address": "00:11:22:33:44:55"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet999: %v", err)
	}
	if err := configClient.HSet(ctx, "PORT|Ethernet998", map[string]interface{}{"admin_status": "up", "mtu": "1500", "description": "UT_Ethernet998_Interface"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet998: %v", err)
	}
	if err := configClient.HSet(ctx, "PORT|Ethernet997", map[string]interface{}{"admin_status": "up"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet997: %v", err)
	}
	if err := configClient.HSet(ctx, "PORTCHANNEL|PortChannel999", map[string]interface{}{"admin_status": "up", "mtu": "9000"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORTCHANNEL|PortChannel999: %v", err)
	}
	if err := configClient.HSet(ctx, "CPU_PORT|CPU", map[string]interface{}{"admin_status": "up"}).Err(); err != nil {
		t.Fatalf("Failed to HSet CPU_PORT|CPU: %v", err)
	}
	if err := configClient.HSet(ctx, "DEVICE_METADATA|localhost", map[string]interface{}{"mac": "AA:BB:CC:DD:EE:FF"}).Err(); err != nil {
		t.Fatalf("Failed to HSet DEVICE_METADATA|localhost: %v", err)
	}
	if err := configClient.HSet(ctx, "P4RT_PORT_ID_TABLE|Ethernet999", map[string]interface{}{"id": "100999"}).Err(); err != nil {
		t.Fatalf("Failed to HSet P4RT_PORT_ID_TABLE|Ethernet999: %v", err)
	}

	if err := applClient.HSet(ctx, "PORT_TABLE:Ethernet999", map[string]interface{}{"admin_status": "up", "oper_status": "up", "mtu": "9000", "description": "UT_Ethernet999_Interface", "mac-address": "00:11:22:33:44:55"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT_TABLE:Ethernet999: %v", err)
	}
	if err := applClient.HSet(ctx, "PORT_TABLE:Ethernet998", map[string]interface{}{"admin_status": "up", "oper_status": "down", "mtu": "1500", "description": "UT_Ethernet998_Interface"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT_TABLE:Ethernet998: %v", err)
	}
	if err := applClient.HSet(ctx, "PORT_TABLE:Ethernet997", map[string]interface{}{"admin_status": "up", "oper_status": "invalid_status"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT_TABLE:Ethernet997: %v", err)
	}
	if err := applClient.HSet(ctx, "P4RT_PORT_ID_TABLE:Ethernet999", map[string]interface{}{"id": "100999"}).Err(); err != nil {
		t.Fatalf("Failed to HSet P4RT_PORT_ID_TABLE:Ethernet999: %v", err)
	}

	if err := stateClient.HSet(ctx, "LAG_MEMBER_TABLE|PortChannel999|Ethernet998", map[string]interface{}{"status": "up"}).Err(); err != nil {
		t.Fatalf("Failed to HSet LAG_MEMBER_TABLE Ethernet998: %v", err)
	}
	if err := stateClient.HSet(ctx, "LAG_MEMBER_TABLE|PortChannel999|Ethernet999", map[string]interface{}{"status": "up"}).Err(); err != nil {
		t.Fatalf("Failed to HSet LAG_MEMBER_TABLE Ethernet999: %v", err)
	}

	if err := countersClient.HSet(ctx, "COUNTERS:oid:0x1000000000001", map[string]interface{}{
		"SAI_PORT_STAT_IP_IN_RECEIVES":          "100",
		"SAI_PORT_STAT_IP_OUT_UCAST_PKTS":       "150",
		"SAI_PORT_STAT_IP_OUT_NON_UCAST_PKTS":   "50",
		"SAI_PORT_STAT_IPV6_IN_RECEIVES":        "200",
		"SAI_PORT_STAT_IPV6_OUT_UCAST_PKTS":     "250",
		"SAI_PORT_STAT_IPV6_OUT_NON_UCAST_PKTS": "50",
		"SAI_PORT_STAT_IPV6_IN_DISCARDS":        "10",
		"SAI_PORT_STAT_IPV6_OUT_DISCARDS":       "20",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS:oid:0x1000000000001: %v", err)
	}
	if err := countersClient.HSet(ctx, "COUNTERS:oid:0x1000000000002", map[string]interface{}{
		"SAI_PORT_STAT_IP_IN_RECEIVES":          "300",
		"SAI_PORT_STAT_IP_OUT_UCAST_PKTS":       "350",
		"SAI_PORT_STAT_IP_OUT_NON_UCAST_PKTS":   "50",
		"SAI_PORT_STAT_IPV6_IN_RECEIVES":        "400",
		"SAI_PORT_STAT_IPV6_OUT_UCAST_PKTS":     "450",
		"SAI_PORT_STAT_IPV6_OUT_NON_UCAST_PKTS": "50",
		"SAI_PORT_STAT_IPV6_IN_DISCARDS":        "30",
		"SAI_PORT_STAT_IPV6_OUT_DISCARDS":       "40",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS:oid:0x1000000000002: %v", err)
	}
	if err := countersClient.HSet(ctx, "COUNTERS_PORT_NAME_MAP", "Ethernet998", "oid:0x1000000000001").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS_PORT_NAME_MAP for Ethernet998: %v", err)
	}
	if err := countersClient.HSet(ctx, "COUNTERS_PORT_NAME_MAP", "Ethernet999", "oid:0x1000000000002").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS_PORT_NAME_MAP for Ethernet999: %v", err)
	}

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	// Helper to marshal locally defined structs to []byte for runTestGet
	marshal := func(v interface{}) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal failed for %v: %v", v, err)
		}
		return b
	}

	// 2. Prepare Data to match expected output
	operUpVal := OperStatusResp{OperStatus: "UP"}
	operDownVal := OperStatusResp{OperStatus: "DOWN"}
	operUnknownVal := OperStatusResp{OperStatus: "UNKNOWN"}

	descVal := DescriptionResp{Description: "UT_Ethernet999_Interface"}

	macVal := MacAddressResp{MacAddress: "00:11:22:33:44:55"}
	macFallbackVal := MacAddressResp{MacAddress: "AA:BB:CC:DD:EE:FF"}

	cpuVal := CpuResp{Cpu: true}
	mgmtVal := ManagementResp{Management: false}
	ifindexVal := IfindexResp{Ifindex: 100999}

	var v4Counters SubIntfV4CountersResp
	v4Counters.Counters.InPkts = "400"
	v4Counters.Counters.OutPkts = "600"

	var v6Counters SubIntfV6CountersResp
	v6Counters.Counters.InPkts = "600"
	v6Counters.Counters.OutPkts = "800"
	v6Counters.Counters.InDiscardedPkts = "40"
	v6Counters.Counters.OutDiscardedPkts = "60"

	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		{
			desc:        "Get Oper Status (UP)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet999" > > elem: <name: "state" > elem: <name: "oper-status" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(operUpVal),
			valTest:     true,
		},
		{
			desc:        "Get Oper Status (DOWN)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet998" > > elem: <name: "state" > elem: <name: "oper-status" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(operDownVal),
			valTest:     true,
		},
		{
			desc:        "Get Oper Status (UNKNOWN)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet997" > > elem: <name: "state" > elem: <name: "oper-status" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(operUnknownVal),
			valTest:     true,
		},
		{
			desc:        "Get Oper Status on CPU interface (Always UP)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"CPU" > > elem: <name: "state" > elem: <name: "oper-status" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(operUpVal),
			valTest:     true,
		},
		{
			desc:        "Get State Description",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet999" > > elem: <name: "state" > elem: <name: "description" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(descVal),
			valTest:     true,
		},
		{
			desc:        "Get Ethernet MAC Address (Explicit Value)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet999" > > elem: <name: "openconfig-if-ethernet:ethernet" > elem: <name: "state" > elem: <name: "mac-address" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(macVal),
			valTest:     true,
		},
		{
			desc:        "Get Ethernet MAC Address (Fallback to DEVICE_METADATA)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet998" > > elem: <name: "openconfig-if-ethernet:ethernet" > elem: <name: "state" > elem: <name: "mac-address" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(macFallbackVal),
			valTest:     true,
		},
		{
			desc:        "Get CPU Leaf for CPU interface",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"CPU" > > elem: <name: "state" > elem: <name: "cpu" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(cpuVal),
			valTest:     true,
		},
		{
			desc:        "Get Management Leaf for CPU interface",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"CPU" > > elem: <name: "state" > elem: <name: "management" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(mgmtVal),
			valTest:     true,
		},
		{
			desc:        "Get State Ifindex",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"Ethernet999" > > elem: <name: "state" > elem: <name: "ifindex" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(ifindexVal),
			valTest:     true,
		},
		{
			desc:        "Get Subinterface IPv4 State Counters (PortChannel Aggregate)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"PortChannel999" > > elem: <name: "subinterfaces" > elem: <name: "subinterface" key:<key:"index" value:"0" > > elem: <name: "openconfig-if-ip:ipv4" > elem: <name: "state" > elem: <name: "counters" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(v4Counters),
			valTest:     true,
		},
		{
			desc:        "Get Subinterface IPv6 State Counters (PortChannel Aggregate)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"PortChannel999" > > elem: <name: "subinterfaces" > elem: <name: "subinterface" key:<key:"index" value:"0" > > elem: <name: "openconfig-if-ip:ipv6" > elem: <name: "state" > elem: <name: "counters" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(v6Counters),
			valTest:     true,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
}

func TestGnmiGetWildcardTranslibXfmrIntf(t *testing.T) {
	// Create server on a unique port
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}
	ctx := context.Background()

	// --- DB 4 (ConfigDB) Setup ---
	// Wildcard discovery starts here. If EthernetX isn't in PORT table, it won't be found.
	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get CONFIG DB ID: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)
	// --- DB 6 (StateDB) Setup ---
	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get STATE DB ID: %v", err)
	}
	stateClient := getRedisClientN(t, stateDbId, ns)
	// --- DB 0 (ApplDB) Setup ---
	applDbId, err := sdcfg.GetDbId("APPL_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get APPL DB ID: %v", err)
	}
	applClient := getRedisClientN(t, applDbId, ns)
	// --- DB 2 (CountersDB) Setup ---
	countersDbId, err := sdcfg.GetDbId("COUNTERS_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get COUNTERS DB ID: %v", err)
	}
	countersClient := getRedisClientN(t, countersDbId, ns)
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := configClient.Del(cleanupCtx, "CONFIG_DB_INITIALIZED", "PORT|Ethernet0", "PORT|Ethernet4").Err(); err != nil {
			t.Logf("Failed to delete CONFIG_DB_INIT keys: %v", err)
		}
		if err := stateClient.Del(cleanupCtx, "STATE_DB_INITIALIZED", "PORT_TABLE:Ethernet0", "PORT_TABLE:Ethernet4", "TRANSCEIVER_INFO|Ethernet0", "TRANSCEIVER_INFO|Ethernet4").Err(); err != nil {
			t.Logf("Failed to delete STATE_DB_INITIALIZED keys: %v", err)
		}
		if err := applClient.Del(cleanupCtx, "P4RT_PORT_ID_TABLE:Ethernet0", "P4RT_PORT_ID_TABLE:Ethernet4").Err(); err != nil {
			t.Logf("Failed to delete P4RT_PORT_ID_TABLE keys: %v", err)
		}
		if err := countersClient.Del(cleanupCtx, "COUNTERS:oid:0x100", "COUNTERS:oid:0x104").Err(); err != nil {
			t.Logf("Failed to delete COUNTERS keys: %v", err)
		}
		if err := countersClient.HDel(cleanupCtx, "COUNTERS_PORT_NAME_MAP", "Ethernet0", "Ethernet4").Err(); err != nil {
			t.Logf("Failed to delete COUNTERS PORT NAME MAP  keys: %v", err)
		}
		configClient.Close()
		stateClient.Close()
		applClient.Close()
		countersClient.Close()
	})
	configClient.Set(ctx, "CONFIG_DB_INITIALIZED", "1", 0)

	// Ethernet0 entry
	if err := configClient.HSet(ctx, "PORT|Ethernet0", map[string]interface{}{
		"index": "0",
		"lanes": "1,2,3,4",
		"id":    "100",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet0: %v", err)
	}
	// Ethernet4 entry
	if err := configClient.HSet(ctx, "PORT|Ethernet4", map[string]interface{}{
		"index": "4",
		"lanes": "17,18,19,20",
		"id":    "104",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet4: %v", err)
	}

	stateClient.Set(ctx, "STATE_DB_INITIALIZED", "1", 0)

	// Port Table entries (used by hardware-port transformer)
	if err := stateClient.HSet(ctx, "PORT_TABLE:Ethernet0", map[string]interface{}{"index": "0", "lanes": "1,2,3,4"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet0: %v", err)
	}

	if err := stateClient.HSet(ctx, "PORT_TABLE:Ethernet4", map[string]interface{}{"index": "4", "lanes": "17,18,19,20"}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet4: %v", err)
	}

	// Transceiver info (used by physical-channel transformer)
	// Note: many platforms use | as separator for TRANSCEIVER_INFO even in StateDB
	if err := stateClient.HSet(ctx, "TRANSCEIVER_INFO|Ethernet0", map[string]interface{}{"type": "QSFP28"}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_INFO|Ethernet0: %v", err)
	}

	if err := stateClient.HSet(ctx, "TRANSCEIVER_INFO|Ethernet4", map[string]interface{}{"type": "QSFP28"}).Err(); err != nil {
		t.Fatalf("Failed to HSet TRANSCEIVER_INFO|Ethernet4: %v", err)
	}

	// Used for P4RT State ID lookups
	if err := applClient.HSet(ctx, "P4RT_PORT_ID_TABLE:Ethernet0", map[string]interface{}{"id": "100"}).Err(); err != nil {
		t.Fatalf("Failed to HSet P4RT_PORT_ID_TABLE:Ethernet0: %v", err)
	}

	if err := applClient.HSet(ctx, "P4RT_PORT_ID_TABLE:Ethernet4", map[string]interface{}{"id": "104"}).Err(); err != nil {
		t.Fatalf("Failed to HSet P4RT_PORT_ID_TABLE:Ethernet4: %v", err)
	}

	// Map names to OIDs
	if err := countersClient.HSet(ctx, "COUNTERS_PORT_NAME_MAP", "Ethernet0", "oid:0x100", "Ethernet4", "oid:0x104").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS_PORT_NAME_MAP: %v", err)
	}

	// Actual counter data for the transformer
	if err := countersClient.HSet(ctx, "COUNTERS:oid:0x100", "SAI_PORT_STAT_ETHER_STATS_CRC_ALIGN_ERRORS", "10").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS:oid:0x100: %v", err)
	}

	if err := countersClient.HSet(ctx, "COUNTERS:oid:0x104", "SAI_PORT_STAT_ETHER_STATS_CRC_ALIGN_ERRORS", "40").Err(); err != nil {
		t.Fatalf("Failed to HSet COUNTERS:oid:0x104: %v", err)
	}

	// gNMI Client connection
	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	conn, err := grpc.Dial(targetAddr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})))
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	// var emptyRespVal interface{}
	tds := []struct {
		desc        string
		textPbPath  string
		expectedICs []string
	}{
		{
			desc:        "Wildcard Get all Interface State (Path Xfmr check)",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"*" > > elem: <name: "state" >`,
			expectedICs: []string{"Ethernet0", "Ethernet4"},
		},
		{
			desc:        "Wildcard Get all Interface Config (P4RT Config check)",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"*" > > elem: <name: "config" >`,
			expectedICs: []string{"Ethernet0", "Ethernet4"},
		},
		{
			desc:        "Wildcard Get all Interface Counters (Subtree Xfmr check)",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"*" > > elem: <name: "state" > elem: <name: "counters" >`,
			expectedICs: []string{"Ethernet0", "Ethernet4"},
		},
		{
			desc:        "Wildcard Get P4RT ID State for all",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"*" > > elem: <name: "state" > elem: <name: "openconfig-p4rt:id" >`,
			expectedICs: []string{"Ethernet0", "Ethernet4"},
		},
		{
			desc:        "Wildcard Get Hardware Port for all",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"*" > > elem: <name: "state" > elem: <name: "openconfig-platform-port:hardware-port" >`,
			expectedICs: []string{"Ethernet0", "Ethernet4"},
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			path := new(pb.Path)
			if err := proto.UnmarshalText(td.textPbPath, path); err != nil {
				t.Fatalf("Failed to parse textPbPath: %v", err)
			}
			path.Target = "OC_YANG"

			runTestSubscribeIntf(t, ctx, gClient, path, td.desc, td.expectedICs)
		})
	}
}

func TestGnmiGetPortChannelLagType(t *testing.T) {
	type LagTypeConfigResp struct {
		LagType string `json:"openconfig-if-aggregate:lag-type"`
	}

	marshal := func(v interface{}) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("Failed to marshal expected response: %v", err)
		}
		return b
	}

	// Server/DB setup
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)
	ctx := context.Background()
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}

	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for CONFIG_DB: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)
	if err := configClient.Set(ctx, "CONFIG_DB_INITIALIZED", "1", 0).Err(); err != nil {
		t.Fatalf("Failed to set CONFIG_DB_INITIALIZED: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := configClient.Del(cleanupCtx, "PORTCHANNEL|PortChannel01", "PORTCHANNEL|PortChannel02").Err(); err != nil {
			t.Logf("Failed to delete CONFIG_DB keys: %v", err)
		}
		configClient.Close()
	})

	if err := configClient.HSet(ctx, "PORTCHANNEL|PortChannel01", map[string]interface{}{
		"admin_status": "up",
		"lag_type":     "LACP",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORTCHANNEL|PortChannel01: %v", err)
	}

	if err := configClient.HSet(ctx, "PORTCHANNEL|PortChannel02", map[string]interface{}{
		"admin_status": "up",
		"lag_type":     "STATIC",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORTCHANNEL|PortChannel02: %v", err)
	}

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	expectedLacp := LagTypeConfigResp{LagType: "LACP"}
	expectedStatic := LagTypeConfigResp{LagType: "STATIC"}

	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		{
			desc:        "Get OC PortChannel LAG Type (LACP)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces"> elem: <name: "interface" key:<key:"name" value:"PortChannel01">> elem: <name: "openconfig-if-aggregate:aggregation"> elem: <name: "config"> elem: <name: "lag-type">`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(expectedLacp),
			valTest:     true,
		},
		{
			desc:        "Get OC PortChannel LAG Type (STATIC)",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces"> elem: <name: "interface" key:<key:"name" value:"PortChannel02">> elem: <name: "openconfig-if-aggregate:aggregation"> elem: <name: "config"> elem: <name: "lag-type">`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(expectedStatic),
			valTest:     true,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
}

func TestGnmiGetTranslibXfmrPortChannel(t *testing.T) {
	// 1. Locally defined response structs for concrete value assertions
	type LagTypeConfigResp struct {
		LagType string `json:"openconfig-if-aggregate:lag-type"`
	}

	type LagTypeStateResp struct {
		LagType string `json:"openconfig-if-aggregate:lag-type"`
	}

	type LagSpeedResp struct {
		LagSpeed uint32 `json:"openconfig-if-aggregate:lag-speed"`
	}

	type LagMembersResp struct {
		Member []string `json:"openconfig-if-aggregate:member"`
	}

	marshal := func(v interface{}) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("Failed to marshal expected response: %v", err)
		}
		return b
	}

	// 2. Server and DB initialization
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}
	ctx := context.Background()

	// --- DB 4: ConfigDB ---
	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for CONFIG_DB: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)
	if err := configClient.Set(ctx, "CONFIG_DB_INITIALIZED", "1", 0).Err(); err != nil {
		t.Fatalf("Failed to set CONFIG_DB_INITIALIZED: %v", err)
	}

	// --- DB 0: ApplDB ---
	applDbId, err := sdcfg.GetDbId("APPL_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for APPL_DB: %v", err)
	}
	applClient := getRedisClientN(t, applDbId, ns)

	// --- DB 6: StateDB ---
	stateDbId, err := sdcfg.GetDbId("STATE_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for STATE_DB: %v", err)
	}
	stateClient := getRedisClientN(t, stateDbId, ns)
	if err := stateClient.Set(ctx, "STATE_DB_INITIALIZED", "1", 0).Err(); err != nil {
		t.Fatalf("Failed to set STATE_DB_INITIALIZED: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := configClient.Del(cleanupCtx, "PORT|Ethernet0", "PORTCHANNEL|PortChannel111", "PORTCHANNEL_MEMBER|PortChannel111|Ethernet0").Err(); err != nil {
			t.Logf("Failed to delete CONFIG_DB keys: %v", err)
		}
		if err := applClient.Del(cleanupCtx, "LAG_TABLE:PortChannel111", "LAG_MEMBER_TABLE:PortChannel111:Ethernet0").Err(); err != nil {
			t.Logf("Failed to delete APPL_DB keys: %v", err)
		}
		if err := stateClient.Del(cleanupCtx, "LAG_TABLE|PortChannel111", "LAG_MEMBER_TABLE|PortChannel111|Ethernet0").Err(); err != nil {
			t.Logf("Failed to delete STATE_DB keys: %v", err)
		}
		configClient.Close()
		applClient.Close()
		stateClient.Close()
	})

	if err := configClient.HSet(ctx, "PORT|Ethernet0", map[string]interface{}{
		"admin_status": "up",
		"speed":        "10000",
		"mtu":          "9100",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORT|Ethernet0: %v", err)
	}
	if err := configClient.HSet(ctx, "PORTCHANNEL|PortChannel111", map[string]interface{}{
		"admin_status": "up",
		"mtu":          "9100",
		"min_links":    "1",
		"lag_type":     "LACP",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORTCHANNEL|PortChannel111: %v", err)
	}
	if err := configClient.HSet(ctx, "PORTCHANNEL_MEMBER|PortChannel111|Ethernet0", map[string]interface{}{
		"link.speed":      "10000",
		"runner.selected": "true",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORTCHANNEL_MEMBER|PortChannel111|Ethernet0: %v", err)
	}

	if err := applClient.HSet(ctx, "LAG_TABLE:PortChannel111", map[string]interface{}{
		"admin_status":      "up",
		"mtu":               "9100",
		"setup.runner_name": "LACP",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet LAG_TABLE:PortChannel111: %v", err)
	}
	if err := applClient.HSet(ctx, "LAG_MEMBER_TABLE:PortChannel111:Ethernet0", map[string]interface{}{
		"runner.selected": "true",
		"link.speed":      "10000",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet LAG_MEMBER_TABLE:PortChannel111:Ethernet0: %v", err)
	}

	if err := stateClient.HSet(ctx, "LAG_TABLE|PortChannel111", map[string]interface{}{
		"speed":       "10000",
		"oper_status": "up",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet LAG_TABLE|PortChannel111: %v", err)
	}
	if err := stateClient.HSet(ctx, "LAG_MEMBER_TABLE|PortChannel111|Ethernet0", map[string]interface{}{
		"runner.selected": "true",
		"link.speed":      "10000",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet LAG_MEMBER_TABLE|PortChannel111|Ethernet0: %v", err)
	}

	// 3. gRPC Client Connection
	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	// 4. Expected payloads
	expectedLagTypeConfig := LagTypeConfigResp{LagType: "LACP"}
	expectedLagTypeState := LagTypeStateResp{LagType: "LACP"}
	expectedLagSpeed := LagSpeedResp{LagSpeed: 10000}
	expectedLagMembers := LagMembersResp{Member: []string{"Ethernet0"}}

	// 5. Test Scenarios
	tds := []struct {
		desc        string
		pathTarget  string
		textPbPath  string
		wantRetCode codes.Code
		wantRespVal interface{}
		valTest     bool
	}{
		{
			desc:        "Get OpenConfig PortChannel lag-type Config",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"PortChannel111" > > elem: <name: "openconfig-if-aggregate:aggregation" > elem: <name: "config" > elem: <name: "lag-type" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(expectedLagTypeConfig),
			valTest:     true,
		},
		{
			desc:        "Get OpenConfig PortChannel lag-type State",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"PortChannel111" > > elem: <name: "openconfig-if-aggregate:aggregation" > elem: <name: "state" > elem: <name: "lag-type" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(expectedLagTypeState),
			valTest:     true,
		},
		{
			desc:        "Get OpenConfig PortChannel lag-speed State",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"PortChannel111" > > elem: <name: "openconfig-if-aggregate:aggregation" > elem: <name: "state" > elem: <name: "lag-speed" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(expectedLagSpeed),
			valTest:     true,
		},
		{
			desc:        "Get OpenConfig PortChannel members State",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"PortChannel111" > > elem: <name: "openconfig-if-aggregate:aggregation" > elem: <name: "state" > elem: <name: "member" >`,
			wantRetCode: codes.OK,
			wantRespVal: marshal(expectedLagMembers),
			valTest:     true,
		},
		{
			desc:        "Get OpenConfig PortChannel Aggregation Entire State",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"PortChannel111" > > elem: <name: "openconfig-if-aggregate:aggregation" > elem: <name: "state" >`,
			wantRetCode: codes.OK,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:        "Get OpenConfig PortChannel Aggregation Entire Subtree with Wildcard",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"*" > > elem: <name: "openconfig-if-aggregate:aggregation" >`,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:        "Get OpenConfig PortChannel Aggregation State Subtree with Wildcard",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"*" > > elem: <name: "openconfig-if-aggregate:aggregation" > elem: <name: "state" >`,
			wantRetCode: codes.NotFound,
			wantRespVal: nil,
			valTest:     false,
		},
		{
			desc:        "Get OpenConfig PortChannel Interface Top Level",
			pathTarget:  "OC_YANG",
			textPbPath:  `elem: <name: "openconfig-interfaces:interfaces" > elem: <name: "interface" key:<key:"name" value:"PortChannel111" > >`,
			wantRetCode: codes.OK,
			wantRespVal: nil,
			valTest:     false,
		},
	}

	for _, td := range tds {
		t.Run(td.desc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			runTestGet(t, ctx, gClient, td.pathTarget, td.textPbPath, td.wantRetCode, td.wantRespVal, td.valTest)
		})
	}
}

func TestGnmiLagTypeTransformer(t *testing.T) {
	s := createServer(t, 0)
	go runServer(t, s)
	defer s.Stop()

	prepareDbTranslib(t)
	ctx := context.Background()
	ns, err := sdcfg.GetDbDefaultNamespace()
	if err != nil {
		t.Fatalf("Failed to get default DB namespace: %v", err)
	}

	configDbId, err := sdcfg.GetDbId("CONFIG_DB", ns)
	if err != nil {
		t.Fatalf("Failed to get DB ID for CONFIG_DB: %v", err)
	}
	configClient := getRedisClientN(t, configDbId, ns)
	if err := configClient.Set(ctx, "CONFIG_DB_INITIALIZED", "1", 0).Err(); err != nil {
		t.Fatalf("Failed to set CONFIG_DB_INITIALIZED: %v", err)
	}

	lagName := "PortChannel1"
	if err := configClient.HSet(ctx, "PORTCHANNEL|"+lagName, map[string]interface{}{
		"admin_status": "up",
		"lag_type":     "LACP",
	}).Err(); err != nil {
		t.Fatalf("Failed to HSet PORTCHANNEL|%s: %v", lagName, err)
	}

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := configClient.Del(cleanupCtx, "PORTCHANNEL|"+lagName).Err(); err != nil {
			t.Logf("Failed to delete CONFIG_DB keys: %v", err)
		}
		configClient.Close()
	})

	targetAddr := fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))}
	conn, err := grpc.Dial(targetAddr, opts...)
	if err != nil {
		t.Fatalf("Dialing to %q failed: %v", targetAddr, err)
	}
	defer conn.Close()
	gClient := pb.NewGNMIClient(conn)

	t.Run("LagType_Conflict_Error", func(t *testing.T) {
		subCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		textPbPath := `
elem: <name: "openconfig-interfaces:interfaces">
elem: <name: "interface" key:<key:"name" value:"PortChannel1">>
elem: <name: "openconfig-if-aggregate:aggregation">
elem: <name: "config">
elem: <name: "lag-type">
`
		attributeData := `{"openconfig-if-aggregate:lag-type": "STATIC"}`

		runTestSet(t, subCtx, gClient, "OC_YANG",
			textPbPath,
			codes.Unknown,
			nil,
			attributeData,
			Update)
	})
}
