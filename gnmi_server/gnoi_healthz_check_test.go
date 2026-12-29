package gnmi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/openconfig/gnoi/healthz"
	types "github.com/openconfig/gnoi/types"
	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func newHealthzCheckTestServer() *HealthzServer {
	return &HealthzServer{Server: &Server{config: &Config{}}}
}

func healthzCheckPath(name string) *types.Path {
	return &types.Path{
		Origin: "openconfig",
		Elem: []*types.PathElem{
			{Name: "components"},
			{Name: "component", Key: map[string]string{"name": name}},
		},
	}
}

func useHealthzCheckClient(client ssc.Service) *gomonkey.Patches {
	return gomonkey.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
		return client, nil
	})
}

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if status.Code(err) != want {
		t.Fatalf("expected code %v, got %v (err: %v)", want, status.Code(err), err)
	}
}

type recordingHealthzClient struct {
	ssc.FakeClient
	ackIDs       []string
	checkAckIDs  []string
	startRequest []string
	ackErr       error
}

func (r *recordingHealthzClient) HealthzStartCheck(req string) (string, error) {
	r.startRequest = append(r.startRequest, req)
	return r.FakeClient.HealthzStartCheck(req)
}

func (r *recordingHealthzClient) HealthzAck(req string) (string, error) {
	r.ackIDs = append(r.ackIDs, req)
	if r.ackErr != nil {
		return "", r.ackErr
	}
	return r.FakeClient.HealthzAck(req)
}

func (r *recordingHealthzClient) HealthzCheckAck(id string) (string, error) {
	r.checkAckIDs = append(r.checkAckIDs, id)
	return r.FakeClient.HealthzCheckAck(id)
}

type healthzCheckArtifactStream struct {
	healthz.Healthz_ArtifactServer
	sent []*healthz.ArtifactResponse
}

func (s *healthzCheckArtifactStream) Context() context.Context {
	return context.Background()
}

func (s *healthzCheckArtifactStream) Send(m *healthz.ArtifactResponse) error {
	s.sent = append(s.sent, m)
	return nil
}

func recordAuth(writes *[]bool) *gomonkey.Patches {
	return gomonkey.ApplyFunc(authenticate, func(config *Config, ctx context.Context, target string, writeAccess bool) (context.Context, error) {
		*writes = append(*writes, writeAccess)
		return ctx, status.Error(codes.Unauthenticated, "stop")
	})
}

func TestHealthzCheck_Success(t *testing.T) {
	patch := useHealthzCheckClient(&ssc.FakeClient{})
	defer patch.Reset()

	path := healthzCheckPath("chassis 1")
	resp, err := newHealthzCheckTestServer().Check(context.Background(), &healthz.CheckRequest{Path: path})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	st := resp.GetStatus()
	if st.GetId() != ssc.FakeCheckJobID {
		t.Errorf("status id: got %q, want %q", st.GetId(), ssc.FakeCheckJobID)
	}
	want := []string{ssc.FakeCheckArtifactID, ssc.FakeCheckNPUArtifactID, ssc.FakeCheckUdumpArtifactID}
	if len(st.GetArtifacts()) != len(want) {
		t.Fatalf("expected %d artifacts, got %d", len(want), len(st.GetArtifacts()))
	}
	if st.GetStatus() != healthz.Status_STATUS_UNSPECIFIED {
		t.Errorf("status: got %v, want STATUS_UNSPECIFIED", st.GetStatus())
	}
	if st.GetCreated() == nil {
		t.Errorf("created is not set")
	}
	if !proto.Equal(st.GetPath(), path) {
		t.Errorf("status path: got %v, want the request path %v", st.GetPath(), path)
	}
	for i, art := range st.GetArtifacts() {
		file := art.GetFile()
		if art.GetId() != want[i] || file.GetName() != filepath.Base(want[i]) ||
			file.GetPath() != want[i] || file.GetMimetype() != "application/gzip" {
			t.Errorf("artifact %d: got id %q file %v, want name %q path %q mimetype application/gzip",
				i, art.GetId(), file, filepath.Base(want[i]), want[i])
		}
	}
}

