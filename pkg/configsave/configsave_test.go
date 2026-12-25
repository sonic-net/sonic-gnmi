package configsave

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sonic-net/sonic-gnmi/pkg/exec"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	if c.command != "/usr/bin/systemd-run" {
		t.Errorf("command = %q", c.command)
	}
	want := []string{"--wait", "--collect", "--quiet", "--unit=gnmi-config-save",
		"--service-type=oneshot", "-p", "TimeoutStartSec=infinity",
		"-p", "StandardOutput=null", "-p", "StandardError=journal", "-p"}
	n := len(want)
	if len(c.args) != n+4 || !reflect.DeepEqual(c.args[:n], want) ||
		!strings.HasPrefix(c.args[n], "SyslogIdentifier=gnmi-config-save-") ||
		!reflect.DeepEqual(c.args[n+1:], []string{"/usr/local/bin/config", "save", "-y"}) {
		t.Errorf("args = %v", c.args)
	}
	if c.opts == nil || c.opts.Timeout != 120*time.Second || !c.opts.NoKillOnTimeout {
		t.Errorf("opts = %+v", c.opts)
	}
}

func TestSaveErrorMapping(t *testing.T) {
	fastRetries(t)
	tests := []struct {
		name string
		res  *exec.CommandResult
		err  error
		want string
	}{
		{"systemd-run stderr is not returned", &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1"), Stderr: "warn\n  Error: disk full  \nError: other\n", Stdout: "secret-out"}, nil, genericError},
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

func TestSaveSerialized(t *testing.T) {
	var running, maxRunning int32
	var mu sync.Mutex
	runner := func(ctx context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		mu.Lock()
		running++
		if running > maxRunning {
			maxRunning = running
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return &exec.CommandResult{}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := SaveWithRunner(context.Background(), runner); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if maxRunning != 1 {
		t.Errorf("max concurrent saves = %d, want 1", maxRunning)
	}
}

func TestSaveLockWaitIsBounded(t *testing.T) {
	saveLock <- struct{}{}
	defer func() { <-saveLock }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	called := false
	err := SaveWithRunner(ctx, func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		called = true
		return &exec.CommandResult{}, nil
	})
	if err == nil || status.Code(err) != codes.Unavailable || status.Convert(err).Message() != busyError || called {
		t.Fatalf("err = %v, called = %v", err, called)
	}
}

// A timed-out save returns an error but keeps running and keeps the lock
// until the host command exits.
func TestSaveTimeoutKeepsLockUntilCommandExits(t *testing.T) {
	release := make(chan struct{})
	finished := make(chan struct{})
	var cmdCtx context.Context
	started := make(chan struct{})
	slow := func(ctx context.Context, _ string, _ []string, _ *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		cmdCtx = ctx
		close(started)
		<-release
		close(finished)
		return &exec.CommandResult{}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()
	err := SaveWithRunner(ctx, slow)
	if err == nil || err.Error() != genericError {
		t.Fatalf("err = %v, want generic error", err)
	}
	if cmdCtx.Err() != nil {
		t.Error("command context was cancelled on timeout")
	}
	select {
	case <-finished:
		t.Fatal("command was interrupted")
	default:
	}

	// A second save cannot start while the first command is still running.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	called := false
	err = SaveWithRunner(ctx2, func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		called = true
		return &exec.CommandResult{}, nil
	})
	if err == nil || called {
		t.Fatalf("second save: err = %v, called = %v", err, called)
	}

	close(release)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("command did not finish")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := SaveWithRunner(context.Background(), fakeRunner(&call{}, &exec.CommandResult{}, nil)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lock not released after command exited")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSaveAlreadyExpiredContextDoesNotRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 50; i++ {
		called := false
		err := SaveWithRunner(ctx, func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
			called = true
			return &exec.CommandResult{}, nil
		})
		if err == nil || called {
			t.Fatalf("err = %v, called = %v", err, called)
		}
	}
}

// scriptedRunner answers systemd-run with unit and journalctl with journal.
func scriptedRunner(calls *[]call, unit *exec.CommandResult, journal *exec.CommandResult, journalErr error) Runner {
	return func(ctx context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		*calls = append(*calls, call{command, args, opts})
		if command == "/usr/bin/journalctl" {
			return journal, journalErr
		}
		return unit, nil
	}
}

func TestSaveFailureReadsOnlyThisRunsJournal(t *testing.T) {
	var calls []call
	unit := &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1")}
	journal := &exec.CommandResult{Stdout: "progress\nError: bad json\nError: later\n"}
	err := SaveWithRunner(context.Background(), scriptedRunner(&calls, unit, journal, nil))
	if err == nil || err.Error() != "Error: bad json" {
		t.Fatalf("err = %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	id := strings.TrimPrefix(calls[0].args[12], "SyslogIdentifier=")
	want := []string{"SYSLOG_IDENTIFIER=" + id, "_UID=0", "_TRANSPORT=stdout", "-o", "cat", "--no-pager"}
	if !strings.HasPrefix(id, "gnmi-config-save-") || calls[1].command != "/usr/bin/journalctl" || !reflect.DeepEqual(calls[1].args, want) {
		t.Errorf("journal call = %+v, want args %v", calls[1], want)
	}
	if calls[1].opts == nil || calls[1].opts.Timeout != 10*time.Second || !reflect.DeepEqual(calls[1].opts.Namespaces, []string{"mount"}) {
		t.Errorf("journal opts = %+v", calls[1].opts)
	}
}

func TestSaveFailureJournalFallback(t *testing.T) {
	fastRetries(t)
	unit := &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1")}
	for name, tc := range map[string]struct {
		journal *exec.CommandResult
		err     error
	}{
		"read error":   {nil, errors.New("boom /secret")},
		"result error": {&exec.CommandResult{Error: errors.New("exec failed"), Stdout: "Error: x"}, nil},
		"nonzero exit": {&exec.CommandResult{ExitCode: 1, Stdout: "Error: x"}, nil},
		"empty":        {&exec.CommandResult{}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var calls []call
			err := SaveWithRunner(context.Background(), scriptedRunner(&calls, unit, tc.journal, tc.err))
			if err == nil || err.Error() != genericError {
				t.Fatalf("err = %v, want generic", err)
			}
		})
	}
}

func fastRetries(t *testing.T) {
	d1, d2 := busyRetryDelay, journalRetryDelay
	busyRetryDelay, journalRetryDelay = time.Millisecond, time.Millisecond
	t.Cleanup(func() { busyRetryDelay, journalRetryDelay = d1, d2 })
}

func TestSaveRetriesWhileUnitNameIsStillLoaded(t *testing.T) {
	fastRetries(t)
	busy := &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1"), Stderr: "Failed to start transient service unit: Unit gnmi-config-save.service was already loaded or has a fragment file.\n"}
	n := 0
	run := func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		n++
		if n < 3 {
			return busy, nil
		}
		return &exec.CommandResult{}, nil
	}
	if err := SaveWithRunner(context.Background(), run); err != nil || n != 3 {
		t.Fatalf("err = %v, runs = %d; want success on third start", err, n)
	}
}

func TestSaveUnitStillBusyAfterRetryWindow(t *testing.T) {
	fastRetries(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	busy := &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1"), Stderr: "Unit gnmi-config-save.service was already loaded\n"}
	err := SaveWithRunner(ctx, fakeRunner(&call{}, busy, nil))
	if err == nil || status.Code(err) != codes.Unavailable || status.Convert(err).Message() != busyError {
		t.Fatalf("err = %v, want %q", err, busyError)
	}
}

func TestSaveJournalWaitsForErrorLine(t *testing.T) {
	fastRetries(t)
	unit := &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1")}
	reads := 0
	run := func(_ context.Context, command string, _ []string, _ *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		if command != "/usr/bin/journalctl" {
			return unit, nil
		}
		reads++
		if reads < 3 {
			return &exec.CommandResult{}, nil
		}
		return &exec.CommandResult{Stdout: "Error: late line\n"}, nil
	}
	err := SaveWithRunner(context.Background(), run)
	if err == nil || err.Error() != "Error: late line" || reads != 3 {
		t.Fatalf("err = %v, reads = %d", err, reads)
	}
}

func TestSaveCLIBusyIsUnavailable(t *testing.T) {
	fastRetries(t)
	run := func(_ context.Context, command string, _ []string, _ *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		if command == "/usr/bin/journalctl" {
			return &exec.CommandResult{Stdout: "Config is busy: another operation holds /run/lock/sonic-config.lock\n"}, nil
		}
		return &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1")}, nil
	}
	err := SaveWithRunner(context.Background(), run)
	if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != cliBusyError {
		t.Fatalf("err = %v, want Unavailable %q", err, cliBusyError)
	}
}

func TestSaveLockReleasedBeforeJournalRead(t *testing.T) {
	fastRetries(t)
	held := -1
	run := func(_ context.Context, command string, _ []string, _ *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		if command == "/usr/bin/journalctl" {
			held = len(saveLock)
			return &exec.CommandResult{Stdout: "Error: x\n"}, nil
		}
		return &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1")}, nil
	}
	if err := SaveWithRunner(context.Background(), run); err == nil || held != 0 {
		t.Fatalf("err = %v, lock held during journal read = %d; want 0", err, held)
	}
}

func TestSaveBusyRetriesStopWhenRequestExpires(t *testing.T) {
	fastRetries(t)
	ctx, cancel := context.WithCancel(context.Background())
	busy := &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1"), Stderr: "Unit gnmi-config-save.service was already loaded\n"}
	var starts int32
	run := func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		if atomic.AddInt32(&starts, 1) == 2 {
			cancel()
		}
		return busy, nil
	}
	_ = SaveWithRunner(ctx, run)
	select {
	case saveLock <- struct{}{}:
		<-saveLock
	case <-time.After(2 * time.Second):
		t.Fatal("lock not released")
	}
	if n := atomic.LoadInt32(&starts); n != 2 {
		t.Fatalf("starts = %d, want exactly 2; a save started after the request expired", n)
	}
}

func TestSaveDoesNotStartAfterDeadline(t *testing.T) {
	// The worker checks the deadline before its first start too.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := false
	deadline := ctx
	var backingOff atomic.Bool
	err := runSave(ctx, deadline, func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		started = true
		return &exec.CommandResult{}, nil
	}, func() {}, &backingOff, timings{time.Millisecond, time.Millisecond, 1})
	if started || err == nil {
		t.Fatalf("started = %v, err = %v; want no start and an error", started, err)
	}
}

func TestSaveDeadlineDuringBackoffReportsBusy(t *testing.T) {
	fastRetries(t)
	busyRetryDelay = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	busy := &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1"), Stderr: "Unit gnmi-config-save.service was already loaded\n"}
	err := SaveWithRunner(ctx, fakeRunner(&call{}, busy, nil))
	if err == nil || status.Code(err) != codes.Unavailable || status.Convert(err).Message() != busyError {
		t.Fatalf("err = %v, want %q", err, busyError)
	}
}

func TestSaveDeadlineAndRetryTimerTogetherReportBusy(t *testing.T) {
	fastRetries(t)
	busy := &exec.CommandResult{ExitCode: 1, Error: errors.New("exit 1"), Stderr: "Unit gnmi-config-save.service was already loaded\n"}
	for i := 0; i < 30; i++ {
		busyRetryDelay = 5 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		err := SaveWithRunner(ctx, fakeRunner(&call{}, busy, nil))
		cancel()
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("run %d: err = %v, want Unavailable", i, err)
		}
	}
}

func TestSaveJournalReadsStopWithWaitContext(t *testing.T) {
	fastRetries(t)
	ctx, cancel := context.WithCancel(context.Background())
	reads := 0
	run := func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		reads++
		cancel()
		return &exec.CommandResult{}, nil
	}
	_ = readJournal(ctx, run, "id", timings{time.Millisecond, time.Millisecond, 5})
	if reads != 1 {
		t.Fatalf("journal reads = %d, want 1 after the context ended", reads)
	}
}
