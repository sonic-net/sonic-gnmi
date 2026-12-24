package configsave

import (
	"context"
	"errors"
	"sync"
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
	if c.opts == nil || c.opts.Timeout != 60*time.Second || !c.opts.NoKillOnTimeout {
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
	if err == nil || err.Error() != genericError || called {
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

func TestApplyAndSaveOrderingAndLock(t *testing.T) {
	var order []string
	run := func(context.Context, string, []string, *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		order = append(order, "save")
		return &exec.CommandResult{}, nil
	}
	err := applyAndSave(context.Background(), func() error {
		order = append(order, "apply")
		// The lock is held while the update is applied.
		if len(saveLock) != 1 {
			t.Error("save lock not held during apply")
		}
		return nil
	}, run)
	if err != nil || len(order) != 2 || order[0] != "apply" || order[1] != "save" {
		t.Fatalf("err = %v, order = %v", err, order)
	}

	order = nil
	want := errors.New("patch failed")
	err = applyAndSave(context.Background(), func() error { return want }, run)
	if err != want || len(order) != 0 {
		t.Fatalf("err = %v, order = %v; want apply error and no save", err, order)
	}
	if len(saveLock) != 0 {
		t.Error("save lock leaked after apply failure")
	}
}
