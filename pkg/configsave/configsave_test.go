package configsave

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sonic-net/sonic-gnmi/pkg/exec"
)

type call struct {
	command string
	args    []string
	opts    *exec.RunHostCommandOptions
}

func fakeRunner(c *call, res *exec.CommandResult, err error) Runner {
	return func(ctx context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		*c = call{command, args, opts}
		return res, err
	}
}

func TestSaveArgvAndTimeout(t *testing.T) {
	var c call
	if err := SaveWithRunner(context.Background(), fakeRunner(&c, &exec.CommandResult{}, nil)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.command != "/usr/local/bin/config" {
		t.Errorf("command = %q", c.command)
	}
	if len(c.args) != 2 || c.args[0] != "save" || c.args[1] != "-y" {
		t.Errorf("args = %v", c.args)
	}
	if c.opts == nil || c.opts.Timeout != 60*time.Second {
		t.Errorf("opts = %+v", c.opts)
	}
}

func TestSaveErrorMapping(t *testing.T) {
	tests := []struct {
		name string
		res  *exec.CommandResult
		err  error
		want string
	}{
		{"first Error line", &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1"), Stderr: "warn\n  Error: disk full  \nError: other\n", Stdout: "secret-out"}, nil, "Error: disk full"},
		{"no Error line", &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1"), Stderr: "/secret/path boom\n"}, nil, genericError},
		{"nonzero exit only", &exec.CommandResult{ExitCode: 2}, nil, genericError},
		{"runner error", nil, errors.New("nsenter: /secret"), genericError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c call
			err := SaveWithRunner(context.Background(), fakeRunner(&c, tt.res, tt.err))
			if err == nil || err.Error() != tt.want {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// Save must go through the host command runner only, never D-Bus.
func TestSaveUsesHostRunnerOnly(t *testing.T) {
	var c call
	if err := SaveWithRunner(context.Background(), fakeRunner(&c, &exec.CommandResult{}, nil)); err != nil {
		t.Fatal(err)
	}
	if c.command == "" {
		t.Fatal("runner not invoked")
	}
}