func TestHealthzCheck_RejectsBadRequests(t *testing.T) {
	called := false
	patch := gomonkey.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
		called = true
		return &ssc.FakeClient{}, nil
	})
	defer patch.Reset()

	_, err := newHealthzCheckTestServer().Check(context.Background(), &healthz.CheckRequest{})
	wantCode(t, err, codes.InvalidArgument)

	_, err = newHealthzCheckTestServer().Check(context.Background(), &healthz.CheckRequest{
		Path: healthzCheckPath("chassis 1"), EventId: "e1",
	})
	wantCode(t, err, codes.Unimplemented)
	if status.Convert(err).Message() != "Event id based Check calls are not supported" {
		t.Errorf("message: %v", err)
	}

	// Only the chassis component is known. Other names, including the platform's
	// other components and the host's own key, are refused before the host is called.
	for _, name := range []string{"chassis", "chassis 2", "integrated-circuit", "PSU 1"} {
		_, err = newHealthzCheckTestServer().Check(context.Background(),
			&healthz.CheckRequest{Path: healthzCheckPath(name)})
		wantCode(t, err, codes.NotFound)
	}
	if called {
		t.Errorf("the host must not be called for a rejected Check")
	}
}

func TestHealthzCheck_SendsTheHostKey(t *testing.T) {
	client := &recordingHealthzClient{}
	patch := useHealthzCheckClient(client)
	defer patch.Reset()

	if _, err := newHealthzCheckTestServer().Check(context.Background(),
		&healthz.CheckRequest{Path: healthzCheckPath("chassis 1")}); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	// The host rejects a space in a name, so it gets its own key, not "chassis 1".
	want := `{"component":"chassis"}`
	if len(client.startRequest) != 1 || client.startRequest[0] != want {
		t.Errorf("host request: got %v, want [%s]", client.startRequest, want)
	}
}

func TestHealthzCheck_AuthAndHostErrors(t *testing.T) {
	patches := gomonkey.NewPatches()
	patches.ApplyFuncReturn(authenticate, nil, status.Error(codes.Unauthenticated, "unauthenticated"))
	patches.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
		t.Errorf("the host must not be called when authentication fails")
		return &ssc.FakeClient{}, nil
	})
	_, err := newHealthzCheckTestServer().Check(context.Background(),
		&healthz.CheckRequest{Path: healthzCheckPath("chassis 1")})
	patches.Reset()
	wantCode(t, err, codes.Unauthenticated)

	patch := useHealthzCheckClient(&ssc.FakeClient{CheckError: errors.New("NOT_FOUND: unknown component")})
	_, err = newHealthzCheckTestServer().Check(context.Background(),
		&healthz.CheckRequest{Path: healthzCheckPath("chassis 1")})
	patch.Reset()
	wantCode(t, err, codes.NotFound)

	patch = useHealthzCheckClient(&ssc.FakeClient{StartCheckResponse: `{"job": "j", "artifacts": [{"kind": "udump", "id": "/etc/passwd"}]}`})
	_, err = newHealthzCheckTestServer().Check(context.Background(),
		&healthz.CheckRequest{Path: healthzCheckPath("chassis 1")})
	patch.Reset()
	wantCode(t, err, codes.Internal)
}

// The states below come from the fake host, so these tests need no files.
func TestHealthzArtifact_CheckArchiveStates(t *testing.T) {
	patch := useHealthzCheckClient(&ssc.FakeClient{CheckStatusResponse: "PENDING"})
	err := newHealthzCheckTestServer().Artifact(
		&healthz.ArtifactRequest{Id: ssc.FakeCheckArtifactID}, &healthzCheckArtifactStream{})
	patch.Reset()
	wantCode(t, err, codes.Unavailable)

	patch = useHealthzCheckClient(&ssc.FakeClient{CheckStatusResponse: "FAILED: generate_dump produced no archive"})
	err = newHealthzCheckTestServer().Artifact(
		&healthz.ArtifactRequest{Id: ssc.FakeCheckArtifactID}, &healthzCheckArtifactStream{})
	patch.Reset()
	wantCode(t, err, codes.FailedPrecondition)
}

