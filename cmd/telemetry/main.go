package main

/*
// dlopen and dlsym are in glibc's libc since 2.34, so no -ldl is needed.
#include <dlfcn.h>
#include <stdint.h>
#include <string.h>

// SONiC FIPS (Trixie): the SymCrypt ENGINE makes itself the default OpenSSL cipher implementation,
// and its AES-GCM methods leak their IV copy on every cipher context (microsoft/SymCrypt-OpenSSL#188,
// fixed by #187). The Go FIPS backend creates a context per TLS record, so the server grows with
// traffic. Unregister the engine's ciphers so AES-GCM uses the SymCrypt provider (still FIPS).
// Returns 1 if unregistered, 0 if no SymCrypt engine, -1 if libcrypto is not loaded, -2 on missing symbols.
static int sonic_unregister_symcrypt_engine_ciphers(void) {
    void *h = dlopen("libcrypto.so.3", RTLD_NOW | RTLD_NOLOAD); // only the one the FIPS backend loaded
    if (h == NULL)
        return -1;
    int (*init_crypto)(uint64_t, const void *) = (int (*)(uint64_t, const void *))dlsym(h, "OPENSSL_init_crypto");
    void *(*get_first)(void) = (void *(*)(void))dlsym(h, "ENGINE_get_first");
    void *(*get_next)(void *) = (void *(*)(void *))dlsym(h, "ENGINE_get_next");
    const char *(*get_id)(const void *) = (const char *(*)(const void *))dlsym(h, "ENGINE_get_id");
    void (*unregister_ciphers)(void *) = (void (*)(void *))dlsym(h, "ENGINE_unregister_ciphers");
    int rc = -2;
    if (init_crypto && get_first && get_next && get_id && unregister_ciphers) {
        // OPENSSL_INIT_LOAD_CONFIG | OPENSSL_INIT_ENGINE_DYNAMIC: let the SONiC FIPS init hook load the
        // SymCrypt engine now (it runs once), so it cannot register itself again after removal below.
        init_crypto(0x00000040L | 0x00000400L, NULL);
        rc = 0;
        for (void *e = get_first(); e != NULL; e = get_next(e)) { // get_next releases e
            const char *id = get_id(e);
            if (id != NULL && strcmp(id, "symcrypt") == 0) {
                unregister_ciphers(e);
                rc = 1;
            }
        }
    }
    dlclose(h);
    return rc;
}
*/
import "C"

