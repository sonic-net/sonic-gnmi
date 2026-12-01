// Package oras implements the SONiC gNOI Oras service.
//
// This is the PoC implementation tracked by ADO Feature #37984064 and the
// design doc at doc/oras-pull-design.md. It supports a single Pull RPC that
// streams an OCI/ORAS artifact from a registry to a local file on the target,
// reporting progress along the way.
package oras

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	log "github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/sonic-net/sonic-gnmi/pkg/hostfs"
	oraspb "github.com/sonic-net/sonic-gnmi/proto/gnoi/oras"
)

const (
	// progressInterval bounds how often PullProgress messages are emitted.
	progressInterval = 1 * time.Second
)

// HandlePull implements the Pull RPC. The implementation is server-streaming:
// it emits a single PullStarted once the manifest is resolved, zero or more
// PullProgress messages while bytes are being transferred, and a final
// PullResult on success. Returning any error (including from stream.Send)
// terminates the stream.
func HandlePull(req *oraspb.PullRequest, stream oraspb.Oras_PullServer) error {
	if err := validatePullRequest(req); err != nil {
		return err
	}
	repo, err := newRepository(req)
	if err != nil {
		return err
	}
	return handlePullWithRepo(req, stream, repo)
}

// safeStream wraps an Oras_PullServer with a mutex so that progressLoop and
// the main goroutine can both Send without racing on the gRPC stream.
// gRPC's ServerStream.Send is not safe for concurrent use.
type safeStream struct {
	mu     sync.Mutex
	stream oraspb.Oras_PullServer
}

func (s *safeStream) Send(r *oraspb.PullResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stream.Send(r)
}

func (s *safeStream) Context() context.Context { return s.stream.Context() }

// handlePullWithRepo is the testable seam: HandlePull does request validation
// and constructs the repository, then delegates here. Tests construct the
// repository themselves (e.g. with PlainHTTP=true against an httptest server).
func handlePullWithRepo(req *oraspb.PullRequest, stream oraspb.Oras_PullServer, repo *remote.Repository) error {
	ss := &safeStream{stream: stream}
	ctx := ss.Context()
	started := time.Now()

	ref := pullReference(req)
	log.Infof("[Oras.Pull] resolving %s/%s@%s", req.GetRegistry(), req.GetRepository(), ref)

	manifestDesc, err := repo.Resolve(ctx, ref)
	if err != nil {
		return mapRegistryError(err, "resolve manifest")
	}

	// Fetch manifest bytes so we can pick the single layer.
	mfRC, err := repo.Fetch(ctx, manifestDesc)
	if err != nil {
		return mapRegistryError(err, "fetch manifest")
	}
	mfBytes, err := io.ReadAll(mfRC)
	mfRC.Close()
	if err != nil {
		return status.Errorf(codes.Internal, "read manifest: %v", err)
	}

	layer, err := pickSingleLayer(mfBytes)
	if err != nil {
		return err
	}

	if err := ss.Send(&oraspb.PullResponse{
		Event: &oraspb.PullResponse_Started{
			Started: &oraspb.PullStarted{
				ManifestDigest: manifestDesc.Digest.String(),
				TotalBytes:     uint64(layer.Size),
			},
		},
	}); err != nil {
		return err
	}

	// Pin the destination parent and stage privately on the same filesystem.
	mapper := hostfs.Mapper{Mount: hostfs.HostMount, PreserveMapped: true}
	parent, err := hostfs.OpenStagingDir(mapper, req.GetLocalPath(), 0)
	if err != nil {
		return status.Errorf(codes.Internal, "open staging parent: %v", err)
	}
	defer parent.Close()
	staging, err := parent.CreateTempDir()
	if err != nil {
		return status.Errorf(codes.Internal, "create staging dir: %v", err)
	}
	defer parent.Remove(staging.Name())
	defer staging.Close()
	const stagedName = "blob"
	staged, err := staging.Create(stagedName, 0666)
	if err != nil {
		return mapRegistryError(err, "create staging file")
	}
	defer staging.Remove(stagedName)

	// Progress tracker. oras-go does not surface progress callbacks for
	// non-Copy fetches, so we tee the fetch through a tracked reader.
	var transferred atomic.Uint64
	progressDone := make(chan struct{})
	progressExited := make(chan struct{})
	go func() {
		progressLoop(ctx, ss, &transferred, uint64(layer.Size), progressDone)
		close(progressExited)
	}()

	fetchErr := fetchLayerWithProgress(ctx, repo, layer, staged, &transferred)
	closeErr := staged.Close()

	// Stop the progress goroutine and wait for it to drain before any
	// further Send on the stream, so the final PullResult can never race
	// with a PullProgress (even though safeStream would serialize them).
	close(progressDone)
	<-progressExited

	if fetchErr != nil {
		return mapRegistryError(fetchErr, "fetch layer")
	}
	if closeErr != nil {
		return mapRegistryError(closeErr, "close staging file")
	}
	if err := parent.PublishFrom(staging, stagedName, filepath.Base(filepath.Clean(req.GetLocalPath()))); err != nil {
		return status.Errorf(codes.Internal, "rename to local_path: %v", err)
	}

	return ss.Send(&oraspb.PullResponse{
		Event: &oraspb.PullResponse_Result{
			Result: &oraspb.PullResult{
				ManifestDigest: manifestDesc.Digest.String(),
				LayerDigest:    layer.Digest.String(),
				BytesWritten:   uint64(layer.Size),
				LocalPath:      req.GetLocalPath(),
				Elapsed:        durationpb.New(time.Since(started)),
			},
		},
	})
}

