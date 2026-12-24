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
// serialized. The save is never interrupted: the CLI rewrites the startup
// files in place, so killing it could leave partial JSON. When ctx or the save
// timeout expires, the caller gets a generic error and the lock stays held
// until the host command exits.
// Failures return the first stderr line containing "Error", or a generic
// message. Raw command output is never returned.
func SaveWithRunner(ctx context.Context, run Runner) error {
	waitCtx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	select {
	case saveLock <- struct{}{}:
	case <-waitCtx.Done():
		return errors.New(genericError)
	}

	done := make(chan error, 1)
	go func() {
		defer func() { <-saveLock }()
		done <- runSave(context.WithoutCancel(ctx), run)
	}()
	select {
	case err := <-done:
		return err
	case <-waitCtx.Done():
		return errors.New(genericError)
	}
}

func runSave(ctx context.Context, run Runner) error {
	opts := &exec.RunHostCommandOptions{Timeout: saveTimeout, NoKillOnTimeout: true}
	result, err := run(ctx, configCommand, []string{"save", "-y"}, opts)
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
