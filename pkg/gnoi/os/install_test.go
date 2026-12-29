package os

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	goos "os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	gnoi_os_pb "github.com/openconfig/gnoi/os"
	"github.com/sonic-net/sonic-gnmi/pkg/exec"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testPlatform = "x86_64-vendor_switch-r0"

// fakeHost answers sonic-installer like a host running SONiC-OS-20261012.01
// with SONiC-OS-20261201.02 also installed.
type fakeHost struct {
	imageVersion  string // printed by binary-version
	installOutput string // printed by a failing install
	failOn        string // subcommand that exits non-zero
	calls         [][]string
	timeouts      []time.Duration
	systemdRun    []string // systemd-run options of the last sonic-installer run through it
}

func (h *fakeHost) run(ctx context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
	if command == systemdRunPath {
		i := slices.Index(args, sonicInstallerPath)
		if i < 0 {
			return nil, errors.New("systemd-run without sonic-installer")
		}
		h.systemdRun = slices.Clone(args[:i])
		command, args = args[i], args[i+1:]
	}
	if command != sonicInstallerPath {
		return nil, errors.New("unexpected command " + command)
	}
	h.calls = append(h.calls, slices.Clone(args))
	h.timeouts = append(h.timeouts, opts.Timeout)
	if args[0] == h.failOn {
		return &exec.CommandResult{Stdout: h.installOutput, Stderr: "stderr-sentinel", ExitCode: 1, Error: errors.New("exit status 1")}, nil
	}
	switch args[0] {
	case "list":
		return &exec.CommandResult{Stdout: sonicInstallerList}, nil
	case "binary-version":
		return &exec.CommandResult{Stdout: h.imageVersion + "\n"}, nil
	}
	return &exec.CommandResult{}, nil
}

func (h *fakeHost) installer(t *testing.T) *Installer {
	t.Helper()
	machineConf := filepath.Join(t.TempDir(), "machine.conf")
	writeFile(t, machineConf, []byte("onie_arch=x86_64\nonie_platform="+testPlatform+"\n"))
	return &Installer{
		run:            h.run,
		hostPath:       func(path string) (string, error) { return "/host-view" + path, nil },
		machineConf:    machineConf,
		listTimeout:    time.Minute,
		versionTimeout: 2 * time.Minute,
		installTimeout: 3 * time.Minute,
	}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := goos.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
}

// onieImage returns an ONIE image whose payload holds files.
func onieImage(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var payload bytes.Buffer
	tw := tar.NewWriter(&payload)
	names := []string{"installer/install.sh", "installer/fs.zip"}
	for name := range files {
		names = append(names, name)
	}
	for _, name := range names {
		data := files[name]
		if data == "" {
			data = strings.Repeat("x", 4096)
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return append([]byte("#!/bin/sh\necho installing\nexit 0\nexit_marker\n"), payload.Bytes()...)
}

func stagedImage(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "SONiC-OS-20261201.03")
	writeFile(t, path, data)
	return path
}

func TestPrepareInstall(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    func(*gnoi_os_pb.InstallResponse) bool
		calls   int
	}{
		{name: "not installed", version: "SONiC-OS-20261201.03", calls: 1,
			want: func(r *gnoi_os_pb.InstallResponse) bool { return r.GetTransferReady() != nil }},
		{name: "installed", version: "SONiC-OS-20261201.02", calls: 1,
			want: func(r *gnoi_os_pb.InstallResponse) bool {
				return r.GetValidated().GetVersion() == "SONiC-OS-20261201.02"
			}},
	}
	for _, version := range []string{"../etc/passwd", "a/b", ".", "..", "a\x00b"} {
		tests = append(tests, struct {
			name    string
			version string
			want    func(*gnoi_os_pb.InstallResponse) bool
			calls   int
		}{name: "version " + version, version: version,
			want: func(r *gnoi_os_pb.InstallResponse) bool {
				return r.GetInstallError().GetType() == gnoi_os_pb.InstallError_PARSE_FAIL
			}})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &fakeHost{}
			resp, err := host.installer(t).PrepareInstall(context.Background(), tt.version)
			if err != nil {
				t.Fatalf("PrepareInstall() error = %v", err)
			}
			if !tt.want(resp) {
				t.Errorf("PrepareInstall() = %v", resp)
			}
			if len(host.calls) != tt.calls {
				t.Errorf("sonic-installer calls = %q, want %d", host.calls, tt.calls)
			}
		})
	}
}

