package os

import (
	"archive/tar"
	"bufio"
	"context"
	"fmt"
	"io"
	goos "os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	log "github.com/golang/glog"
	gnoi_os_pb "github.com/openconfig/gnoi/os"
	"github.com/sonic-net/sonic-gnmi/pkg/exec"
)

const (
	installListTimeout    = 60 * time.Second
	installVersionTimeout = 60 * time.Second
	installImageTimeout   = 30 * time.Minute

	// A SONiC ONIE image is a shell script followed by a tar payload that
	// starts after the exit_marker line. The payload lists the platforms the
	// image supports in installer/platforms_asic.
	imagePayloadMarker = "exit_marker"
	imageHeaderMaxSize = 1 << 20
	imagePlatformsFile = "installer/platforms_asic"
	imagePlatformsMax  = 1 << 20

	// hostMount is where the gnmi container mounts the host's root file
	// system, with /tmp and /var/tmp writable.
	hostMount = "/mnt/host"

	systemdRunPath = "/usr/bin/systemd-run"
	installUnit    = "gnoi-os-install"
)

// installErrors maps sonic-installer install output to an InstallError.
var installErrors = []struct {
	output  string
	errType gnoi_os_pb.InstallError_Type
}{
	{"not a valid SONiC image file", gnoi_os_pb.InstallError_PARSE_FAIL},
	{"different platform ASIC type", gnoi_os_pb.InstallError_INCOMPATIBLE},
	{"different type than running image", gnoi_os_pb.InstallError_INCOMPATIBLE},
	{"Insufficient free disk space", gnoi_os_pb.InstallError_TOO_LARGE},
	{"Unable to verify archive checksum", gnoi_os_pb.InstallError_INTEGRITY_FAIL},
	{"Failed verify image signature", gnoi_os_pb.InstallError_INTEGRITY_FAIL},
}

// Installer installs the images OS.Install transfers, running sonic-installer
// on the host.
type Installer struct {
	run hostCommandRunner
	// hostPath returns the path the host sees for a path in this process.
	hostPath func(string) (string, error)
	// machineConf is the path of the host's machine.conf, which names the
	// platform.
	machineConf    string
	listTimeout    time.Duration
	versionTimeout time.Duration
	installTimeout time.Duration
}

// NewInstaller returns an Installer that runs host commands through nsenter.
func NewInstaller() *Installer {
	return &Installer{
		run:            exec.RunHostCommand,
		hostPath:       hostMountPath,
		machineConf:    "/proc/1/root/host/machine.conf",
		listTimeout:    installListTimeout,
		versionTimeout: installVersionTimeout,
		installTimeout: installImageTimeout,
	}
}

// hostMountPath returns the host path of a file under the host mount. The
// image installer locates its own payload through realpath, so the host has
// to see the image at a path of its own: /proc/<pid>/root/<path> resolves
// back to <path>, which does not exist on the host.
func hostMountPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rel, ok := strings.CutPrefix(abs, hostMount+"/")
	if !ok {
		return "", fmt.Errorf("%s is not under %s", abs, hostMount)
	}
	return "/" + rel, nil
}

// PrepareInstall answers the TransferRequest for version: Validated if it is
// already installed, else TransferReady.
func (i *Installer) PrepareInstall(ctx context.Context, version string) (*gnoi_os_pb.InstallResponse, error) {
	if !isPlainFileName(version) {
		return installError(gnoi_os_pb.InstallError_PARSE_FAIL, "TransferRequest version must be a plain file name"), nil
	}
	stdout, err := runSonicInstaller(ctx, i.listTimeout, i.run, "list")
	if err != nil {
		log.Errorf("PrepareInstall: listing the installed images failed: %v", err)
		return installCommandError(ctx, gnoi_os_pb.InstallError_UNSPECIFIED, listImagesFailedMessage)
	}
	if slices.Contains(parseAvailableVersions(stdout), version) {
		log.Infof("PrepareInstall: %s is already installed", version)
		return &gnoi_os_pb.InstallResponse{
			Response: &gnoi_os_pb.InstallResponse_Validated{Validated: &gnoi_os_pb.Validated{Version: version}},
		}, nil
	}
	return &gnoi_os_pb.InstallResponse{
		Response: &gnoi_os_pb.InstallResponse_TransferReady{TransferReady: &gnoi_os_pb.TransferReady{}},
	}, nil
}

