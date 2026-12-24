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

// saveLock serializes saves: the CLI rewrites the startup files in place, so
// overlapping saves could leave invalid JSON. A channel lets waiters give up.
var saveLock = make(chan struct{}, 1)

// Runner runs a command on the host. exec.RunHostCommand satisfies it.
type Runner func(ctx context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error)

// Save runs "config save -y" on the host.
func Save(ctx context.Context) error {
	return SaveWithRunner(ctx, exec.RunHostCommand)
}

// SaveWithRunner runs "config save -y" using the given runner. Saves are
// serialized; waiting for an earlier save and the save itself share one
// save-timeout deadline.
// Failures return the first stderr line containing "Error", or a generic
// message. Raw command output is never returned.
func SaveWithRunner(ctx context.Context, run Runner) error {
	waitCtx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	select {
	case saveLock <- struct{}{}:
		defer func() { <-saveLock }()
	case <-waitCtx.Done():
		return errors.New(genericError)
	}

	result, err := run(waitCtx, configCommand, []string{"save", "-y"}, &exec.RunHostCommandOptions{Timeout: saveTimeout})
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
