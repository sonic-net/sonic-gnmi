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
	if !acquire(waitCtx) {
		return errors.New(genericError)
	}
	return saveLocked(ctx, waitCtx, run)
}

// ApplyAndSave runs apply and then saves the configuration while holding the
// save lock, so a save never persists a partially applied update. The lock
// wait and the save each get their own save-timeout deadline.
func ApplyAndSave(ctx context.Context, apply func() error) error {
	return applyAndSave(ctx, apply, exec.RunHostCommand)
}

func applyAndSave(ctx context.Context, apply func() error, run Runner) error {
	lockCtx, cancelLock := context.WithTimeout(ctx, saveTimeout)
	defer cancelLock()
	if !acquire(lockCtx) {
		return errors.New(genericError)
	}
	if err := apply(); err != nil {
		<-saveLock
		return err
	}
	saveCtx, cancelSave := context.WithTimeout(ctx, saveTimeout)
	defer cancelSave()
	return saveLocked(ctx, saveCtx, run)
}

// acquire takes the save lock unless ctx has expired. It does not start a
// save for an already expired request even if the lock is free.
func acquire(ctx context.Context) bool {
	select {
	case saveLock <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	if ctx.Err() != nil {
		<-saveLock
		return false
	}
	return true
}

// saveLocked runs the save with the lock held and releases the lock only when
// the host command exits, even if the caller stops waiting at deadline.
func saveLocked(ctx, deadline context.Context, run Runner) error {
	done := make(chan error, 1)
	go func() {
		defer func() { <-saveLock }()
		done <- runSave(context.WithoutCancel(ctx), run)
	}()
	select {
	case err := <-done:
		return err
	case <-deadline.Done():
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
