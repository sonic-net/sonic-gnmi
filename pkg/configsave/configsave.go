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
	// The save runs as a transient host unit so that stopping the gNMI
	// container cannot kill it mid-write. The fixed unit name also keeps a
	// second save from starting while one is still running.
	systemdRun    = "/usr/bin/systemd-run"
	unitName      = "gnmi-config-save"
	configCommand = "/usr/local/bin/config"
	saveTimeout   = 60 * time.Second
	genericError  = "config save failed"
	busyError     = "config save already in progress"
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

// SaveWithRunner runs "config save -y" as a transient host unit using the
// given runner. Saves are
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
		return errors.New(busyError)
	}
	return saveLocked(ctx, waitCtx, run)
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
	args := []string{"--wait", "--collect", "--pipe", "--quiet", "--unit=" + unitName, configCommand, "save", "-y"}
	result, err := run(ctx, systemdRun, args, opts)
	if err != nil {
		return errors.New(genericError)
	}
	if result != nil && (result.Error != nil || result.ExitCode != 0) {
		return errors.New(failureMessage(result.Stderr))
	}
	return nil
}

func failureMessage(stderr string) string {
	if strings.Contains(stderr, unitName+".service") && strings.Contains(stderr, "already") {
		return busyError
	}
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, "Error") {
			return strings.TrimSpace(line)
		}
	}
	return genericError
}