func validatePullRequest(req *oraspb.PullRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "request cannot be nil")
	}
	if req.GetRegistry() == "" {
		return status.Error(codes.InvalidArgument, "registry is required")
	}
	if req.GetRepository() == "" {
		return status.Error(codes.InvalidArgument, "repository is required")
	}
	if req.GetTag() == "" && req.GetDigest() == "" {
		return status.Error(codes.InvalidArgument, "either tag or digest is required")
	}
	if req.GetLocalPath() == "" {
		return status.Error(codes.InvalidArgument, "local_path is required")
	}
	if err := validateLocalPath(req.GetLocalPath()); err != nil {
		return status.Errorf(codes.FailedPrecondition, "invalid local_path: %v", err)
	}
	return nil
}

func validateLocalPath(p string) error { return hostfs.Validate(p) }

func pullReference(req *oraspb.PullRequest) string {
	if d := req.GetDigest(); d != "" {
		return d
	}
	return req.GetTag()
}

// maxRegistryRedirects matches net/http's default redirect limit. ORAS v2.6.2
// installs its own CheckRedirect when the caller does not provide one, which
// bypasses that default, so newRepository sets an explicit bound.
const maxRegistryRedirects = 10

func checkRegistryRedirect(_ *http.Request, via []*http.Request) error {
	if len(via) >= maxRegistryRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRegistryRedirects)
	}
	return nil
}

func newRepository(req *oraspb.PullRequest) (*remote.Repository, error) {
	repoRef := fmt.Sprintf("%s/%s", req.GetRegistry(), req.GetRepository())
	repo, err := remote.NewRepository(repoRef)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid repository reference %q: %v", repoRef, err)
	}

	// Use http.DefaultTransport so the standard HTTP_PROXY/HTTPS_PROXY/
	// NO_PROXY env vars (honored by http.ProxyFromEnvironment) take effect.
	// On lab testbeds where the target needs a proxy to reach the registry,
	// set those env vars on the gnmi process; production switches with a
	// route to the registry need no configuration.
	client := &auth.Client{
		Client: &http.Client{
			Transport:     retry.NewTransport(http.DefaultTransport),
			CheckRedirect: checkRegistryRedirect,
		},
		Cache: auth.NewCache(),
	}
	if basic := req.GetAuth().GetBasic(); basic != nil {
		username, password := basic.GetUsername(), basic.GetPassword()
		client.Credential = func(_ context.Context, _ string) (auth.Credential, error) {
			return auth.Credential{Username: username, Password: password}, nil
		}
	}
	repo.Client = client
	return repo, nil
}