import (
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sonic-net/sonic-gnmi/common_utils"
	gnmi "github.com/sonic-net/sonic-gnmi/gnmi_server"
	"github.com/sonic-net/sonic-gnmi/pkg/gnmiconfig"
	"github.com/sonic-net/sonic-gnmi/pkg/interceptors"
	"github.com/sonic-net/sonic-gnmi/pkg/pathblacklist"
	testcert "github.com/sonic-net/sonic-gnmi/testdata/tls"

	"github.com/fsnotify/fsnotify"
	log "github.com/golang/glog"
	"github.com/sonic-net/sonic-gnmi/swsscommon"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

type ServerControlValue int

const (
	ServerStop    ServerControlValue = iota // 0
	ServerStart   ServerControlValue = iota // 1
	ServerRestart ServerControlValue = iota // 2
)

type TelemetryConfig struct {
	UserAuth                 gnmi.AuthTypes
	Port                     *int
	UnixSocket               *string
	LogLevel                 *int
	CaCert                   *string
	ServerCert               *string
	ServerKey                *string
	ConfigTableName          *string
	ZmqAddress               *string
	ZmqPort                  *string
	Insecure                 *bool
	NoTLS                    *bool
	AllowNoClientCert        *bool
	JwtRefInt                *uint64
	JwtValInt                *uint64
	GnmiTranslibWrite        *bool
	GnmiNativeWrite          *bool
	Threshold                *int
	StreamingThreshold       *int
	UnaryThreshold           *int
	WithMasterArbitration    *bool
	WithSaveOnSet            *bool
	IdleConnDuration         *int
	GnmiVrf                  *string
	Vrf                      *string
	BindAddress              *string
	EnableCrl                *bool
	CrlExpireDuration        *int
	CaCertLnk                *string
	ServerCertLnk            *string
	ServerKeyLnk             *string
	CertCRLConfig            *string
	IntManFile               *string
	CertzMetaFile            *string
	ImgDirPath               *string
	AuthzMetaFile            *string
	AuthPolicyEnabled        *bool
	AuthzPolicyFile          *string
	EnableStreamMultiplexing *bool
	MaxRecvMsgSize           *int
	MaxSendMsgSize           *int
	PathsBlacklistFile       *string
	ConfigFile               *string
}

// defaultConfigFile is a variable so tests can point it at a temporary file.
var defaultConfigFile = gnmiconfig.DefaultPath

func main() {
	err := runTelemetry(os.Args)
	if err != nil {
		log.Errorf("Unable to setup telemetry config due to err: %v", err)
		log.Flush()
		os.Exit(1)
	}
}

func runTelemetry(args []string) error {
	/* Glog flags like -logtostderr have to be part of the global flagset.
	   Because we use a custom flagset to avoid the use of global var and improve
	   testability, we have to parse cmd line args two different times such that
	   in the first parse, cmd line args will contain global flags and flag.Parse() will be called.
	   The second parse, cmd line args will contain flags only relevant to telemetry, and our custom flagset will
	   call Parse().
	*/
	glogFlags, telemetryFlags := parseOSArgs()
	os.Args = glogFlags
	flag.Parse() // glog flags will be populated after global flag parse

	os.Args = telemetryFlags
	fs := flag.NewFlagSet(args[0], flag.ExitOnError)
	telemetryCfg, cfg, err := setupFlags(fs) // telemetry flags will be populated after second parse
	if err != nil {
		return err
	}
	if err := common_utils.ValidateSharedMemoryKey(); err != nil {
		return fmt.Errorf("invalid shared-memory configuration: %w", err)
	}

	// enable swss-common debug level
	swsscommon.LoggerLinkToDbNative("telemetry")

	// FIPS mode: keep TLS record ciphers on the SymCrypt provider, off the leaking SymCrypt engine.
	if rc := C.sonic_unregister_symcrypt_engine_ciphers(); rc == 1 {
		log.Infof("FIPS: SymCrypt engine unregistered as default cipher implementation; ciphers use the SymCrypt provider")
	} else {
		log.V(2).Infof("FIPS: SymCrypt engine cipher unregister rc=%d", rc)
	}

	var wg sync.WaitGroup
	// serverControlSignal channel is a channel that will be used to notify gnmi server to start, stop, restart, depending of syscall or cert updates
	var serverControlSignal = make(chan ServerControlValue, 1)
	var stopSignalHandler = make(chan bool, 1)
	sigchannel := make(chan os.Signal, 1)
	signal.Notify(sigchannel, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGINT, syscall.SIGHUP)

	wg.Add(1)

	go signalHandler(serverControlSignal, sigchannel, stopSignalHandler, &wg)

	wg.Add(1)

	go startGNMIServer(telemetryCfg, cfg, serverControlSignal, stopSignalHandler, &wg)

	wg.Wait()
	return nil
}

func getGlogFlagsMap() map[string]bool {
	// glog flags: https://pkg.go.dev/github.com/golang/glog
	return map[string]bool{
		"-alsologtostderr":  true,
		"-log_backtrace_at": true,
		"-log_dir":          true,
		"-log_link":         true,
		"-logbuflevel":      true,
		"-logtostderr":      true,
		"-stderrthreshold":  true,
		"-v":                true,
		"-vmodule":          true,
	}
}

func tlsClientAuthPolicy(allowNoClientCert bool) tls.ClientAuthType {
	if allowNoClientCert {
		return tls.VerifyClientCertIfGiven
	}
	return tls.RequireAndVerifyClientCert
}

func parseOSArgs() ([]string, []string) {
	glogFlags := []string{os.Args[0]}
	telemetryFlags := []string{os.Args[0]}
	glogFlagsMap := getGlogFlagsMap()

	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(arg, "-v") { // only flag in both glog and telemetry
			glogFlags = append(glogFlags, arg)
			telemetryFlags = append(telemetryFlags, arg)
			continue
		}
		isGlogFlag := false
		if glogFlagsMap[arg] {
			glogFlags = append(glogFlags, arg)
			isGlogFlag = true
			continue
		}
		if !isGlogFlag {
			telemetryFlags = append(telemetryFlags, arg)
		}
	}
	return glogFlags, telemetryFlags
}