// A ready Check archive streams with the Check header: base name, full path,
// mimetype, size and sha256.
func TestHealthzArtifact_ReadyCheckArchiveStreams(t *testing.T) {
	patch := useHealthzCheckClient(&ssc.FakeClient{CheckStatusResponse: "READY"})
	t.Cleanup(patch.Reset)
	// Serve the archive from a temporary host root, as the other Healthz tests do, so the
	// test never touches /mnt/host and always runs.
	previous := healthzHostRoot
	healthzHostRoot = t.TempDir()
	t.Cleanup(func() { healthzHostRoot = previous })
	hostFile := healthzArtifactPath(ssc.FakeCheckArtifactID)
	if err := os.MkdirAll(filepath.Dir(hostFile), 0700); err != nil {
		t.Fatal(err)
	}
	// More than two stream chunks, so the bytes arrive in several messages.
	data := []byte(strings.Repeat("x", 2*ddFileSegSize+100))
	if err := os.WriteFile(hostFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	stream := &healthzCheckArtifactStream{}
	err := newHealthzCheckTestServer().Artifact(&healthz.ArtifactRequest{Id: ssc.FakeCheckArtifactID}, stream)
	if err != nil {
		t.Fatalf("expected a ready archive to stream, got %v", err)
	}
	if len(stream.sent) < 3 {
		t.Fatalf("stream: %v", stream.sent)
	}

	header := stream.sent[0].GetHeader()
	if header.GetId() != ssc.FakeCheckArtifactID {
		t.Errorf("header id: got %q, want %q", header.GetId(), ssc.FakeCheckArtifactID)
	}
	file := header.GetFile()
	if file.GetName() != filepath.Base(ssc.FakeCheckArtifactID) {
		t.Errorf("header name: got %q, want the base name", file.GetName())
	}
	if file.GetPath() != ssc.FakeCheckArtifactID {
		t.Errorf("header path: got %q, want %q", file.GetPath(), ssc.FakeCheckArtifactID)
	}
	if file.GetMimetype() != "application/gzip" {
		t.Errorf("header mimetype: got %q, want application/gzip", file.GetMimetype())
	}
	if file.GetSize() != int64(len(data)) {
		t.Errorf("header size: got %d, want %d", file.GetSize(), len(data))
	}
	sum := sha256.Sum256(data)
	if file.GetHash().GetMethod() != types.HashType_SHA256 || !bytes.Equal(file.GetHash().GetHash(), sum[:]) {
		t.Errorf("header hash: got %+v, want sha256 %x", file.GetHash(), sum)
	}

	var got []byte
	for _, m := range stream.sent[1 : len(stream.sent)-1] {
		got = append(got, m.GetBytes()...)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("streamed %d bytes, want the %d bytes of the archive", len(got), len(data))
	}
	if stream.sent[len(stream.sent)-1].GetTrailer() == nil {
		t.Errorf("the stream does not end with a trailer")
	}
}

func TestHealthzAcknowledge_RoutesCheckAndLegacyIds(t *testing.T) {
	client := &recordingHealthzClient{}
	patch := useHealthzCheckClient(client)
	t.Cleanup(patch.Reset)
	ackResp, err := newHealthzCheckTestServer().Acknowledge(context.Background(),
		&healthz.AcknowledgeRequest{Id: ssc.FakeCheckArtifactID, Path: healthzCheckPath("chassis 1")})
	if err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if st := ackResp.GetStatus(); st.GetId() != ssc.FakeCheckArtifactID || !st.GetAcknowledged() || st.GetPath() == nil {
		t.Errorf("acknowledge status: got %+v, want id %q, acknowledged, path set", st, ssc.FakeCheckArtifactID)
	}
	if len(client.checkAckIDs) != 1 || len(client.ackIDs) != 0 {
		t.Errorf("check %v legacy %v", client.checkAckIDs, client.ackIDs)
	}

	legacy := &recordingHealthzClient{}
	patch = useHealthzCheckClient(legacy)
	t.Cleanup(patch.Reset)
	if _, err = newHealthzCheckTestServer().Acknowledge(context.Background(),
		&healthz.AcknowledgeRequest{Id: "/tmp/dump/switch_20260101_000000.tar.gz"}); err != nil {
		t.Fatalf("legacy acknowledge: %v", err)
	}
	if len(legacy.ackIDs) != 1 || len(legacy.checkAckIDs) != 0 {
		t.Errorf("legacy %v check %v", legacy.ackIDs, legacy.checkAckIDs)
	}
}

// The host's older ack method returns plain-text errors. A path or file it refuses is
// InvalidArgument and a missing file is NotFound. Everything else stays Internal.
func TestHealthzAcknowledge_LegacyHostErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		hostErr string
		want    codes.Code
	}{
		{"Invalid artifact path", codes.InvalidArgument},
		{"Invalid artifact file", codes.InvalidArgument},
		{"Invalid artifact file: Check files are acknowledged with check_ack", codes.InvalidArgument},
		{"Artifact file not found: /tmp/dump/switch_20260101_000000.tar.gz", codes.NotFound},
		{"Artifact file permission denied: /tmp/dump/switch_20260101_000000.tar.gz", codes.Internal},
		{"Failed to delete artifact file with error: boom", codes.Internal},
		{"simulated dbus error", codes.Internal},
	} {
		client := &recordingHealthzClient{ackErr: errors.New(tc.hostErr)}
		patch := useHealthzCheckClient(client)
		_, err := newHealthzCheckTestServer().Acknowledge(context.Background(),
			&healthz.AcknowledgeRequest{Id: "/tmp/dump/switch_20260101_000000.tar.gz"})
		patch.Reset()
		wantCode(t, err, tc.want)
		if want := "Host service error: " + tc.hostErr; status.Convert(err).Message() != want {
			t.Errorf("message: got %q, want %q", status.Convert(err).Message(), want)
		}
		if len(client.ackIDs) != 1 || len(client.checkAckIDs) != 0 {
			t.Errorf("legacy %v check %v", client.ackIDs, client.checkAckIDs)
		}
	}
}

