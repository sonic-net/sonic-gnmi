package os

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	log "github.com/golang/glog"
	gnoi_os_pb "github.com/openconfig/gnoi/os"
	"github.com/sonic-net/sonic-gnmi/pkg/exec"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	activateListTimeout       = 60 * time.Second
	activateSetDefaultTimeout = 2 * time.Minute
	listImagesFailedMessage   = "failed to list the installed SONiC images"
	activateSetDefaultMessage = "failed to set the default SONiC image"
)

// HandleActivate implements the business logic for OS.Activate RPC using
// sonic-installer. It makes the requested version the default boot image, so
// it stays in use for all later boots. Rebooting into it is left to the caller.
func HandleActivate(ctx context.Context, req *gnoi_os_pb.ActivateRequest) (*gnoi_os_pb.ActivateResponse, error) {
	return handleActivate(ctx, req.GetVersion(), activateListTimeout, activateSetDefaultTimeout, exec.RunHostCommand)
}

func handleActivate(ctx context.Context, version string, listTimeout, setDefaultTimeout time.Duration, run hostCommandRunner) (*gnoi_os_pb.ActivateResponse, error) {
	log.V(1).Infof("HandleActivate: activating %s", version)

	stdout, err := runSonicInstaller(ctx, listTimeout, run, "list")
	if err != nil {
		log.Errorf("HandleActivate: listing the installed images failed: %v", err)
		return activateCommandError(ctx, listImagesFailedMessage)
	}
	if !slices.Contains(parseAvailableVersions(stdout), version) {
		return activateError(gnoi_os_pb.ActivateError_NON_EXISTENT_VERSION,
			fmt.Sprintf("image %q is not installed", version)), nil
	}

	if _, err := runSonicInstaller(ctx, setDefaultTimeout, run, "set-default", version); err != nil {
		log.Errorf("HandleActivate: setting %s as the default image failed: %v", version, err)
		return activateCommandError(ctx, activateSetDefaultMessage)
	}

	log.V(1).Infof("HandleActivate: %s is the default image", version)
	return &gnoi_os_pb.ActivateResponse{
		Response: &gnoi_os_pb.ActivateResponse_ActivateOk{ActivateOk: &gnoi_os_pb.ActivateOK{}},
	}, nil
}

// runSonicInstaller runs sonic-installer on the host and returns its standard
// output. The error holds the command output, so it is for logging only.
func runSonicInstaller(ctx context.Context, timeout time.Duration, run hostCommandRunner, args ...string) (string, error) {
	operationCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result, err := run(operationCtx, sonicInstallerPath, args, &exec.RunHostCommandOptions{Timeout: timeout})
	if err != nil {
		return "", err
	}
	if result == nil {
		return "", fmt.Errorf("no result")
	}
	if result.Error != nil {
		return "", fmt.Errorf("exit code %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return result.Stdout, nil
}

// activateCommandError reports a failed host command. A canceled or expired
// request is returned as such; any other failure is an ActivateError whose
// detail does not include the command output.
func activateCommandError(ctx context.Context, message string) (*gnoi_os_pb.ActivateResponse, error) {
	if err := requestError(ctx, "OS Activate"); err != nil {
		return nil, err
	}
	return activateError(gnoi_os_pb.ActivateError_UNSPECIFIED, message), nil
}

// requestError returns the gRPC error for a canceled or expired request, or
// nil while the request is live.
func requestError(ctx context.Context, rpc string) error {
	switch ctx.Err() {
	case context.Canceled:
		return status.Errorf(codes.Canceled, "%s request canceled", rpc)
	case context.DeadlineExceeded:
		return status.Errorf(codes.DeadlineExceeded, "%s request deadline exceeded", rpc)
	}
	return nil
}

func activateError(errType gnoi_os_pb.ActivateError_Type, detail string) *gnoi_os_pb.ActivateResponse {
	return &gnoi_os_pb.ActivateResponse{
		Response: &gnoi_os_pb.ActivateResponse_ActivateError{
			ActivateError: &gnoi_os_pb.ActivateError{Type: errType, Detail: detail},
		},
	}
}

// parseAvailableVersions returns the images listed after "Available:" in the
// output of sonic-installer list.
func parseAvailableVersions(output string) []string {
	var versions []string
	available := false
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if label, _, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(label), "Available") {
			available = true
			continue
		}
		if available && line != "" {
			versions = append(versions, line)
		}
	}
	return versions
}
