package gnmi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	log "github.com/golang/glog"
	"github.com/openconfig/gnoi/healthz"
	types "github.com/openconfig/gnoi/types"
	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const healthzDefaultHostRoot = "/mnt/host"

var healthzHostRoot = healthzDefaultHostRoot

func healthzArtifactPath(path string) string {
	return filepath.Join(healthzHostRoot, path)
}

func openHealthzArtifact(path string) (*os.File, error) {
	const allowedDir = "/tmp/dump"
	relative, err := filepath.Rel(allowedDir, filepath.Clean(path))
	if err != nil || !filepath.IsAbs(path) || relative == "." || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, status.Error(codes.InvalidArgument, "Invalid artifact path")
	}
	directory := healthzArtifactPath(allowedDir)
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 || !ok ||
		(owner.Uid != 0 && owner.Uid != uint32(os.Geteuid())) {
		return nil, status.Error(codes.PermissionDenied, "Invalid artifact directory")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	openedInfo, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, openedInfo) {
		return nil, status.Error(codes.PermissionDenied, "Artifact directory changed")
	}
	file, err := root.OpenFile(relative, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err = file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, status.Error(codes.InvalidArgument, "Invalid artifact file")
	}
	return file, nil
}

const (
	compKey          string = "name"
	ddComponentKey   string = "component"
	ddComponentAll   string = "all"
	ddLogLvlKey      string = "level"
	ddLogLvlAlert    string = "alert"
	ddLogLvlCritical string = "critical"
	ddLogLvlAll      string = "all"
	ddLogLvlSuf      string = "-info"
	ddFileSegSize    int    = 4096
)

var (
	artifactColTimeout time.Duration = 5 * time.Minute
	artifactSleepTime  time.Duration = 5 * time.Second
)

const (
	checkStateReady   string = "READY"
	checkStatePending string = "PENDING"
	checkStateMissing string = "MISSING"
	checkStateFailed  string = "FAILED"
)

// Host error prefixes. healthzHostError maps them to gRPC codes.
const (
	hostErrInvalidArgument    string = "INVALID_ARGUMENT"
	hostErrNotFound           string = "NOT_FOUND"
	hostErrResourceExhausted  string = "RESOURCE_EXHAUSTED"
	hostErrFailedPrecondition string = "FAILED_PRECONDITION"
)

// The host service builds the same names from its collector suffixes (id_regex in
// sonic-host-services host_modules/diag_collect.py). Keep the two in sync.
// Check archive ids. Only these use the Check paths of Artifact and Acknowledge.
var checkArtifactIDPattern = regexp.MustCompile(
	`^/tmp/dump/[A-Za-z0-9._-]{1,128}(?:_techsupport|_npu_techsupport|_udump)\.tar\.gz$`)

func isCheckArtifactID(id string) bool {
	return checkArtifactIDPattern.MatchString(id)
}

// isCheckSideFile reports whether id names a file the host keeps beside a Check archive:
// the archive while it is being written (.partial) or the note of a failed collection
// (.failed). These are not artifacts.
func isCheckSideFile(id string) bool {
	for _, suffix := range []string{".partial", ".failed"} {
		if strings.HasSuffix(id, suffix) && isCheckArtifactID(strings.TrimSuffix(id, suffix)) {
			return true
		}
	}
	return false
}

// healthzAuth checks gNOI auth for every Healthz call. write is set for Check and
// for every Acknowledge. A plain role error becomes PermissionDenied on all calls.
func healthzAuth(config *Config, ctx context.Context, write bool) (context.Context, error) {
	ctx, err := authenticate(config, ctx, "gnoi", write)
	if err == nil || status.Code(err) != codes.Unknown {
		return ctx, err
	}
	return ctx, status.Errorf(codes.PermissionDenied, "%v", err)
}

const checkMimetype string = "application/gzip"

var checkJobIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200}$`)

func healthzHostError(op string, err error) error {
	msg := err.Error()
	code := codes.Internal
	switch {
	case strings.HasPrefix(msg, hostErrInvalidArgument):
		code = codes.InvalidArgument
	case strings.HasPrefix(msg, hostErrNotFound):
		code = codes.NotFound
	case strings.HasPrefix(msg, hostErrResourceExhausted):
		code = codes.ResourceExhausted
	case strings.HasPrefix(msg, hostErrFailedPrecondition):
		code = codes.FailedPrecondition
	}
	return status.Errorf(code, "%s: %s", op, msg)
}

// Plain-text errors of the host's older ack method (debug_info.ack). They carry no code prefix.
const (
	legacyAckInvalidPrefix  string = "Invalid artifact"
	legacyAckNotFoundPrefix string = "Artifact file not found"
)

// legacyAckError maps the plain-text errors of the host's older ack method to gRPC codes. A path
// or a file the host refuses is InvalidArgument and a missing file is NotFound. Anything else,
// such as a failed delete or a D-Bus failure, stays Internal.
func legacyAckError(err error) error {
	msg := err.Error()
	code := codes.Internal
	switch {
	case strings.HasPrefix(msg, legacyAckInvalidPrefix):
		code = codes.InvalidArgument
	case strings.HasPrefix(msg, legacyAckNotFoundPrefix):
		code = codes.NotFound
	}
	return status.Errorf(code, "Host service error: %v", err)
}

// requireCheckArtifactReady returns nil when the Check archive can be streamed.
func requireCheckArtifactReady(id string) error {
	sc, err := ssc.NewDbusClient()
	if err != nil {
		log.Errorf("NewDbusClient error: %v\n", err)
		return status.Errorf(codes.Internal, "Host service error: %v", err)
	}
	defer sc.Close()
	state, err := sc.HealthzCheckStatus(id)
	if err != nil {
		log.Errorf("HealthzCheckStatus() Dbus failed: %v", err)
		return healthzHostError("Host service error", err)
	}
	switch {
	case state == checkStateReady:
		return nil
	case state == checkStatePending:
		return status.Errorf(codes.Unavailable, "Artifact %s is still being collected", id)
	case state == checkStateMissing:
		return status.Errorf(codes.NotFound, "Artifact %s does not exist", id)
	case strings.HasPrefix(state, checkStateFailed):
		return status.Errorf(codes.FailedPrecondition, "Artifact %s collection failed: %s",
			id, strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(state, checkStateFailed), ":")))
	}
	log.Errorf("HealthzCheckStatus() returned unknown state %q", state)
	return status.Errorf(codes.Internal, "Host service returned an unknown artifact state")
}

func isDebugData(p *types.Path) bool {
	if p == nil {
		return false
	}
	elems := p.GetElem()
	for i, e := range elems {
		fmt.Printf("elem[%d]: name=%s, keys=%v\n", i, e.GetName(), e.GetKey())
	}
	if len(elems) != 4 {
		return false
	}
	if elems[0].GetName() != "components" || len(elems[0].GetKey()) > 0 {
		return false
	}
	if elems[1].GetName() != "component" || len(elems[1].GetKey()) != 1 {
		return false
	}
	if _, ok := elems[1].GetKey()["name"]; !ok {
		return false
	}
	if elems[2].GetName() != "healthz" || len(elems[2].GetKey()) > 0 {
		return false
	}
	if (elems[3].GetName() != ddLogLvlAlert+ddLogLvlSuf && elems[3].GetName() != ddLogLvlCritical+ddLogLvlSuf && elems[3].GetName() != ddLogLvlAll+ddLogLvlSuf) || len(elems[3].GetKey()) > 0 {
		return false
	}
	return true
}

func waitForArtifact(file string) (string, error) {
	sc, err := ssc.NewDbusClient()
	if err != nil {
		return "", err
	}
	defer sc.Close()
	ctx, cancel := context.WithTimeout(context.Background(),
		artifactColTimeout)
	defer cancel()
	for {
		if result, err := sc.HealthzCheck(file); err == nil {
			fmt.Printf("HealthzCheck Status:%s and Artifact file=%s\n", result, file)
			return result, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("artifact collection timeout on file %s: %w", file, ctx.Err())
		case <-time.After(artifactSleepTime):
			// Continue loop
		}
	}
}

func getDebugData(p *types.Path) (*healthz.GetResponse, error) {
	log.Infof("getDebugData() request path: %+v\n", p)
	c := ddComponentAll
	ll := ddLogLvlAlert
	elems := p.GetElem()
	if len(elems) == 4 {
		c, _ = elems[1].GetKey()["name"]
		ll = strings.TrimSuffix(elems[3].GetName(), ddLogLvlSuf)
	}
	req := map[string]string{
		ddComponentKey: c,
		ddLogLvlKey:    ll,
	}
	b, err := json.Marshal(req)
	if err != nil {
		log.Errorf("getDebugData(): JSON marshal failed: %v", err)
		return nil, err
	}
	sc, err := ssc.NewDbusClient()
	if err != nil {
		log.Errorf("NewDbusClient error: %v\n", err)
		return nil, status.Errorf(codes.Internal, "Host service error: %v", err)
	}
	defer sc.Close()
	s, err := sc.HealthzCollect(string(b))
	if err != nil {
		log.Errorf("HealthzCollect() Dbus failed: %v", err)
		return nil, status.Errorf(codes.Internal, "Host service error: %v", err)
	}
	// Wait for artifact file to be ready.
	result, err := waitForArtifact(s)
	if err != nil {
		log.Errorf("waitForArtifact failed: %v", err)
		//return nil, status.Errorf(codes.Internal, "Error: %v", err)
		return nil, err
	}
	fmt.Printf("waitForArtifact result from HealthzCheck: %s\n", result)

	//Set Component HealthStatus based on HealthzCheck result
	var healthStatus healthz.Status
	switch result {
	case "Artifact ready":
		healthStatus = healthz.Status_STATUS_HEALTHY
	case "Artifact not ready":
		healthStatus = healthz.Status_STATUS_UNHEALTHY
	default:
		healthStatus = healthz.Status_STATUS_UNSPECIFIED
	}
	fmt.Printf("Artifact file path received on Host: %s\n", s)

	file_path := healthzArtifactPath(s)
	fmt.Printf("Artifact filepath inside gnmi container: %s\n", file_path)

	// Stream-hash instead of loading entire file
	f, err := openHealthzArtifact(s)
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "Error: [%v]", err)
	}
	defer f.Close()

	hasher := sha256.New()
	size, err := io.Copy(hasher, f) // Streams through hasher, constant memory
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Error hashing: [%v]", err)
	}
	hashSum := hasher.Sum(nil)

	log.Infof("Construct Get Response structure\n")
	resp := &healthz.GetResponse{}
	resp.Component = &healthz.ComponentStatus{
		Path:   p,
		Id:     s,
		Status: healthStatus,
		Artifacts: []*healthz.ArtifactHeader{
			&healthz.ArtifactHeader{
				Id: s,
				ArtifactType: &healthz.ArtifactHeader_File{
					File: &healthz.FileArtifactType{
						Name: s,
						Size: size,
						Hash: &types.HashType{
							Method: types.HashType_SHA256,
							Hash:   hashSum[:],
						},
					},
				},
			},
		},
	}
	return resp, nil
}

// Get implements the corresponding RPC.
func (srv *HealthzServer) Get(ctx context.Context, req *healthz.GetRequest) (*healthz.GetResponse, error) {
	log.V(1).Infof("Get RPC request Path: %v\n", req.GetPath())
	ctx, err := healthzAuth(srv.config, ctx, false)
	if err != nil {
		log.Errorf("Healthz.Get authentication failed: %v", err)
		return nil, err
	}
	if req == nil || req.GetPath() == nil {
		log.Warning("Healthz.Get received request with nil path")
		return nil, status.Errorf(codes.InvalidArgument, "Healthz.Get received nil request or path")
	}
	path := req.GetPath()
	log.V(1).Infof("Healthz.Get request path: %+v", path.GetElem())
	if isDebugData(path) {
		return getDebugData(path)
	}
	log.Warning("Healthz.Get received unsupported component path")
	return nil, status.Errorf(codes.Unimplemented, "Healthz.Get is unimplemented for component: [%s].", path.GetElem())
}

func (srv *HealthzServer) Artifact(req *healthz.ArtifactRequest, stream healthz.Healthz_ArtifactServer) error {
	_, err := healthzAuth(srv.config, stream.Context(), false)
	if err != nil {
		log.Errorf("Healthz.Artifact authentication failed: %v", err)
		return err
	}
	log.V(1).Infof("Artifact RPC Get request ID: %+v", req.GetId())
	file := req.GetId()
	// Every Artifact call requires gNOI read authorization. A Check archive must
	// also be ready. openHealthzArtifact below keeps every path inside /tmp/dump.
	cleanFile := filepath.Clean(file)
	if isCheckArtifactID(cleanFile) {
		if err := requireCheckArtifactReady(cleanFile); err != nil {
			return err
		}
	} else if isCheckSideFile(cleanFile) {
		// Never stream a half-written archive or a failure note as if it were an artifact.
		return status.Errorf(codes.NotFound, "Artifact %s does not exist", file)
	}
	file_path := healthzArtifactPath(file)

	f, err := openHealthzArtifact(file)
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return err
		}
		if os.IsNotExist(err) {
			return status.Errorf(codes.NotFound, "File not found: %v", err)
		}
		return status.Errorf(codes.Internal, "Failed to open file: %v", err)
	}
	defer f.Close()

	hasher := sha256.New()
	size, err := io.Copy(hasher, f) // Streams through hasher, constant memory
	if err != nil {
		return status.Errorf(codes.Internal, "Error hashing: [%v]", err)
	}
	hashSum := hasher.Sum(nil)

	// Reset file pointer to start for streaming chunks
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return status.Errorf(codes.Internal, "Failed to reset file pointer: %v", err)
	}

	fileType := &healthz.FileArtifactType{
		Name: file,
		Size: size,
		Hash: &types.HashType{
			Method: types.HashType_SHA256,
			Hash:   hashSum[:],
		},
	}
	// Check archives use the same header as the Check response: base name, full
	// path and mimetype. Older ids keep their existing header.
	if isCheckArtifactID(cleanFile) {
		fileType.Name = filepath.Base(cleanFile)
		fileType.Path = cleanFile
		fileType.Mimetype = checkMimetype
	}
	header := &healthz.ArtifactResponse{
		Contents: &healthz.ArtifactResponse_Header{
			Header: &healthz.ArtifactHeader{
				Id: file,
				ArtifactType: &healthz.ArtifactHeader_File{
					File: fileType,
				},
			},
		},
	}
	if err := stream.Send(header); err != nil {
		log.Errorf("failed to send header: %v", err)
		return err
	}

	buf := make([]byte, ddFileSegSize)

	for {
		n, err := f.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Errorf("failed to send trailer: %v", err)
			return status.Errorf(codes.Internal, "File read error: %v", err)
		}
		content := &healthz.ArtifactResponse{
			Contents: &healthz.ArtifactResponse_Bytes{
				Bytes: buf[:n],
			},
		}
		if err := stream.Send(content); err != nil {
			log.Errorf("failed to send Artifact data: %v", err)
			return err
		}
	}

	trailer := &healthz.ArtifactResponse{
		Contents: &healthz.ArtifactResponse_Trailer{
			Trailer: &healthz.ArtifactTrailer{},
		},
	}
	if err := stream.Send(trailer); err != nil {
		log.Errorf("failed to send trailer: %v", err)
		return err
	}
	log.Infof("Successfully streamed artifact: %s (size=%d bytes)", file_path, size)
	return nil
}

// Acknowledge implements the corresponding RPC.
//
// Acknowledge deletes the artifact on the host instead of setting
// ComponentStatus.acknowledged. Once List is supported, acknowledged events
// must be kept and reported with acknowledged=true so that
// List(include_acknowledged=true) can return them; deletion then moves to
// retention cleanup instead of Acknowledge.
func (srv *HealthzServer) Acknowledge(ctx context.Context, req *healthz.AcknowledgeRequest) (*healthz.AcknowledgeResponse, error) {
	log.V(1).Infof("Acknowledge RPC Get request ID: %+v", req.GetId())
	id := req.GetId()
	// Every Acknowledge deletes something, so it needs write access.
	_, err := healthzAuth(srv.config, ctx, true)
	if err != nil {
		log.Errorf("Healthz.Acknowledge authentication failed: %v", err)
		return nil, err
	}
	// Status.Id from Check is the job id. Acknowledge takes one artifact id, so a job id
	// is refused here and nothing reaches the host.
	if !strings.Contains(id, "/") && checkJobIDPattern.MatchString(id) {
		return nil, status.Errorf(codes.Unimplemented,
			"Acknowledge takes an artifact id under /tmp/dump; a job id is not supported, acknowledge each id in Status.Artifacts")
	}
	sc, err := ssc.NewDbusClient()
	if err != nil {
		log.Errorf("NewDbusClient error: %v\n", err)
		return nil, status.Errorf(codes.Internal, "Host service error: %v", err)
	}
	defer sc.Close()
	cleanID := filepath.Clean(id)
	if isCheckArtifactID(cleanID) {
		if _, err = sc.HealthzCheckAck(cleanID); err != nil {
			log.Errorf("HealthzCheckAck() Dbus failed: %v", err)
			return nil, healthzHostError("Host service error", err)
		}
		return &healthz.AcknowledgeResponse{
			Status: &healthz.ComponentStatus{
				Path:         req.GetPath(),
				Id:           cleanID,
				Acknowledged: true,
			},
		}, nil
	}
	// Other ids keep the existing delete. The host confines it to /tmp/dump (sonic-host-services #548).
	_, err = sc.HealthzAck(id)
	if err != nil {
		log.Errorf("HealthzAck() Dbus failed: %v", err)
		return nil, legacyAckError(err)
	}

	return &healthz.AcknowledgeResponse{}, nil
}

func (srv *HealthzServer) List(ctx context.Context, req *healthz.ListRequest) (*healthz.ListResponse, error) {
	return nil, status.Errorf(codes.Unimplemented, "gNOI Healthz List not implemented")
}
