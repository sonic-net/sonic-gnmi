package system

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sonic-net/sonic-gnmi/pkg/exec"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// runHostCommandStream is replaced in tests.
var runHostCommandStream = exec.RunHostCommandStream

// hostCommandOpts enters the host's cgroup namespace because "ip vrf exec"
// joins a VRF cgroup, which fails from the container's own cgroup namespace.
// The pid namespace is left out so that nsenter execs the command and
// cancelling the RPC kills it.
var hostCommandOpts = &exec.RunHostCommandOptions{
	Namespaces: []string{"mount", "uts", "ipc", "net", "cgroup"},
}

// maxErrorLines bounds the tool output kept for an error message. The reason
// for a failure comes first, and an endless ping to an unreachable host prints
// a line for every probe.
const maxErrorLines = 10

var (
	// Host names, IPv4 and IPv6 addresses (with an optional %zone).
	hostArgRe = regexp.MustCompile(`^[A-Za-z0-9_.:%-]+$`)
	// Linux interface names, which VRF devices are, are at most 15 bytes.
	vrfNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

	// Failures caused by the request: a destination that does not resolve or
	// does not match l3protocol, a source address or interface that is not on
	// the host, an option value the tool rejects, or a network instance that is
	// not a VRF ("ip vrf exec" prints "Invalid VRF name").
	requestErrorRe = regexp.MustCompile(`Name or service not known|No address associated with hostname|` +
		`Address family for hostname not supported|Cannot assign requested address|No such device|` +
		`^ping: unknown iface: |^ping: (bad|invalid) |^Cannot handle |^Invalid VRF name$`)
	// Failures caused by the host's network as it is: a missing route, or no
	// answer from the DNS server.
	unavailableErrorRe = regexp.MustCompile(`Network is unreachable|No route to host|Temporary failure in name resolution`)
)

// validateHostArg rejects anything that is not a plain host name or address,
// so that the value cannot be read as an option by ping or traceroute.
func validateHostArg(field, value string) error {
	if len(value) > 255 || !hostArgRe.MatchString(value) || strings.HasPrefix(value, "-") {
		return fmt.Errorf("invalid %s %q", field, value)
	}
	return nil
}

// hostVrf returns the Linux VRF for a gNOI network instance, or "" for the
// default instance.
func hostVrf(networkInstance string) (string, error) {
	switch networkInstance {
	case "", "default", "DEFAULT":
		return "", nil
	}
	if !vrfNameRe.MatchString(networkInstance) || strings.HasPrefix(networkInstance, "-") {
		return "", fmt.Errorf("invalid network_instance %q", networkInstance)
	}
	return networkInstance, nil
}

// inVrf returns the host command that runs name with args in vrf. Outside
// batch mode "ip vrf exec" execs the tool rather than forking it, so
// cancelling the RPC still kills the tool.
func inVrf(vrf, name string, args []string) (string, []string) {
	if vrf == "" {
		return name, args
	}
	return "ip", append([]string{"vrf", "exec", vrf, name}, args...)
}

// nsToSeconds formats a duration in nanoseconds as the seconds value that ping
// and traceroute take.
func nsToSeconds(ns int64) string {
	return strconv.FormatFloat(float64(ns)/1e9, 'f', -1, 64)
}

// msToNs converts a millisecond value printed by ping or traceroute.
func msToNs(ms string) (int64, bool) {
	v, err := strconv.ParseFloat(ms, 64)
	if err != nil {
		return 0, false
	}
	return int64(math.Round(v * 1e6)), true
}

// atoi32 parses a count printed by ping or traceroute. A value that does not
// fit the int32 response fields is not a number they print, so it is rejected.
func atoi32(s string) (int32, bool) {
	v, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return 0, false
	}
	return int32(v), true
}

// runError turns an error from running ping or traceroute (the client went
// away, a failed Send, or the command did not start) into a gRPC error.
func runError(tool string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Errorf(codes.Internal, "%s: %v", tool, err)
}

// commandError turns a failed ping or traceroute run into a gRPC error that
// carries the tool's own message. The code comes from the message: ping exits
// with 2 for any fatal error, whether or not the request caused it.
// Unavailable is checked first: traceroute adds "Cannot handle" to every host
// it could not resolve, including when the DNS servers did not answer.
func commandError(tool string, exitCode int, output []string) error {
	msg := strings.Join(output, "; ")
	if msg == "" {
		msg = fmt.Sprintf("exit code %d", exitCode)
	}
	if !strings.HasPrefix(msg, tool+": ") {
		msg = tool + ": " + msg
	}
	code := codes.Internal
	switch {
	case slices.ContainsFunc(output, unavailableErrorRe.MatchString):
		code = codes.Unavailable
	case slices.ContainsFunc(output, requestErrorRe.MatchString):
		code = codes.InvalidArgument
	}
	return status.Error(code, msg)
}