func TestHealthzCheckArchive_AuthModes(t *testing.T) {
	var writes []bool
	auth := recordAuth(&writes)
	_, err := newHealthzCheckTestServer().Acknowledge(context.Background(),
		&healthz.AcknowledgeRequest{Id: ssc.FakeCheckArtifactID})
	auth.Reset()
	wantCode(t, err, codes.Unauthenticated)
	if len(writes) != 1 || !writes[0] {
		t.Errorf("Check Acknowledge writeAccess: %v", writes)
	}

	writes = nil
	auth = recordAuth(&writes)
	err = newHealthzCheckTestServer().Artifact(
		&healthz.ArtifactRequest{Id: ssc.FakeCheckArtifactID}, &healthzCheckArtifactStream{})
	auth.Reset()
	wantCode(t, err, codes.Unauthenticated)
	if len(writes) != 1 || writes[0] {
		t.Errorf("Check Artifact writeAccess: %v", writes)
	}
}

func TestHealthzArtifact_RejectsAPathThatClimbsOutOfTheDumpDir(t *testing.T) {
	client := &recordingHealthzClient{}
	patch := useHealthzCheckClient(client)
	defer patch.Reset()
	err := newHealthzCheckTestServer().Artifact(
		&healthz.ArtifactRequest{Id: "/tmp/dump/../etc/passwd"}, &healthzCheckArtifactStream{})
	wantCode(t, err, codes.InvalidArgument)
	if len(client.ackIDs) != 0 || len(client.checkAckIDs) != 0 {
		t.Errorf("a rejected id reached the host: %v %v", client.ackIDs, client.checkAckIDs)
	}
}

// Every Acknowledge needs write access, including an id that is not a Check archive
// and one that only looks like one. Nothing reaches the host when the caller is refused.
func TestHealthzAcknowledge_EveryIdNeedsWriteAccess(t *testing.T) {
	client := &recordingHealthzClient{}
	patch := useHealthzCheckClient(client)
	t.Cleanup(patch.Reset)
	for _, id := range []string{
		"/tmp/dump/switch_20260101_000000.tar.gz",
		"/x_20260101_000000000000_techsupport.tar.gz",
		ssc.FakeCheckArtifactID,
	} {
		var writes []bool
		auth := recordAuth(&writes)
		_, err := newHealthzCheckTestServer().Acknowledge(context.Background(),
			&healthz.AcknowledgeRequest{Id: id})
		auth.Reset()
		wantCode(t, err, codes.Unauthenticated)
		if len(writes) != 1 || !writes[0] {
			t.Errorf("Acknowledge %q writeAccess: %v", id, writes)
		}
	}
	if len(client.ackIDs) != 0 || len(client.checkAckIDs) != 0 {
		t.Errorf("a refused caller reached the host: %v %v", client.ackIDs, client.checkAckIDs)
	}
}