func setupFlags(fs *flag.FlagSet) (*TelemetryConfig, *gnmi.Config, error) {
	telemetryCfg := &TelemetryConfig{
		UserAuth:                 gnmi.AuthTypes{"password": false, "cert": false, "jwt": false},
		Port:                     fs.Int("port", -1, "port to listen on"),
		UnixSocket:               fs.String("unix_socket", "/var/run/gnmi/gnmi.sock", "Unix socket path for local connections without TLS (set to empty to disable)"),
		LogLevel:                 fs.Int("v", 2, "log level of process"),
		ConfigTableName:          fs.String("config_table_name", "", "Config table name"),
		ZmqAddress:               fs.String("zmq_address", "", "Orchagent ZMQ address, deprecated, please use zmq_port."),
		ZmqPort:                  fs.String("zmq_port", "", "Orchagent ZMQ port, when not set or empty string telemetry server will switch to Redis based communication channel."),
		Insecure:                 fs.Bool("insecure", false, "Skip providing TLS cert and key, for testing only!"),
		NoTLS:                    fs.Bool("noTLS", false, "disable TLS, for testing only!"),
		AllowNoClientCert:        fs.Bool("allow_no_client_auth", false, "When set, a client certificate is optional, but a certificate provided by the client must be valid."),
		JwtRefInt:                fs.Uint64("jwt_refresh_int", 900, "Seconds before JWT expiry the token can be refreshed."),
		JwtValInt:                fs.Uint64("jwt_valid_int", 3600, "Seconds that JWT token is valid for."),
		GnmiTranslibWrite:        fs.Bool("gnmi_translib_write", gnmi.ENABLE_TRANSLIB_WRITE, "Enable gNMI translib write for management framework"),
		GnmiNativeWrite:          fs.Bool("gnmi_native_write", gnmi.ENABLE_NATIVE_WRITE, "Enable gNMI native write"),
		Threshold:                fs.Int("threshold", 100, "max number of client connections"),
		WithMasterArbitration:    fs.Bool("with-master-arbitration", false, "Enables master arbitration policy."),
		WithSaveOnSet:            fs.Bool("with-save-on-set", false, "Enables save-on-set."),
		IdleConnDuration:         fs.Int("idle_conn_duration", 5, "Seconds before server closes idle connections"),
		GnmiVrf:                  fs.String("gnmi_vrf", "", "VRF name for gNMI server binding."),
		Vrf:                      fs.String("vrf", "", "VRF name for ZMQ client binding."),
		BindAddress:              fs.String("bind_address", "", "Address to bind the gRPC TCP listener. Empty binds all interfaces. Use 127.0.0.1 to restrict to localhost."),
		EnableCrl:                fs.Bool("enable_crl", false, "Enable certificate revocation list"),
		CrlExpireDuration:        fs.Int("crl_expire_duration", 86400, "Certificate revocation list cache expire duration"),
		ImgDirPath:               fs.String("img_dir", "/tmp/host_tmp", "Directory path where image will be transferred."),
		CaCert:                   fs.String("ca_crt", "", "CA certificate for client certificate validation. Optional."),
		ServerCert:               fs.String("server_crt", "", "TLS server certificate"),
		ServerKey:                fs.String("server_key", "", "TLS server private key"),
		CaCertLnk:                fs.String("ca_cert_lnk", "/keys/ca_cert.lnk", "Path for CA certificate symlink"),
		ServerCertLnk:            fs.String("server_cert_lnk", "/keys/server_cert.lnk", "Path for Server certificate symlink"),
		ServerKeyLnk:             fs.String("server_key_lnk", "/keys/server_key.lnk", "Path for Server key symlink"),
		IntManFile:               fs.String("integrity_manifest_file", "", "Full path name of integrity manifest file."),
		CertCRLConfig:            fs.String("cert_crl_dir", "/mtls/crl", "Directory for CRL files"),
		CertzMetaFile:            fs.String("grpc_meta", "/keys/grpc-version.json", "gRPC credentials metadata JSON file"),
		AuthzMetaFile:            fs.String("authz_meta", "/keys/authz-version.json", "authz policy metadata JSON file"),
		AuthPolicyEnabled:        fs.Bool("authz_policy_enabled", false, "Enable authz policy. Require insecure flag to be false."),
		AuthzPolicyFile:          fs.String("authorization_policy_file", "/keys/authorization_policy.json", "Full path name of the JSON authorization policy file."),
		EnableStreamMultiplexing: fs.Bool("enable_stream_multiplexing", false, "Allow multiple Subscribe RPCs on a single TCP connection via HTTP/2 stream multiplexing"),
		MaxRecvMsgSize:           fs.Int("max_recv_msg_size", 4*1024*1024, "Maximum message size in bytes that the server can receive"),
		MaxSendMsgSize:           fs.Int("max_send_msg_size", 4*1024*1024, "Maximum message size in bytes that the server can send"),
		PathsBlacklistFile:       fs.String("paths_blacklist", "", "File with blacklisted gNMI paths, one 'TARGET PATH' entry per line. Requests referencing these paths are rejected. Empty disables the blacklist."),
		ConfigFile:               fs.String("config_file", defaultConfigFile, "YAML server configuration file. A missing file at the default path is ignored; empty disables the file."),
	}

	fs.Var(&telemetryCfg.UserAuth, "client_auth", "Client auth mode(s) - none,cert,password")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return nil, nil, err
	}

	var defUserAuth gnmi.AuthTypes
	if *telemetryCfg.GnmiTranslibWrite || *telemetryCfg.GnmiNativeWrite {
		// In any read/write mode we want to enable auth by default.
		defUserAuth = gnmi.AuthTypes{"password": true, "cert": false, "jwt": true}
	} else {
		defUserAuth = gnmi.AuthTypes{"jwt": false, "password": false, "cert": false}
	}

	if isFlagPassed(fs, "client_auth") {
		log.V(1).Infof("client_auth provided")
	} else {
		log.V(1).Infof("client_auth not provided, using defaults.")
		telemetryCfg.UserAuth = defUserAuth
	}

	switch {
	case *telemetryCfg.Port <= 0 && *telemetryCfg.UnixSocket == "":
		return nil, nil, fmt.Errorf("port must be > 0 (or specify --unix_socket).")
	}

	switch {
	case *telemetryCfg.Threshold < 0:
		return nil, nil, fmt.Errorf("threshold must be >= 0.")
	}

	switch {
	case *telemetryCfg.IdleConnDuration < 0:
		return nil, nil, fmt.Errorf("idle_conn_duration must be >= 0, 0 meaning inf")
	}

	switch {
	case *telemetryCfg.LogLevel < 0:
		*telemetryCfg.LogLevel = 2
		log.Infof("Log level must be greater than 0, setting to default value of 2")
	}

	if *telemetryCfg.NoTLS {
		if err := gnmi.ValidateNoTLSConfig(*telemetryCfg.BindAddress, *telemetryCfg.GnmiVrf); err != nil {
			return nil, nil, err
		}
	}

	if !*telemetryCfg.NoTLS && !*telemetryCfg.Insecure {
		switch {
		case *telemetryCfg.ServerCert == "":
			return nil, nil, fmt.Errorf("serverCert must be set.")
		case *telemetryCfg.ServerKey == "":
			return nil, nil, fmt.Errorf("serverKey must be set.")
		}
	}

	// Move to new function
	gnmi.JwtRefreshInt = time.Duration(*telemetryCfg.JwtRefInt * uint64(time.Second))
	gnmi.JwtValidInt = time.Duration(*telemetryCfg.JwtValInt * uint64(time.Second))

	cfg := &gnmi.Config{}
	fileConfig, err := loadConfigFile(*telemetryCfg.ConfigFile, isFlagPassed(fs, "config_file"))
	if err != nil {
		return nil, nil, fmt.Errorf("config_file: %w", err)
	}
	if fileConfig != nil {
		cfg.WriteDenylist = fileConfig.WriteDenylist
	}
	cfg.Port = int64(*telemetryCfg.Port)
	cfg.UnixSocket = *telemetryCfg.UnixSocket
	cfg.EnableTranslibWrite = bool(*telemetryCfg.GnmiTranslibWrite)
	cfg.EnableNativeWrite = bool(*telemetryCfg.GnmiNativeWrite)
	cfg.LogLevel = int(*telemetryCfg.LogLevel)
	cfg.Threshold = int(*telemetryCfg.Threshold)
	cfg.IdleConnDuration = int(*telemetryCfg.IdleConnDuration)
	cfg.ConfigTableName = *telemetryCfg.ConfigTableName
	cfg.GnmiVrf = *telemetryCfg.GnmiVrf
	cfg.Vrf = *telemetryCfg.Vrf
	cfg.BindAddress = *telemetryCfg.BindAddress
	cfg.EnableCrl = *telemetryCfg.EnableCrl
	cfg.CaCertLnk = *telemetryCfg.CaCertLnk
	cfg.CaCertFile = *telemetryCfg.CaCert
	cfg.SrvCertLnk = *telemetryCfg.ServerCertLnk
	cfg.SrvCertFile = *telemetryCfg.ServerCert
	cfg.SrvKeyLnk = *telemetryCfg.ServerKeyLnk
	cfg.SrvKeyFile = *telemetryCfg.ServerKey
	cfg.CertCRLConfig = *telemetryCfg.CertCRLConfig
	cfg.IntManFile = *telemetryCfg.IntManFile
	cfg.CertzMetaFile = *telemetryCfg.CertzMetaFile

	gnmi.SetCrlExpireDuration(time.Duration(*telemetryCfg.CrlExpireDuration) * time.Second)

	// TODO: After other dependent projects are migrated to ZmqPort, remove ZmqAddress
	zmqAddress := *telemetryCfg.ZmqAddress
	zmqPort := *telemetryCfg.ZmqPort
	if zmqPort == "" {
		if zmqAddress != "" {
			// ZMQ address format: "tcp://127.0.0.1:1234"
			zmqPort = strings.Split(zmqAddress, ":")[2]
		}
	}

	cfg.ZmqPort = zmqPort

	// Populate the OS-related fields directly on the gnmi.Config struct.
	cfg.ImgDir = *telemetryCfg.ImgDirPath
	if cfg.CaCertFile != "" && cfg.CaCertLnk == "/keys/ca_cert.lnk" {
		cfg.CaCertLnk = filepath.Join(filepath.Dir(cfg.CaCertFile), "ca_cert.lnk")
	}
	if cfg.SrvCertFile != "" && cfg.SrvCertLnk == "/keys/server_cert.lnk" {
		cfg.SrvCertLnk = filepath.Join(filepath.Dir(cfg.SrvCertFile), "server_cert.lnk")
	}
	if cfg.SrvKeyFile != "" && cfg.SrvKeyLnk == "/keys/server_key.lnk" {
		cfg.SrvKeyLnk = filepath.Join(filepath.Dir(cfg.SrvKeyFile), "server_key.lnk")
	}
	if cfg.CertzMetaFile == "" {
		cfg.CertzMetaFile = "/keys/grpc-version.json"
	}
	if !*telemetryCfg.Insecure {
		cfg.GetOptions = gnmi.SrvAdvConfig
	}
	if err := configureClientAuth(telemetryCfg); err != nil {
		return nil, nil, err
	}
	cfg.UserAuth = telemetryCfg.UserAuth

	if *telemetryCfg.PathsBlacklistFile != "" {
		blacklistFile, err := os.Open(*telemetryCfg.PathsBlacklistFile)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to open paths_blacklist file: %v", err)
		}
		blacklist, err := pathblacklist.Parse(blacklistFile)
		blacklistFile.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse paths_blacklist file %s: %v", *telemetryCfg.PathsBlacklistFile, err)
		}
		cfg.PathsBlacklist = blacklist
		log.V(1).Infof("Loaded %d blacklist entries from %s", blacklist.Len(), *telemetryCfg.PathsBlacklistFile)
	}

	cfg.AuthzMetaFile = string(*telemetryCfg.AuthzMetaFile)
	cfg.AuthzPolicy = *telemetryCfg.AuthPolicyEnabled && !*telemetryCfg.Insecure
	cfg.AuthzPolicyFile = string(*telemetryCfg.AuthzPolicyFile)
	cfg.EnableStreamMultiplexing = *telemetryCfg.EnableStreamMultiplexing
	return telemetryCfg, cfg, nil
}

