package network

import (
	"fmt"
	"strconv"
	"strings"
)

// MockMode is what a network mock does with the app's traffic.
type MockMode string

const (
	// MockRecord lets the app reach its real backend and writes every
	// exchange to a HAR file.
	MockRecord MockMode = "record"
	// MockReplay answers the app from a HAR file and never goes to the
	// network: a request with no recording gets MockSpec.Unmatched.
	MockReplay MockMode = "replay"
)

// DefaultUnmatchedStatus is what a replay answers a request it has no
// recording for, unless the flow names another code.
const DefaultUnmatchedStatus = 404

// MockSpec is one mitmdump invocation for a network mock. It carries no
// behaviour: MockArgs turns it into mitmdump's arguments, and the caller
// starts the process.
type MockSpec struct {
	Mode MockMode
	// LocalPattern selects mitmproxy's local mode: its macOS network
	// extension intercepts every process whose executable path contains
	// it. mav passes the folder one simulator installs apps into, so only
	// that simulator's apps are captured. Empty means regular proxy mode
	// on ListenPort, which is what the integration test drives with a
	// plain HTTP client.
	LocalPattern string
	ListenPort   int
	// HARPath is where mitmdump writes the HAR: the recording in record
	// mode, what was served in replay mode.
	HARPath string
	// ReplayPath is the HAR a replay answers from.
	ReplayPath string
	// Unmatched is the status a replay answers an unrecorded request with;
	// zero means DefaultUnmatchedStatus.
	Unmatched int
	// MatchBody makes the request body part of what has to match.
	MatchBody bool
	// IgnoreParams are query parameters left out of the match, for values
	// that change on every request (timestamps, nonces).
	IgnoreParams []string
	// Hosts restricts the mock to matching hostnames (wildcard patterns like
	// "*.example.com"). Empty means all hosts are in scope.
	Hosts []string
	// IgnoreHosts excludes matching hostnames from the mock (wildcard patterns).
	// In record mode, ignored hosts still reach the backend but are omitted from
	// the saved HAR. In replay mode, ignored hosts are answered locally with
	// Unmatched without touching the network and do not count as unmatched.
	IgnoreHosts []string
	// AddonPath is mav's addon; EventsPath and ReadyPath are its options.
	AddonPath  string
	EventsPath string
	ReadyPath  string
}

// MockArgs builds mitmdump's arguments for spec.
//
// A replay is made hermetic by two settings: connection_strategy=lazy, so
// mitmproxy opens a connection to the server only when a request needs it
// (eager, the default, connects on every client connection, before the
// replay has answered anything), and upstream_cert=false, so it does not
// connect upstream to copy the server's certificate either. HTTP/3 is off
// in both modes: the app falls back to TCP, which is what mitmproxy reads.
func MockArgs(spec MockSpec) ([]string, error) {
	if spec.HARPath == "" {
		return nil, fmt.Errorf("network mock: HARPath required")
	}
	if spec.AddonPath == "" || spec.EventsPath == "" || spec.ReadyPath == "" {
		return nil, fmt.Errorf("network mock: AddonPath, EventsPath and ReadyPath required")
	}
	args := []string{}
	switch {
	case spec.LocalPattern != "":
		args = append(args, "--mode", "local:"+spec.LocalPattern)
	case spec.ListenPort > 0:
		args = append(args, "--listen-host", "127.0.0.1", "--listen-port", strconv.Itoa(spec.ListenPort))
	default:
		return nil, fmt.Errorf("network mock: LocalPattern or ListenPort required")
	}
	args = append(args,
		"-s", spec.AddonPath,
		"--set", "mav_mock_events="+spec.EventsPath,
		"--set", "mav_mock_ready="+spec.ReadyPath,
		"--set", "http3=false",
		"--set", "hardump="+spec.HARPath,
	)
	if len(spec.Hosts) > 0 {
		args = append(args, "--set", "mav_mock_hosts="+strings.Join(spec.Hosts, ","))
	}
	if len(spec.IgnoreHosts) > 0 {
		args = append(args, "--set", "mav_mock_ignore_hosts="+strings.Join(spec.IgnoreHosts, ","))
	}
	switch spec.Mode {
	case MockRecord:
		if spec.ReplayPath != "" || spec.MatchBody || len(spec.IgnoreParams) > 0 || spec.Unmatched != 0 {
			return nil, fmt.Errorf("network mock: replay options given to a recording")
		}
		return args, nil
	case MockReplay:
	default:
		return nil, fmt.Errorf("network mock: mode must be record or replay, got %q", spec.Mode)
	}
	if spec.ReplayPath == "" {
		return nil, fmt.Errorf("network mock: ReplayPath required to replay")
	}
	unmatched := spec.Unmatched
	if unmatched == 0 {
		unmatched = DefaultUnmatchedStatus
	}
	if !ValidStatus(unmatched) {
		return nil, fmt.Errorf("network mock: unmatched must be an HTTP status between 100 and 599, got %d", unmatched)
	}
	args = append(args,
		"--server-replay", spec.ReplayPath,
		"--set", "server_replay_extra="+strconv.Itoa(unmatched),
		"--set", "mav_mock_unmatched="+strconv.Itoa(unmatched),
		"--set", "server_replay_reuse=true",
		"--set", "server_replay_ignore_content="+strconv.FormatBool(!spec.MatchBody),
		"--set", "connection_strategy=lazy",
		"--set", "upstream_cert=false",
	)
	for _, param := range spec.IgnoreParams {
		if param = strings.TrimSpace(param); param != "" {
			args = append(args, "--set", "server_replay_ignore_params="+param)
		}
	}
	return args, nil
}

// ValidStatus reports whether code is an HTTP status a replay can answer.
func ValidStatus(code int) bool { return code >= 100 && code <= 599 }