func TestHealthzArtifact_MissingCheckArchive(t *testing.T) {
	patch := useHealthzCheckClient(&ssc.FakeClient{CheckStatusResponse: "MISSING"})
	defer patch.Reset()

	err := newHealthzCheckTestServer().Artifact(
		&healthz.ArtifactRequest{Id: ssc.FakeCheckArtifactID}, &healthzCheckArtifactStream{})
	wantCode(t, err, codes.NotFound)
}

// The host keeps <archive>.partial (being written) and <archive>.failed (failure note)
// beside a Check archive. Artifact must not stream them, even though the file exists.
// A file with another name that ends in .partial is still an older id and streams.
func TestHealthzArtifact_CheckSideFilesAreNotArtifacts(t *testing.T) {
	patch := useHealthzCheckClient(&ssc.FakeClient{CheckStatusResponse: "READY"})
	t.Cleanup(patch.Reset)
	previous := healthzHostRoot
	healthzHostRoot = t.TempDir()
	t.Cleanup(func() { healthzHostRoot = previous })
	dir := healthzArtifactPath("/tmp/dump")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sideFiles := []string{
		ssc.FakeCheckArtifactID + ".partial",
		ssc.FakeCheckArtifactID + ".failed",
		ssc.FakeCheckNPUArtifactID + ".partial",
		ssc.FakeCheckUdumpArtifactID + ".failed",
		"/tmp/dump/./" + filepath.Base(ssc.FakeCheckArtifactID) + ".partial",
	}
	for _, id := range sideFiles {
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(id)), []byte("not an artifact"), 0600); err != nil {
			t.Fatal(err)
		}
		stream := &healthzCheckArtifactStream{}
		err := newHealthzCheckTestServer().Artifact(&healthz.ArtifactRequest{Id: id}, stream)
		wantCode(t, err, codes.NotFound)
		if len(stream.sent) != 0 {
			t.Errorf("%q: streamed %d messages, want none", id, len(stream.sent))
		}
	}

	older := "/tmp/dump/operator_notes.partial"
	if err := os.WriteFile(filepath.Join(dir, filepath.Base(older)), []byte("older id"), 0600); err != nil {
		t.Fatal(err)
	}
	stream := &healthzCheckArtifactStream{}
	if err := newHealthzCheckTestServer().Artifact(&healthz.ArtifactRequest{Id: older}, stream); err != nil {
		t.Fatalf("an older id ending in .partial should still stream, got %v", err)
	}
	if len(stream.sent) < 2 || stream.sent[0].GetHeader().GetFile().GetName() != older {
		t.Errorf("older id stream: %v", stream.sent)
	}
}

func TestHealthzCheck_SecondCallReturnsTheHostJob(t *testing.T) {
	// The host returns the running job for a second Check. gnmi passes that job
	// through, so both calls report the same job id.
	client := &recordingHealthzClient{}
	patch := useHealthzCheckClient(client)
	defer patch.Reset()

	var ids []string
	for i := 0; i < 2; i++ {
		resp, err := newHealthzCheckTestServer().Check(context.Background(),
			&healthz.CheckRequest{Path: healthzCheckPath("chassis 1")})
		if err != nil {
			t.Fatalf("Check %d: %v", i+1, err)
		}
		ids = append(ids, resp.GetStatus().GetId())
	}
	if ids[0] != ssc.FakeCheckJobID || ids[1] != ssc.FakeCheckJobID {
		t.Errorf("job ids: got %v, want both %q", ids, ssc.FakeCheckJobID)
	}
	if len(client.startRequest) != 2 {
		t.Errorf("host start calls: got %d, want 2", len(client.startRequest))
	}
}