func configureClientAuth(cfg *TelemetryConfig) error {
	if !cfg.UserAuth.Enabled("cert") {
		return nil
	}

	if *cfg.NoTLS {
		log.Warning("client_auth mode cert requires TLS. Keeping cert mode enabled; certificate authentication cannot authenticate noTLS TCP peers.")
		return nil
	}

	if *cfg.CaCert != "" {
		return nil
	}

	if *cfg.Port > 0 &&
		!cfg.UserAuth.Enabled("password") &&
		!cfg.UserAuth.Enabled("jwt") {
		return fmt.Errorf("client_auth mode cert requires ca_crt or an alternative password or jwt authentication mode")
	}

	cfg.UserAuth.Unset("cert")
	log.Warning("client_auth mode cert requires ca_crt. Disabling cert mode authentication.")
	return nil
}

// loadConfigFile returns nil when the file is disabled, or when the default
// file does not exist. A missing file is an error only if its path was passed
// explicitly.
func loadConfigFile(path string, explicit bool) (*gnmiconfig.Config, error) {
	if path == "" {
		return nil, nil
	}
	config, err := gnmiconfig.Load(path)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		log.V(1).Infof("Server configuration file %s not found, using defaults", path)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, key := range config.UnknownKeys {
		log.Warningf("Server configuration file %s: ignoring unknown key %q", path, key)
	}
	log.Infof("Loaded server configuration file %s", path)
	return config, nil
}