func TestPrepareInstallListFails(t *testing.T) {
	host := &fakeHost{failOn: "list"}
	resp, err := host.installer(t).PrepareInstall(context.Background(), "SONiC-OS-20261201.03")
	if err != nil {
		t.Fatalf("PrepareInstall() error = %v", err)
	}
	if e := resp.GetInstallError(); e.GetType() != gnoi_os_pb.InstallError_UNSPECIFIED || e.GetDetail() != listImagesFailedMessage {
		t.Errorf("PrepareInstall() = %v, want UNSPECIFIED %q", resp, listImagesFailedMessage)
	}
}

func TestInstallImage(t *testing.T) {
	host := &fakeHost{imageVersion: "SONiC-OS-20261201.03"}
	path := stagedImage(t, onieImage(t, map[string]string{imagePlatformsFile: "x86_64-other-r0\n" + testPlatform + "\n"}))

	resp, err := host.installer(t).InstallImage(context.Background(), "SONiC-OS-20261201.03", path)
	if err != nil {
		t.Fatalf("InstallImage() error = %v", err)
	}
	if resp.GetValidated().GetVersion() != "SONiC-OS-20261201.03" {
		t.Fatalf("InstallImage() = %v, want Validated SONiC-OS-20261201.03", resp)
	}
	hostPath := "/host-view" + path
	wantCalls := [][]string{{"binary-version", hostPath}, {"list"}, {"install", "-y", hostPath}}
	if !slices.EqualFunc(host.calls, wantCalls, slices.Equal) {
		t.Errorf("sonic-installer calls = %q, want %q", host.calls, wantCalls)
	}
	if want := []time.Duration{2 * time.Minute, time.Minute, 3 * time.Minute}; !slices.Equal(host.timeouts, want) {
		t.Errorf("timeouts = %v, want %v", host.timeouts, want)
	}
	wantService := []string{"--wait", "--pipe", "--collect", "--quiet", "--unit", "gnoi-os-install", "--property", "RuntimeMaxSec=180"}
	if !slices.Equal(host.systemdRun, wantService) {
		t.Errorf("systemd-run options = %q, want %q", host.systemdRun, wantService)
	}
}

func TestInstallImageReportsImageVersion(t *testing.T) {
	host := &fakeHost{imageVersion: "SONiC-OS-20261201.04"}
	path := stagedImage(t, onieImage(t, nil))
	resp, err := host.installer(t).InstallImage(context.Background(), "SONiC-OS-20261201.03", path)
	if err != nil {
		t.Fatalf("InstallImage() error = %v", err)
	}
	if resp.GetValidated().GetVersion() != "SONiC-OS-20261201.04" {
		t.Errorf("InstallImage() = %v, want Validated with the version the image holds", resp)
	}
}

type rejectCase struct {
	name      string
	host      fakeHost
	platforms string // platforms_asic of the image, testPlatform if empty
	errType   gnoi_os_pb.InstallError_Type
	detail    string
	lastCall  string
}

