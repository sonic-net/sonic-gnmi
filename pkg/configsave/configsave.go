// Package configsave persists the running SONiC configuration by running
// "config save -y" on the host.
package configsave

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/sonic-net/sonic-gnmi/pkg/exec"
)

const (
	configCommand = "/usr/local/bin/config"
	saveTimeout   = 60 * time.Second
	genericError  = "config save failed"
)

// Runner runs a command on the host. exec.RunHostCommand satisfies it.
type Runner func(ctx context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error)

// Save runs "config save -y" on the host.
func Save(ctx context.Context) error {
	return SaveWithRunner(ctx, exec.RunHostCommand)
}

// SaveWithRunner runs "config save -y" using the given runner.
// Failures return the first stderr line containing "Error", or a generic
// message. Raw command output is never returned.
func SaveWithRunner(ctx context.Context, run Runner) error {
	result, err := run(ctx, configCommand, []string{"save", "-y"}, &exec.RunHostCommandOptions{Timeout: saveTimeout})
	if err != nil {
		return errors.New(genericError)
	}
	if result != nil && (result.Error != nil || result.ExitCode != 0) {
		return errors.New(failureMessage(result.Stderr))
	}
	return nil
}

func failureMessage(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, "Error") {
			return strings.TrimSpace(line)
		}
	}
	return genericError
}