func isFlagPassed(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func iNotifyCertMonitoring(watcher *fsnotify.Watcher, telemetryCfg *TelemetryConfig, serverControlSignal chan<- ServerControlValue, testReadySignal chan<- int, certLoaded *int32) {
	defer watcher.Close()

	done := make(chan bool)

	telemetryCertDirectory := filepath.Dir(*telemetryCfg.ServerCert)

	log.V(1).Infof("Begin cert monitoring on %s", telemetryCertDirectory)

	err := watcher.Add(telemetryCertDirectory) // Adding watcher to cert directory
	if err != nil {
		log.Errorf("Received error when adding watcher to cert directory: %v", err)
		serverControlSignal <- ServerStop
		return
	}

	if testReadySignal != nil { // for testing only
		testReadySignal <- 0
	}

	go func() {
		for {
			select {
			case event := <-watcher.Events:
				if event.Name != "" && (filepath.Ext(event.Name) == ".cert" || filepath.Ext(event.Name) == ".crt" ||
					filepath.Ext(event.Name) == ".cer" || filepath.Ext(event.Name) == ".pem" ||
					filepath.Ext(event.Name) == ".key") {
					log.V(1).Infof("Inotify watcher has received event: %v", event)
					if event.Op&(fsnotify.CloseWrite|fsnotify.MovedTo|fsnotify.Create) != 0 {
						log.V(1).Infof("Cert File has been modified: %s", event.Name)

						// Validate cert/key pair before signaling reload
						_, err := tls.LoadX509KeyPair(*telemetryCfg.ServerCert, *telemetryCfg.ServerKey)
						if err != nil {
							log.V(1).Infof("Cert validation failed: %v", err)
							continue // Keep monitoring - wait for matching cert/key pair
						}

						log.V(1).Infof("Cert validation succeeded, signaling server reload")
						serverControlSignal <- ServerStart
						done <- true
						return
					}
					if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
						log.V(1).Infof("Cert file has been deleted: %s", event.Name)
						serverControlSignal <- ServerRestart   // let server know that a remove/rename event occurred
						if atomic.LoadInt32(certLoaded) == 1 { // Should continue monitoring if certs are not present
							done <- true
							return
						}
					}
				}
			case err := <-watcher.Errors:
				if err != nil {
					log.Errorf("Received error event when watching cert: %v", err)
					serverControlSignal <- ServerStop
					done <- true
					return // If watcher is unable to access cert file stop monitoring
				}
			}
		}
	}()

	<-done
	log.V(6).Infof("Closing cert rotation monitoring")
}