func TestInstallImageRejects(t *testing.T) {
	tests := []rejectCase{
		{
			name:     "unreadable version",
			host:     fakeHost{failOn: "binary-version"},
			errType:  gnoi_os_pb.InstallError_PARSE_FAIL,
			detail:   "unable to read the OS version",
			lastCall: "binary-version",
		},
		{
			name:     "empty version",
			host:     fakeHost{imageVersion: " "},
			errType:  gnoi_os_pb.InstallError_PARSE_FAIL,
			detail:   "unable to read the OS version",
			lastCall: "binary-version",
		},
		{
			name:     "running image",
			host:     fakeHost{imageVersion: "SONiC-OS-20261012.01"},
			errType:  gnoi_os_pb.InstallError_INSTALL_RUN_PACKAGE,
			detail:   "image SONiC-OS-20261012.01 is the running OS version",
			lastCall: "list",
		},
		{
			name:     "list fails",
			host:     fakeHost{imageVersion: "SONiC-OS-20261201.03", failOn: "list"},
			errType:  gnoi_os_pb.InstallError_UNSPECIFIED,
			detail:   listImagesFailedMessage,
			lastCall: "list",
		},
		{
			name:      "other platform",
			host:      fakeHost{imageVersion: "SONiC-OS-20261201.03"},
			platforms: "x86_64-other-r0\nx86_64-vendor_switch-r1\n",
			errType:   gnoi_os_pb.InstallError_INCOMPATIBLE,
			detail:    "image SONiC-OS-20261201.03 does not support platform " + testPlatform,
			lastCall:  "list",
		},
	}
	for _, e := range installErrors {
		tests = append(tests, rejectCase{
			name:     "install says " + e.output,
			host:     fakeHost{imageVersion: "SONiC-OS-20261201.03", failOn: "install", installOutput: "Error: " + e.output + "!"},
			errType:  e.errType,
			detail:   "sonic-installer install failed: " + e.output,
			lastCall: "install",
		})
	}
	tests = append(tests, rejectCase{
		name:     "install fails otherwise",
		host:     fakeHost{imageVersion: "SONiC-OS-20261201.03", failOn: "install", installOutput: "stdout-sentinel"},
		errType:  gnoi_os_pb.InstallError_UNSPECIFIED,
		detail:   "sonic-installer install failed",
		lastCall: "install",
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			platforms := tt.platforms
			if platforms == "" {
				platforms = testPlatform
			}
			path := stagedImage(t, onieImage(t, map[string]string{imagePlatformsFile: platforms}))
			resp, err := tt.host.installer(t).InstallImage(context.Background(), "SONiC-OS-20261201.03", path)
			if err != nil {
				t.Fatalf("InstallImage() error = %v", err)
			}
			e := resp.GetInstallError()
			if e.GetType() != tt.errType || !strings.HasPrefix(e.GetDetail(), tt.detail) {
				t.Errorf("InstallImage() = %v, want %v %q", resp, tt.errType, tt.detail)
			}
			if strings.Contains(e.GetDetail(), "sentinel") {
				t.Errorf("InstallImage() detail %q contains command output", e.GetDetail())
			}
			if last := tt.host.calls[len(tt.host.calls)-1][0]; last != tt.lastCall {
				t.Errorf("last sonic-installer call = %q, want %q", last, tt.lastCall)
			}
		})
	}
}

func TestInstallImageSkipsUnknownPlatform(t *testing.T) {
	images := map[string][]byte{
		"no platform list":  onieImage(t, nil),
		"no payload marker": []byte("PK\x03\x04 an Aboot image"),
		"broken payload":    []byte("#!/bin/sh\nexit_marker\nnot a tar archive, long enough to fill a tar header block" + strings.Repeat(".", 512)),
	}
	for name, image := range images {
		t.Run(name, func(t *testing.T) {
			host := &fakeHost{imageVersion: "SONiC-OS-20261201.03"}
			resp, err := host.installer(t).InstallImage(context.Background(), "SONiC-OS-20261201.03", stagedImage(t, image))
			if err != nil || resp.GetValidated() == nil {
				t.Errorf("InstallImage() = %v, %v; want Validated", resp, err)
			}
		})
	}

	t.Run("no machine.conf", func(t *testing.T) {
		host := &fakeHost{imageVersion: "SONiC-OS-20261201.03"}
		installer := host.installer(t)
		installer.machineConf = filepath.Join(t.TempDir(), "missing")
		image := onieImage(t, map[string]string{imagePlatformsFile: "x86_64-other-r0\n"})
		resp, err := installer.InstallImage(context.Background(), "SONiC-OS-20261201.03", stagedImage(t, image))
		if err != nil || resp.GetValidated() == nil {
			t.Errorf("InstallImage() = %v, %v; want Validated", resp, err)
		}
	})
}

