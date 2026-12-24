package os

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	gnoi_os_pb "github.com/openconfig/gnoi/os"
	"github.com/sonic-net/sonic-gnmi/pkg/exec"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const sonicInstallerList = `Current: SONiC-OS-20261012.01
Next: SONiC-OS-20261012.01
Available:
SONiC-OS-20261012.01
SONiC-OS-20261201.02
`

type installerCall struct {
	args    []string
	timeout time.Duration
}

// fakeInstaller answers sonic-installer list with listOutput and records
// every call. failOn names the subcommand that fails, if any.
func fakeInstaller(listOutput, failOn string, calls *[]installerCall) hostCommandRunner {
	return func(_ context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		if command != sonicInstallerPath {
			return nil, errors.New("unexpected command " + command)
		}
		*calls = append(*calls, installerCall{args: slices.Clone(args), timeout: opts.Timeout})
		if args[0] == failOn {
			return &exec.CommandResult{Stdout: "stdout-sentinel", Stderr: "stderr-sentinel", ExitCode: 1, Error: errors.New("exit status 1")}, nil
		}
		if args[0] == "list" {
			return &exec.CommandResult{Stdout: listOutput}, nil
		}
		return &exec.CommandResult{}, nil
	}
}

func TestHandleActivate(t *testing.T) {
	var calls []installerCall
	resp, err := handleActivate(context.Background(), "SONiC-OS-20261201.02", time.Minute, 2*time.Minute,
		fakeInstaller(sonicInstallerList, "", &calls))
	if err != nil {
		t.Fatalf("handleActivate() error = %v", err)
	}
	if resp.GetActivateOk() == nil {
		t.Fatalf("handleActivate() = %v, want ActivateOk", resp)
	}
	want := []installerCall{
		{args: []string{"list"}, timeout: time.Minute},
		{args: []string{"set-default", "SONiC-OS-20261201.02"}, timeout: 2 * time.Minute},
	}
	if !slices.EqualFunc(calls, want, func(a, b installerCall) bool {
		return slices.Equal(a.args, b.args) && a.timeout == b.timeout
	}) {
		t.Errorf("sonic-installer calls = %v, want %v", calls, want)
	}
}

func TestHandleActivateNotInstalled(t *testing.T) {
	for _, version := range []string{"SONiC-OS-20260101.01", "Current", "", "SONiC-OS-20261201"} {
		t.Run(version, func(t *testing.T) {
			var calls []installerCall
			resp, err := handleActivate(context.Background(), version, time.Minute, time.Minute,
				fakeInstaller(sonicInstallerList, "", &calls))
			if err != nil {
				t.Fatalf("handleActivate() error = %v", err)
			}
			if got := resp.GetActivateError().GetType(); got != gnoi_os_pb.ActivateError_NON_EXISTENT_VERSION {
				t.Errorf("handleActivate() = %v, want NON_EXISTENT_VERSION", resp)
			}
			if len(calls) != 1 {
				t.Errorf("sonic-installer calls = %v, want list only", calls)
			}
		})
	}
}

func TestHandleActivateCommandFailures(t *testing.T) {
	tests := []struct {
		failOn string
		detail string
	}{
		{failOn: "list", detail: listImagesFailedMessage},
		{failOn: "set-default", detail: activateSetDefaultMessage},
	}
	for _, tt := range tests {
		t.Run(tt.failOn, func(t *testing.T) {
			var calls []installerCall
			resp, err := handleActivate(context.Background(), "SONiC-OS-20261201.02", time.Minute, time.Minute,
				fakeInstaller(sonicInstallerList, tt.failOn, &calls))
			if err != nil {
				t.Fatalf("handleActivate() error = %v", err)
			}
			activateErr := resp.GetActivateError()
			if activateErr.GetType() != gnoi_os_pb.ActivateError_UNSPECIFIED || activateErr.GetDetail() != tt.detail {
				t.Errorf("handleActivate() = %v, want UNSPECIFIED %q", resp, tt.detail)
			}
			if strings.Contains(activateErr.GetDetail(), "sentinel") {
				t.Errorf("handleActivate() detail %q contains command output", activateErr.GetDetail())
			}
		})
	}
}

func TestHandleActivateExecutorFailures(t *testing.T) {
	for name, run := range map[string]hostCommandRunner{
		"executor error": func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
			return nil, errors.New("/host/secret/error-sentinel")
		},
		"nil result": func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
			return nil, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := handleActivate(context.Background(), "SONiC-OS-20261201.02", time.Minute, time.Minute, run)
			if err != nil {
				t.Fatalf("handleActivate() error = %v", err)
			}
			if resp.GetActivateError().GetDetail() != listImagesFailedMessage {
				t.Errorf("handleActivate() = %v, want %q", resp, listImagesFailedMessage)
			}
		})
	}
}

func TestHandleActivateRequestContext(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	for _, tt := range []struct {
		name string
		ctx  context.Context
		code codes.Code
	}{
		{name: "canceled", ctx: canceled, code: codes.Canceled},
		{name: "deadline", ctx: expired, code: codes.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := handleActivate(tt.ctx, "SONiC-OS-20261201.02", time.Minute, time.Minute,
				func(ctx context.Context, _ string, _ []string, _ *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
					return &exec.CommandResult{Error: ctx.Err()}, nil
				})
			if resp != nil {
				t.Errorf("handleActivate() response = %v, want nil", resp)
			}
			if status.Code(err) != tt.code {
				t.Errorf("handleActivate() error = %v, want %v", err, tt.code)
			}
		})
	}
}

func TestHandleActivateOperationTimeout(t *testing.T) {
	resp, err := handleActivate(context.Background(), "SONiC-OS-20261201.02", 20*time.Millisecond, time.Minute,
		func(ctx context.Context, _ string, _ []string, _ *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
			<-ctx.Done()
			return &exec.CommandResult{Error: ctx.Err()}, nil
		})
	if err != nil {
		t.Fatalf("handleActivate() error = %v", err)
	}
	if resp.GetActivateError().GetDetail() != listImagesFailedMessage {
		t.Errorf("handleActivate() = %v, want %q", resp, listImagesFailedMessage)
	}
}

func TestParseAvailableVersions(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   []string
	}{
		{name: "standard output", output: sonicInstallerList, want: []string{"SONiC-OS-20261012.01", "SONiC-OS-20261201.02"}},
		{name: "mixed case label and spaces", output: "Current: a\n  available:  \n  a  \n\n b\n", want: []string{"a", "b"}},
		{name: "no available label", output: "Current: a\nNext: a\n"},
		{name: "empty output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseAvailableVersions(tt.output); !slices.Equal(got, tt.want) {
				t.Errorf("parseAvailableVersions() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandleActivateSignature(t *testing.T) {
	var _ func(context.Context, *gnoi_os_pb.ActivateRequest) (*gnoi_os_pb.ActivateResponse, error) = HandleActivate
}