func signalHandler(serverControlSignal chan<- ServerControlValue, sigchannel <-chan os.Signal, stopSignalHandler <-chan bool, wg *sync.WaitGroup) {
	defer wg.Done()
	select {
	case <-sigchannel:
		log.V(6).Infof("Sending signal stop to server because of syscall received")
		serverControlSignal <- ServerStop
		return
	case <-stopSignalHandler:
		return
	}
}

func startGNMIServer(telemetryCfg *TelemetryConfig, cfg *gnmi.Config, serverControlSignal chan ServerControlValue, stopSignalHandler chan<- bool, wg *sync.WaitGroup) {
	defer wg.Done()

	var currentServerChain *interceptors.ServerChain
	defer func() {
		// Cleanup on function exit (ServerStop)
		if currentServerChain != nil {
			currentServerChain.Close()
		}
	}()

	for {
		// Close previous chain before creating new one on restart
		if currentServerChain != nil {
			currentServerChain.Close()
			currentServerChain = nil
		}

		var tlsOpts []grpc.ServerOption
		var commonOpts []grpc.ServerOption
		var certLoaded int32
		atomic.StoreInt32(&certLoaded, 0) // Not loaded

		if !*telemetryCfg.NoTLS {
			var certificate tls.Certificate
			var err error
			if *telemetryCfg.Insecure {
				certificate, err = testcert.NewCert()
				if err != nil {
					log.Errorf("could not load server key pair: %s", err)
					return
				}
			} else {
				watcher, err := fsnotify.NewWatcher()
				if err != nil {
					log.Errorf("Received error when creating fsnotify watcher %v", err)
				}
				if watcher != nil {
					go iNotifyCertMonitoring(watcher, telemetryCfg, serverControlSignal, nil, &certLoaded)
				}
				certificate, err = tls.LoadX509KeyPair(*telemetryCfg.ServerCert, *telemetryCfg.ServerKey)
				if err != nil {
					computeSHA512Checksum(*telemetryCfg.ServerCert)
					computeSHA512Checksum(*telemetryCfg.ServerKey)
					log.Errorf("could not load server key pair: %s", err)
					for {
						serverControlValue := <-serverControlSignal
						if serverControlValue == ServerStop {
							return // server called to shutdown
						}
						if serverControlValue == ServerStart {
							break // retry loading certs after cert has been written or created
						}
						// We don't care if file is deleted here as we will only want to check
						// if certs have been created or written to, else we will wait again
					}
					continue
				}
			}

			tlsCfg := &tls.Config{
				ClientAuth:               tlsClientAuthPolicy(*telemetryCfg.AllowNoClientCert),
				Certificates:             []tls.Certificate{certificate},
				MinVersion:               tls.VersionTLS12,
				SessionTicketsDisabled:   true,
				CurvePreferences:         []tls.CurveID{tls.CurveP521, tls.CurveP384, tls.CurveP256},
				PreferServerCipherSuites: true,
				CipherSuites: []uint16{
					tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
					tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
					tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
				},
			}

			if *telemetryCfg.CaCert != "" {
				caCertLoaded := true
				ca, err := ioutil.ReadFile(*telemetryCfg.CaCert)
				if err != nil {
					log.Errorf("could not read CA certificate: %s", err)
					caCertLoaded = false
				}
				certPool := x509.NewCertPool()
				if ok := certPool.AppendCertsFromPEM(ca); !ok {
					log.Errorf("failed to append CA certificate")
					caCertLoaded = false
				}
				if !caCertLoaded {
					for {
						serverControlValue := <-serverControlSignal
						if serverControlValue == ServerStop {
							return // server called to shutdown
						}
						if serverControlValue == ServerStart {
							break // retry loading certs after cert has been written or created
						}
					}
					continue
				}
				tlsCfg.ClientCAs = certPool
			}

			atomic.StoreInt32(&certLoaded, 1) // Certs have loaded

			keep_alive_params := keepalive.ServerParameters{
				MaxConnectionIdle: time.Duration(*telemetryCfg.IdleConnDuration) * time.Second, // duration in which idle connection will be closed, default is inf
			}

			// Allow clients (e.g. DPU proxy) to send keepalive pings at a
			// reasonable rate. Without this the default MinTime is 5 minutes,
			// causing "too_many_pings" GOAWAY for clients that ping more
			// frequently during long-running operations like SetPackage.
			// See: https://github.com/sonic-net/sonic-gnmi/issues/619
			keep_alive_policy := keepalive.EnforcementPolicy{
				MinTime:             20 * time.Second, // Allow pings as frequent as every 20s
				PermitWithoutStream: true,             // Allow pings when there are no active streams
			}
			commonOpts = append(commonOpts, grpc.KeepaliveEnforcementPolicy(keep_alive_policy))

			tlsOpts = []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsCfg))}

			if *telemetryCfg.IdleConnDuration > 0 { // non inf case
				commonOpts = append(commonOpts, grpc.KeepaliveParams(keep_alive_params))
			}
		}

		gnmi.GenerateJwtSecretKey()

		commonOpts = append(commonOpts,
			grpc.MaxRecvMsgSize(*telemetryCfg.MaxRecvMsgSize),
			grpc.MaxSendMsgSize(*telemetryCfg.MaxSendMsgSize),
		)

		// Setup interceptor chain (includes DPU proxy with Redis-based routing)
		var err error
		currentServerChain, err = interceptors.NewServerChain(gnmi.NewDPUForwardAuthorizer(cfg))
		if err != nil {
			log.Errorf("Failed to create interceptor chain: %v", err)
			return
		}

		commonOpts = append(commonOpts, currentServerChain.GetServerOptions()...)

		s, err := gnmi.NewServer(cfg, tlsOpts, commonOpts)
		if err != nil {
			log.Errorf("Failed to create gNMI server: %v", err)
			return
		}
		if *telemetryCfg.WithSaveOnSet {
			s.SaveStartupConfig = gnmi.SaveOnSetEnabled
		}

		if *telemetryCfg.WithMasterArbitration {
			s.ReqFromMaster = gnmi.ReqFromMasterEnabledMA
		}

		log.V(1).Infof("Auth Modes: %v", telemetryCfg.UserAuth)
		log.V(1).Infof("Starting RPC server on address: %s", s.Address())

		go func() {
			log.V(1).Infof("GNMI Server started serving")
			if err := s.Serve(); err != nil {
				log.Errorf("Serve returned with err: %v", err)
			}
		}()

		serverControlValue := <-serverControlSignal
		log.V(1).Infof("Received signal for gnmi server to close")
		if serverControlValue == ServerStop {
			s.ForceStop() // No graceful stop
			stopSignalHandler <- true
			log.Flush()
			return
		}
		s.Stop() // Graceful stop
		// Both ServerStart and ServerRestart will loop and restart server
		// We use different value to distinguish between write/create and remove/rename
	}
}

func computeSHA512Checksum(file string) {
	currentTime := time.Now().UTC()
	f, err := os.Open(file)
	if err != nil {
		log.Errorf("Unable to open %s, got err %s", file, err)
	}
	defer f.Close()

	hasher := sha512.New()
	if _, err := io.Copy(hasher, f); err != nil {
		log.Errorf("Unable to create hash for %s, got err %s", file, err)
	}
	hash := hasher.Sum(nil)
	log.V(1).Infof("SHA512 hash of %s: %s at time %s", file, hex.EncodeToString(hash), currentTime.String())
}