func TestHealthzAcknowledge_IdOutsideTheDumpDirIsLegacy(t *testing.T) {
	// Only an id under /tmp/dump counts as a Check archive. A name that merely ends
	// like one goes to the legacy delete, which the host confines to /tmp/dump.
	for _, id := range []string{
		"/x_techsupport.tar.gz",
		"/tmp/x_techsupport.tar.gz",
		"/tmp/dump/../x_techsupport.tar.gz",
	} {
		client := &recordingHealthzClient{}
		patch := useHealthzCheckClient(client)
		_, err := newHealthzCheckTestServer().Acknowledge(context.Background(),
			&healthz.AcknowledgeRequest{Id: id})
		patch.Reset()
		if err != nil {
			t.Fatalf("Acknowledge %q: %v", id, err)
		}
		if len(client.checkAckIDs) != 0 || len(client.ackIDs) != 1 || client.ackIDs[0] != id {
			t.Errorf("%q: check %v legacy %v, want only the legacy delete", id, client.checkAckIDs, client.ackIDs)
		}
	}
}

// Status.Id from Check is the job id. Acknowledge does not take it, so the caller gets
// Unimplemented with a hint, and nothing reaches the host.
func TestHealthzAcknowledge_JobIdIsUnimplemented(t *testing.T) {
	client := &recordingHealthzClient{}
	patch := useHealthzCheckClient(client)
	t.Cleanup(patch.Reset)
	for _, id := range []string{ssc.FakeCheckJobID, "switch_20260101_000000000000", "a"} {
		_, err := newHealthzCheckTestServer().Acknowledge(context.Background(),
			&healthz.AcknowledgeRequest{Id: id, Path: healthzCheckPath("chassis 1")})
		wantCode(t, err, codes.Unimplemented)
		if !strings.Contains(err.Error(), "an artifact id under /tmp/dump") ||
			!strings.Contains(err.Error(), "acknowledge each id in Status.Artifacts") {
			t.Errorf("%q: message %q does not tell the caller what to do", id, err.Error())
		}
	}
	if len(client.ackIDs) != 0 || len(client.checkAckIDs) != 0 {
		t.Errorf("a job id reached the host: %v %v", client.ackIDs, client.checkAckIDs)
	}
}

// authenticate reports a role failure as a plain error. Every Healthz call turns it into
// PermissionDenied, and keeps a gRPC status it already has. Check and Acknowledge ask for
// write access, Get and Artifact for read access.
func TestHealthzAuth_PlainRoleErrorIsPermissionDenied(t *testing.T) {
	calls := []struct {
		name  string
		write bool
		call  func(*HealthzServer) error
	}{
		{"Get", false, func(s *HealthzServer) error {
			_, err := s.Get(context.Background(), &healthz.GetRequest{Path: healthzCheckPath("chassis 1")})
			return err
		}},
		{"Artifact", false, func(s *HealthzServer) error {
			return s.Artifact(&healthz.ArtifactRequest{Id: ssc.FakeCheckArtifactID}, &healthzCheckArtifactStream{})
		}},
		{"Acknowledge", true, func(s *HealthzServer) error {
			_, err := s.Acknowledge(context.Background(), &healthz.AcknowledgeRequest{Id: ssc.FakeCheckArtifactID})
			return err
		}},
		{"Check", true, func(s *HealthzServer) error {
			_, err := s.Check(context.Background(), &healthz.CheckRequest{Path: healthzCheckPath("chassis 1")})
			return err
		}},
	}
	for _, tc := range []struct {
		name    string
		authErr error
		want    codes.Code
	}{
		{"plain error", errors.New("role gnoi_readonly does not have write access"), codes.PermissionDenied},
		{"grpc status", status.Error(codes.Unauthenticated, "no client certificate"), codes.Unauthenticated},
	} {
		for _, c := range calls {
			t.Run(tc.name+"/"+c.name, func(t *testing.T) {
				var writes []bool
				patch := gomonkey.ApplyFunc(authenticate, func(config *Config, ctx context.Context, target string, writeAccess bool) (context.Context, error) {
					writes = append(writes, writeAccess)
					return ctx, tc.authErr
				})
				defer patch.Reset()
				wantCode(t, c.call(newHealthzCheckTestServer()), tc.want)
				if len(writes) != 1 || writes[0] != c.write {
					t.Errorf("%s writeAccess: got %v, want one call with %v", c.name, writes, c.write)
				}
			})
		}
	}
}
