// Package configsave persists the running SONiC configuration by running
// "config save -y" on the host.
package configsave

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sonic-net/sonic-gnmi/pkg/exec"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// The save runs as a transient host unit so that stopping the gNMI
	// container cannot kill it mid-write. The fixed unit name also keeps a
	// second save from starting while one is still running.
	systemdRun     = "/usr/bin/systemd-run"
	unitName       = "gnmi-config-save"
	journalctl     = "/usr/bin/journalctl"
	identPrefix    = unitName + "-"
	journalTimeout = 10 * time.Second
	configCommand  = "/usr/local/bin/config"
	// The config CLI waits up to 60s for its host lock (sonic-utilities
	// PR 5251) and then runs the save, so allow that wait plus the save.
	saveTimeout   = 120 * time.Second
	genericError  = "config save failed"
	busyError     = "config save already in progress"
	cliBusyError  = "config is busy, retry later"
	cliBusyMarker = "config is busy"
)

// Pauses used while waiting on systemd and journald; variables for tests.
var (
	busyRetryDelay    = 250 * time.Millisecond
	journalRetryDelay = 200 * time.Millisecond
	journalAttempts   = 5
)

// saveLock serializes saves inside this process. The CLI lock (shared for
// save) does not stop two saves from overlapping, and the fixed unit name
// would only fail the second one. The queue lets a second request wait and
// then run instead of erroring, and a channel lets waiters give up.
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
		return status.Error(codes.Unavailable, busyError)
	}
	// Snapshot the tunables here so a worker that outlives this call never
	// reads the package variables again.
	return saveLocked(ctx, waitCtx, run, timings{busyRetryDelay, journalRetryDelay, journalAttempts})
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
// timings holds the retry settings for one save.
type timings struct {
	busyDelay, journalDelay time.Duration
	journalAttempts         int
}

func saveLocked(ctx, deadline context.Context, run Runner, tm timings) error {
	var backingOff atomic.Bool
	done := make(chan error, 1)
	go func() {
		var once sync.Once
		release := func() { once.Do(func() { <-saveLock }) }
		defer release()
		done <- runSave(context.WithoutCancel(ctx), deadline, run, release, &backingOff, tm)
	}()
	select {
	case err := <-done:
		return err
	case <-deadline.Done():
		// No writer started if the worker is only waiting out a busy unit.
		if backingOff.Load() {
			return status.Error(codes.Unavailable, busyError)
		}
		return errors.New(genericError)
	}
}

// runSave starts the unit and waits for it. It calls release as soon as the
// writer has exited, before reading diagnostics. The deadline is checked
// before every start, but a start already handed to the runner finishes.
func runSave(ctx, deadline context.Context, run Runner, release func(), backingOff *atomic.Bool, tm timings) error {
	runID, err := newRunID()
	if err != nil {
		return errors.New(genericError)
	}
	ident := identPrefix + runID
	opts := &exec.RunHostCommandOptions{Timeout: saveTimeout, NoKillOnTimeout: true}
	args := []string{
		"--wait", "--collect", "--quiet", "--unit=" + unitName,
		// oneshot reports a signal-terminated save as a failure; no start
		// timeout, so systemd never stops a running writer.
		"--service-type=oneshot", "-p", "TimeoutStartSec=infinity",
		// The syslog identifier is a unique tag that journald takes from
		// the log stream, so it survives the unit being removed.
		"-p", "StandardOutput=null", "-p", "StandardError=journal",
		"-p", "SyslogIdentifier=" + ident,
		configCommand, "save", "-y",
	}
	started := false
	for {
		if deadline.Err() != nil {
			if started {
				return status.Error(codes.Unavailable, busyError)
			}
			return errors.New(genericError)
		}
		// Cleared only now that the deadline check passed, so a timer and
		// the deadline firing together still report busy.
		backingOff.Store(false)
		started = true
		result, err := run(ctx, systemdRun, args, opts)
		if err != nil {
			return errors.New(genericError)
		}
		if result == nil || (result.Error == nil && result.ExitCode == 0) {
			return nil
		}
		if !isBusy(result.Stderr) {
			release()
			out := readJournal(deadline, run, ident, tm)
			if hasCLIBusy(out) {
				return status.Error(codes.Unavailable, cliBusyError)
			}
			return errors.New(failureMessage(out))
		}
		// The previous unit may have exited but not been unloaded yet.
		backingOff.Store(true)
		if dl, ok := deadline.Deadline(); ok && time.Now().Add(tm.busyDelay).After(dl) {
			return status.Error(codes.Unavailable, busyError)
		}
		select {
		case <-deadline.Done():
			return status.Error(codes.Unavailable, busyError)
		case <-time.After(tm.busyDelay):
		}
	}
}

// readJournal returns the output of this run only, found by its unique syslog
// identifier. Journald can lag behind the unit exit, so it waits a bounded
// time for an "Error" line. ctx stops the lookup. It returns what it found,
// or "" if the journal cannot be read.
func readJournal(ctx context.Context, run Runner, ident string, tm timings) string {
	// Only the mount namespace is needed. nsenter forks when entering a PID
	// namespace, and a timeout would then leave journalctl running.
	opts := &exec.RunHostCommandOptions{Timeout: journalTimeout, Namespaces: []string{"mount"}}
	// The tag is sender-supplied, so also require journald's trusted fields:
	// root-owned output from a service stream.
	args := []string{"SYSLOG_IDENTIFIER=" + ident, "_UID=0", "_TRANSPORT=stdout", "-o", "cat", "--no-pager"}
	out := ""
	for i := 0; i < tm.journalAttempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return out
			case <-time.After(tm.journalDelay):
			}
		}
		if ctx.Err() != nil {
			return out
		}
		result, err := run(ctx, journalctl, args, opts)
		if err != nil || result == nil || result.Error != nil || result.ExitCode != 0 {
			continue
		}
		out = result.Stdout
		if failureMessage(out) != genericError || hasCLIBusy(out) {
			break
		}
	}
	return out
}

// hasCLIBusy reports whether the CLI gave up waiting for its host lock
// because a reload, load or patch is running. Callers can retry.
func hasCLIBusy(output string) bool {
	return strings.Contains(strings.ToLower(output), cliBusyMarker)
}

func newRunID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func isBusy(stderr string) bool {
	return strings.Contains(stderr, unitName+".service") && strings.Contains(stderr, "already")
}

func failureMessage(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "Error") {
			return strings.TrimSpace(line)
		}
	}
	return genericError
}