func pickSingleLayer(manifest []byte) (ocispec.Descriptor, error) {
	var m ocispec.Manifest
	if err := parseManifest(manifest, &m); err != nil {
		return ocispec.Descriptor{}, status.Errorf(codes.Internal, "parse manifest: %v", err)
	}
	if len(m.Layers) != 1 {
		return ocispec.Descriptor{}, status.Errorf(codes.InvalidArgument,
			"PoC supports single-layer artifacts only; manifest has %d layers", len(m.Layers))
	}
	layer := m.Layers[0]
	if layer.Size < 0 {
		return ocispec.Descriptor{}, status.Error(codes.InvalidArgument, "invalid layer size")
	}
	return layer, nil
}

// fetchLayerWithProgress copies and verifies one layer while tracking progress.
func fetchLayerWithProgress(ctx context.Context, src *remote.Repository, layer ocispec.Descriptor, dst io.Writer, transferred *atomic.Uint64) error {
	rc, err := src.Fetch(ctx, layer)
	if err != nil {
		return err
	}
	defer rc.Close()

	verified := content.NewVerifyReader(&countingReader{r: rc, n: transferred}, layer)
	if _, err := io.Copy(dst, verified); err != nil {
		return err
	}
	return verified.Verify()
}

func progressLoop(ctx context.Context, stream *safeStream, transferred *atomic.Uint64, total uint64, done <-chan struct{}) {
	tick := time.NewTicker(progressInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-tick.C:
			cur := transferred.Load()
			if err := stream.Send(&oraspb.PullResponse{
				Event: &oraspb.PullResponse_Progress{
					Progress: &oraspb.PullProgress{
						BytesTransferred: cur,
						TotalBytes:       total,
					},
				},
			}); err != nil {
				log.V(1).Infof("[Oras.Pull] progress send failed: %v", err)
				return
			}
		}
	}
}

type countingReader struct {
	r io.Reader
	n *atomic.Uint64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n.Add(uint64(n))
	}
	return n, err
}

// mapRegistryError translates oras-go / network errors into gRPC status codes
// that match the design doc. Prefers typed-error inspection over substring
// matching so that unrelated error text containing words like "404" or
// "not found" does not get misclassified.
func mapRegistryError(err error, op string) error {
	if err == nil {
		return nil
	}

	// oras-go typed errors.
	var ec *errcode.ErrorResponse
	if errors.As(err, &ec) {
		switch ec.StatusCode {
		case http.StatusUnauthorized:
			return status.Errorf(codes.Unauthenticated, "%s: %v", op, err)
		case http.StatusForbidden:
			return status.Errorf(codes.PermissionDenied, "%s: %v", op, err)
		case http.StatusNotFound:
			return status.Errorf(codes.NotFound, "%s: %v", op, err)
		}
	}
	if errors.Is(err, errdef.ErrNotFound) {
		return status.Errorf(codes.NotFound, "%s: %v", op, err)
	}

	// Network-level classification.
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return status.Errorf(codes.Unavailable, "%s: %v", op, err)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return status.Errorf(codes.Unavailable, "%s: %v", op, err)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return status.Errorf(codes.Unavailable, "%s: %v", op, err)
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return status.Errorf(codes.Unavailable, "%s: %v", op, err)
	}

	// Disk-full is a syscall errno on Linux.
	if errors.Is(err, syscall.ENOSPC) {
		return status.Errorf(codes.ResourceExhausted, "%s: %v", op, err)
	}

	return status.Errorf(codes.Internal, "%s: %v", op, err)
}