func TestInstallImageHostPathFails(t *testing.T) {
	host := &fakeHost{}
	installer := host.installer(t)
	installer.hostPath = func(string) (string, error) { return "", errors.New("no path") }
	resp, err := installer.InstallImage(context.Background(), "SONiC-OS-20261201.03", "image")
	if err != nil || resp.GetInstallError().GetType() != gnoi_os_pb.InstallError_UNSPECIFIED {
		t.Errorf("InstallImage() = %v, %v; want UNSPECIFIED InstallError", resp, err)
	}
	if len(host.calls) != 0 {
		t.Errorf("sonic-installer calls = %q, want none", host.calls)
	}
}

func TestInstallImageRequestCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	host := &fakeHost{imageVersion: "SONiC-OS-20261201.03"}
	installer := host.installer(t)
	installer.run = func(runCtx context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		cancel()
		return &exec.CommandResult{Error: runCtx.Err(), ExitCode: -1}, nil
	}
	resp, err := installer.InstallImage(ctx, "SONiC-OS-20261201.03", stagedImage(t, onieImage(t, nil)))
	if resp != nil || status.Code(err) != codes.Canceled {
		t.Errorf("InstallImage() = %v, %v; want Canceled", resp, err)
	}
}

func TestInstallImageOutlivesRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	host := &fakeHost{imageVersion: "SONiC-OS-20261201.03"}
	installer := host.installer(t)
	run := installer.run
	installed := false
	installer.run = func(runCtx context.Context, command string, args []string, opts *exec.RunHostCommandOptions) (*exec.CommandResult, error) {
		if command == systemdRunPath {
			installed = true
			cancel()
			if runCtx.Err() != nil {
				t.Errorf("install context = %v after the request was canceled, want live", runCtx.Err())
			}
			if deadline, ok := runCtx.Deadline(); !ok || time.Until(deadline) > installer.installTimeout {
				t.Errorf("install deadline = %v, %t; want within %v", deadline, ok, installer.installTimeout)
			}
		}
		return run(runCtx, command, args, opts)
	}
	resp, err := installer.InstallImage(ctx, "SONiC-OS-20261201.03", stagedImage(t, onieImage(t, nil)))
	if err != nil || resp.GetValidated() == nil {
		t.Errorf("InstallImage() = %v, %v; want Validated", resp, err)
	}
	if !installed {
		t.Error("InstallImage() did not run the install through systemd-run")
	}
}

func TestReadImagePlatforms(t *testing.T) {
	path := stagedImage(t, onieImage(t, map[string]string{"./" + imagePlatformsFile: " a-r0\nb-r0 \n"}))
	got, err := readImagePlatforms(path)
	if err != nil || !slices.Equal(got, []string{"a-r0", "b-r0"}) {
		t.Errorf("readImagePlatforms() = %q, %v; want [a-r0 b-r0]", got, err)
	}

	header := strings.Repeat("#\n", imageHeaderMaxSize/2) + "exit_marker\n"
	path = stagedImage(t, []byte(header))
	if got, err := readImagePlatforms(path); got != nil || err != nil {
		t.Errorf("readImagePlatforms() past the header limit = %q, %v; want nil, nil", got, err)
	}

	if _, err := readImagePlatforms(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("readImagePlatforms() of a missing file succeeded")
	}
}

func TestHostMountPath(t *testing.T) {
	for path, want := range map[string]string{
		"/mnt/host/var/tmp/SONiC-OS-1":    "/var/tmp/SONiC-OS-1",
		"/mnt/host/tmp/SONiC-OS-1":        "/tmp/SONiC-OS-1",
		"/mnt/host/var/../tmp/SONiC-OS-1": "/tmp/SONiC-OS-1",
	} {
		if got, err := hostMountPath(path); got != want || err != nil {
			t.Errorf("hostMountPath(%q) = %q, %v; want %q", path, got, err, want)
		}
	}
	for _, path := range []string{"/tmp/host_tmp/SONiC-OS-1", "/mnt/hostile/SONiC-OS-1", "/mnt/host", "/mnt/host/../etc/SONiC-OS-1"} {
		if got, err := hostMountPath(path); err == nil {
			t.Errorf("hostMountPath(%q) = %q; want an error", path, got)
		}
	}
}