// InstallImage installs the image transferred to imagePath for version, and
// answers Validated with the version the image holds.
func (i *Installer) InstallImage(ctx context.Context, version, imagePath string) (*gnoi_os_pb.InstallResponse, error) {
	hostPath, err := i.hostPath(imagePath)
	if err != nil {
		log.Errorf("InstallImage: no host path for %s: %v", imagePath, err)
		return installError(gnoi_os_pb.InstallError_UNSPECIFIED,
			"the transferred image is not visible to the host; --img_dir must be under "+hostMount), nil
	}

	stdout, err := runSonicInstaller(ctx, i.versionTimeout, i.run, "binary-version", hostPath)
	imageVersion := strings.TrimSpace(stdout)
	if err != nil || imageVersion == "" {
		log.Errorf("InstallImage: reading the version of %s failed: %v", hostPath, err)
		return installCommandError(ctx, gnoi_os_pb.InstallError_PARSE_FAIL,
			"unable to read the OS version from the transferred image; it is not a valid SONiC image")
	}
	if imageVersion != version {
		log.Warningf("InstallImage: image transferred as %s holds %s", version, imageVersion)
	}

	stdout, err = runSonicInstaller(ctx, i.listTimeout, i.run, "list")
	if err != nil {
		log.Errorf("InstallImage: listing the installed images failed: %v", err)
		return installCommandError(ctx, gnoi_os_pb.InstallError_UNSPECIFIED, listImagesFailedMessage)
	}
	if parseCurrentVersion(stdout) == imageVersion {
		return installError(gnoi_os_pb.InstallError_INSTALL_RUN_PACKAGE,
			fmt.Sprintf("image %s is the running OS version", imageVersion)), nil
	}

	if platform := i.platform(); platform != "" {
		platforms, err := readImagePlatforms(imagePath)
		if err != nil {
			log.Warningf("InstallImage: unable to read %s from %s: %v", imagePlatformsFile, imagePath, err)
		} else if platforms != nil && !slices.Contains(platforms, platform) {
			return installError(gnoi_os_pb.InstallError_INCOMPATIBLE,
				fmt.Sprintf("image %s does not support platform %s", imageVersion, platform)), nil
		}
	}

	log.Infof("InstallImage: installing %s (%s)", imageVersion, hostPath)
	// A canceled context would kill systemd-run but not the install service,
	// and an install stopped halfway is not safe anyway. The install runs to
	// the end, so the caller holds its Install lock until it has.
	installCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), i.installTimeout)
	defer cancel()
	result, err := i.run(installCtx, systemdRunPath, installArgs(hostPath, i.installTimeout),
		&exec.RunHostCommandOptions{Timeout: i.installTimeout})
	if err != nil || result == nil || result.Error != nil {
		var output string
		if result != nil {
			output = result.Stdout + "\n" + result.Stderr
			log.Errorf("InstallImage: sonic-installer install exited with %d: %s", result.ExitCode, strings.TrimSpace(output))
		} else {
			log.Errorf("InstallImage: sonic-installer install failed: %v", err)
		}
		errType, detail := gnoi_os_pb.InstallError_UNSPECIFIED, "sonic-installer install failed"
		for _, e := range installErrors {
			if strings.Contains(output, e.output) {
				errType, detail = e.errType, detail+": "+e.output
				break
			}
		}
		return installCommandError(ctx, errType, detail)
	}

	log.Infof("InstallImage: installed %s", imageVersion)
	return &gnoi_os_pb.InstallResponse{
		Response: &gnoi_os_pb.InstallResponse_Validated{Validated: &gnoi_os_pb.Validated{Version: imageVersion}},
	}, nil
}

// installArgs returns the systemd-run arguments that run sonic-installer
// install as a transient host service. Package migration loop-mounts the new
// image, which the gnmi container's device cgroup does not allow, and nsenter
// leaves its command in that cgroup. The fixed unit name keeps a second
// install from starting while one is still running.
func installArgs(hostPath string, timeout time.Duration) []string {
	return []string{
		"--wait", "--pipe", "--collect", "--quiet", "--unit", installUnit,
		"--property", fmt.Sprintf("RuntimeMaxSec=%d", int64(timeout/time.Second)),
		sonicInstallerPath, "install", "-y", hostPath,
	}
}

// platform returns the platform named in the host's machine.conf, or "" if it
// cannot be read.
func (i *Installer) platform() string {
	data, err := goos.ReadFile(i.machineConf)
	if err != nil {
		log.Warningf("InstallImage: unable to read the platform: %v", err)
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && (key == "onie_platform" || key == "aboot_platform") {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// readImagePlatforms returns the platforms an ONIE image lists in its
// payload, or nil if the image does not carry the list.
func readImagePlatforms(path string) ([]string, error) {
	f, err := goos.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	header := bufio.NewReader(io.LimitReader(f, imageHeaderMaxSize))
	var offset int64
	for {
		line, err := header.ReadString('\n')
		if err != nil {
			return nil, nil
		}
		offset += int64(len(line))
		if strings.TrimRight(line, "\n") == imagePayloadMarker {
			break
		}
	}
	// The tar reader skips file contents by seeking when it reads from the
	// file itself, instead of reading the whole image.
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimPrefix(hdr.Name, "./") == imagePlatformsFile {
			data, err := io.ReadAll(io.LimitReader(tr, imagePlatformsMax))
			if err != nil {
				return nil, err
			}
			return strings.Fields(string(data)), nil
		}
	}
}

func isPlainFileName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// installCommandError reports a failed step. A canceled or expired request
// is returned as such; any other failure is an InstallError.
func installCommandError(ctx context.Context, errType gnoi_os_pb.InstallError_Type, detail string) (*gnoi_os_pb.InstallResponse, error) {
	if err := requestError(ctx, "OS Install"); err != nil {
		return nil, err
	}
	return installError(errType, detail), nil
}

func installError(errType gnoi_os_pb.InstallError_Type, detail string) *gnoi_os_pb.InstallResponse {
	return &gnoi_os_pb.InstallResponse{
		Response: &gnoi_os_pb.InstallResponse_InstallError{
			InstallError: &gnoi_os_pb.InstallError{Type: errType, Detail: detail},
		},
	}
}
