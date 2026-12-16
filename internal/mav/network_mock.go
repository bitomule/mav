package mav

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bitomule/mav/internal/mav/drivers"
	"github.com/bitomule/mav/internal/mav/drivers/network"
)

// A network mock records the app's traffic against its real backend once,
// and replays it afterwards with no backend at all (#150).
//
// The traffic reaches mitmproxy through its local mode: a macOS network
// extension that intercepts the processes whose executable path contains a
// pattern. mav passes the folder one simulator installs its apps into, so
// the mock sees that simulator's apps and nothing else -- not the same app
// on another simulator, not the simulator's system processes, not the Mac.
// The app does not change, and the pattern survives `open` reinstalling the
// app under a new container UUID.
//
// A replay is hermetic: a request with no recording gets `unmatched` (404
// by default) without touching the network, and a replay that opened a
// connection to any server fails the run, because that is a bug in mav or
// its configuration and must never pass in silence.
//
// mav's addon (network_mock_addon.py, embedded) writes one line per request
// to network-mock.jsonl; stopping the mock turns it into network-mock.json,
// which the run's result line and report.json read.

//go:embed network_mock_addon.py
var networkMockAddon []byte

// networkMockName is the helper's name in the run's background registry. It
// is not a name a flow's exec step can take, because the registry is only
// reached through this file for it.
const networkMockName = "network-mock"

const (
	networkMockReadyTimeout = 30 * time.Second
	networkMockStopGrace    = 5 * time.Second
	// networkMockListedUnmatched caps the unrecorded requests the summary
	// names; the counters still count all of them.
	networkMockListedUnmatched = 20
)

type networkMockOptions struct {
	Mode         network.MockMode
	Record       string
	Replay       string
	Unmatched    int
	Strict       bool
	MatchBody    bool
	IgnoreParams []string
	Hosts        []string
	IgnoreHosts  []string
}

// networkMockState is what a started mock leaves in the run directory, so a
// later command (`mav network stop`, `status`, the end of `mav run`) can find
// and finish it.
type networkMockState struct {
	Mode         string   `json:"mode"`
	Record       string   `json:"record,omitempty"`
	Replay       string   `json:"replay,omitempty"`
	Unmatched    int      `json:"unmatched,omitempty"`
	Strict       bool     `json:"strict,omitempty"`
	MatchBody    bool     `json:"match_body,omitempty"`
	IgnoreParams []string `json:"ignore_params,omitempty"`
	Hosts        []string `json:"hosts,omitempty"`
	IgnoreHosts  []string `json:"ignore_hosts,omitempty"`
	PID          int      `json:"pid"`
	UDID         string   `json:"udid"`
	Pattern      string   `json:"pattern"`
	HAR          string   `json:"har"`
	Events       string   `json:"events"`
	Log          string   `json:"log"`
	// Background marks a mock the run's helper registry owns (mav run);
	// otherwise it was started detached by `mav network mock`.
	Background bool   `json:"background,omitempty"`
	Stopped    bool   `json:"stopped,omitempty"`
	StartedAt  string `json:"started_at"`
}

// networkMockSummary is network-mock.json, and the network_mock section of
// report.json.
type networkMockSummary struct {
	Mode      string `json:"mode"`
	Replay    string `json:"replay,omitempty"`
	Recording string `json:"recording,omitempty"`
	// RecordingSaved is set when the recording replaced the file the flow
	// named; otherwise RecordingNote says why it stayed in the run.
	RecordingSaved    bool     `json:"recording_saved,omitempty"`
	RecordingDropped  int      `json:"recording_dropped,omitempty"`
	RecordingNote     string   `json:"recording_note,omitempty"`
	Requests          int      `json:"requests"`
	Recorded          int      `json:"recorded"`
	Replayed          int      `json:"replayed"`
	Unmatched         int      `json:"unmatched"`
	Ignored           int      `json:"ignored,omitempty"`
	ReachedServer     int      `json:"reached_server"`
	ServerConnects    int      `json:"server_connects"`
	Strict            bool     `json:"strict,omitempty"`
	UnmatchedStatus   int      `json:"unmatched_status,omitempty"`
	UnmatchedRequests []string `json:"unmatched_requests,omitempty"`
	HAR               string   `json:"har,omitempty"`
	Events            string   `json:"events"`
}

func networkMockStatePath(run RunState) string {
	return filepath.Join(run.Dir, "network-mock-state.json")
}

func networkMockSummaryPath(run RunState) string {
	return filepath.Join(run.Dir, "network-mock.json")
}

func loadNetworkMockState(run RunState) (networkMockState, bool) {
	data, err := os.ReadFile(networkMockStatePath(run))
	if err != nil {
		return networkMockState{}, false
	}
	var state networkMockState
	if json.Unmarshal(data, &state) != nil {
		return networkMockState{}, false
	}
	return state, true
}

func saveNetworkMockState(run RunState, state networkMockState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(networkMockStatePath(run), data, 0o644)
}

func networkMockActive(run RunState) bool {
	state, ok := loadNetworkMockState(run)
	return ok && !state.Stopped
}

func loadNetworkMockSummary(run RunState) (networkMockSummary, bool) {
	data, err := os.ReadFile(networkMockSummaryPath(run))
	if err != nil {
		return networkMockSummary{}, false
	}
	var summary networkMockSummary
	if json.Unmarshal(data, &summary) != nil {
		return networkMockSummary{}, false
	}
	return summary, true
}

// mockErr is a failure with the fields that explain it, in the shape flow
// steps return: the error's text is the code.
func mockErr(fields map[string]string, code string) (map[string]string, error) {
	if fields == nil {
		fields = map[string]string{}
	}
	return fields, errors.New(code)
}

// parseRecordMocksFlag extracts the --record-mocks override from `mav run`
// arguments, falling back to MAV_RECORD_MOCKS. Valid normalized values are
// "", "all", "missing", and "none".
func parseRecordMocksFlag(args []string) (string, error) {
	found := false
	raw := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--record-mocks":
			found = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				raw = args[i]
			} else {
				raw = "all"
			}
		case strings.HasPrefix(arg, "--record-mocks="):
			found = true
			raw = strings.TrimPrefix(arg, "--record-mocks=")
		}
	}
	if !found {
		raw = strings.TrimSpace(os.Getenv("MAV_RECORD_MOCKS"))
		if raw == "" {
			return "", nil
		}
	}
	return normalizeRecordMocksMode(raw)
}

func normalizeRecordMocksMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "all", "true", "1", "yes":
		return "all", nil
	case "missing":
		return "missing", nil
	case "none", "false", "0", "no":
		return "none", nil
	default:
		return "", fmt.Errorf("invalid record-mocks mode %q (expected all, missing, or none)", raw)
	}
}

func networkMockFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func splitCSVPatterns(raw string, lowercase bool) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if lowercase {
			item = strings.ToLower(item)
		}
		out = append(out, item)
	}
	return out
}

// matchGlob reports whether s matches pattern with '*' and '?' wildcards
// (matching Python's fnmatch.fnmatchcase for host patterns).
func matchGlob(s, pattern string) bool {
	si, pi := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		switch {
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == s[si]):
			si++
			pi++
		case pi < len(pattern) && pattern[pi] == '*':
			starIdx = pi
			matchIdx = si
			pi++
		case starIdx != -1:
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

func isHostIgnored(host string, hosts, ignoreHosts []string) bool {
	if len(hosts) == 0 && len(ignoreHosts) == 0 {
		return false
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if len(hosts) > 0 {
		matched := false
		for _, pat := range hosts {
			if matchGlob(host, strings.ToLower(strings.TrimSpace(pat))) {
				matched = true
				break
			}
		}
		if !matched {
			return true
		}
	}
	for _, pat := range ignoreHosts {
		if matchGlob(host, strings.ToLower(strings.TrimSpace(pat))) {
			return true
		}
	}
	return false
}

func extractHARHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// parseNetworkMockParams reads a step's params (the CLI's flags are turned
// into the same keys) into options, refusing the combinations lint refuses.
func parseNetworkMockParams(params map[string]string) (networkMockOptions, map[string]string, error) {
	return parseNetworkMockParamsWithOverride(params, "")
}

func parseNetworkMockParamsWithOverride(params map[string]string, recordOverride string) (networkMockOptions, map[string]string, error) {
	opts := networkMockOptions{}
	file := strings.TrimSpace(params["file"])
	record := strings.TrimSpace(params["record"])
	replay := strings.TrimSpace(params["replay"])
	snapshotForm := file != ""
	overridden := recordOverride != ""

	if snapshotForm {
		if replay != "" {
			f, err := mockErr(map[string]string{"next": "use file: FILE (with optional record: true|false|missing) or replay: FILE, not both"}, "network_mock_mode_conflict")
			return opts, f, err
		}
		recMode := strings.ToLower(record)
		switch recMode {
		case "", "false", "true", "missing":
		default:
			f, err := mockErr(map[string]string{"record": record, "next": "with file:, record must be true, false, or missing"}, "network_mock_record_mode_invalid")
			return opts, f, err
		}
		effectiveRecord := false
		switch recordOverride {
		case "all":
			effectiveRecord = true
		case "missing":
			effectiveRecord = !networkMockFileExists(file)
		case "none":
			effectiveRecord = false
		default:
			switch recMode {
			case "true":
				effectiveRecord = true
			case "missing":
				effectiveRecord = !networkMockFileExists(file)
			default:
				effectiveRecord = false
			}
		}
		if effectiveRecord {
			opts.Mode = network.MockRecord
			opts.Record = file
		} else {
			opts.Mode = network.MockReplay
			opts.Replay = file
		}
	} else {
		switch {
		case record != "" && replay != "":
			f, err := mockErr(map[string]string{"next": "a mock either records or replays: give record: FILE or replay: FILE, not both"}, "network_mock_mode_conflict")
			return opts, f, err
		case record != "":
			opts.Mode = network.MockRecord
			opts.Record = record
		case replay != "":
			opts.Mode = network.MockReplay
			opts.Replay = replay
		default:
			f, err := mockErr(map[string]string{"next": "give file: FILE (with optional record: true|false|missing), record: FILE, or replay: FILE"}, "network_mock_mode_missing")
			return opts, f, err
		}
		if overridden {
			target := opts.Record
			if target == "" {
				target = opts.Replay
			}
			switch recordOverride {
			case "all":
				opts.Mode = network.MockRecord
				opts.Record, opts.Replay = target, ""
			case "missing":
				if !networkMockFileExists(target) {
					opts.Mode = network.MockRecord
					opts.Record, opts.Replay = target, ""
				} else {
					opts.Mode = network.MockReplay
					opts.Replay, opts.Record = target, ""
				}
			case "none":
				opts.Mode = network.MockReplay
				opts.Replay, opts.Record = target, ""
			}
		}
	}

	opts.Strict = flowBoolParam(params, "strict")
	opts.MatchBody = flowBoolParam(params, "matchBody")
	opts.IgnoreParams = splitCSVPatterns(params["ignoreParams"], false)
	opts.Hosts = splitCSVPatterns(params["hosts"], true)
	opts.IgnoreHosts = splitCSVPatterns(params["ignoreHosts"], true)
	if raw := strings.TrimSpace(params["unmatched"]); raw != "" {
		code, err := strconv.Atoi(raw)
		if err != nil || !network.ValidStatus(code) {
			f, e := mockErr(map[string]string{"unmatched": raw, "next": "unmatched is the HTTP status (100-599) a replay answers an unrecorded request with"}, "network_mock_unmatched_invalid")
			return opts, f, e
		}
		opts.Unmatched = code
	}
	if opts.Mode == network.MockRecord && !snapshotForm && !overridden {
		for _, key := range []string{"strict", "matchBody", "ignoreParams", "unmatched"} {
			if params[key] != "" {
				f, err := mockErr(map[string]string{"option": key, "next": key + " only applies to replay"}, "network_mock_option_requires_replay")
				return opts, f, err
			}
		}
	}
	if opts.Mode == network.MockReplay {
		if !networkMockFileExists(opts.Replay) {
			next := "record it first with record: " + opts.Replay
			if snapshotForm {
				next = "record it first with --record-mocks (or record: true / record: missing)"
			}
			f, e := mockErr(map[string]string{"replay": opts.Replay, "next": next}, "network_mock_replay_missing")
			return opts, f, e
		}
	}
	if opts.Unmatched == 0 && opts.Mode == network.MockReplay {
		opts.Unmatched = network.DefaultUnmatchedStatus
	}
	return opts, nil, nil
}

// networkMockCLIParams turns `mav network mock` flags into step params.
func networkMockCLIParams(args []string) map[string]string {
	params := map[string]string{}
	for flag, key := range map[string]string{
		"--file":          "file",
		"--record":        "record",
		"--replay":        "replay",
		"--unmatched":     "unmatched",
		"--ignore-params": "ignoreParams",
		"--hosts":         "hosts",
		"--ignore-hosts":  "ignoreHosts",
	} {
		if value := flagValue(args, flag); value != "" {
			params[key] = value
		}
	}
	if params["file"] != "" && params["record"] == "" && hasFlag(args, "--record") {
		params["record"] = "true"
	}
	if hasFlag(args, "--strict") {
		params["strict"] = "true"
	}
	if hasFlag(args, "--match-body") {
		params["matchBody"] = "true"
	}
	return params
}

// simulatorAppsDir is where a simulator installs its apps, one folder per
// install under a UUID that changes on every install. Its path is what local
// mode matches, so it has to be exactly the one the app's executable runs
// from.
func simulatorAppsDir(udid string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices", udid, "data", "Containers", "Bundle", "Application") + "/", nil
}

func mitmproxyCACert() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".mitmproxy", "mitmproxy-ca-cert.pem")
}

// startNetworkMock runs `network.mock` and `mav network mock`.
func (c CLI) startNetworkMock(ctx context.Context, run RunState, params map[string]string) (map[string]string, error) {
	opts, fields, err := parseNetworkMockParamsWithOverride(params, c.recordMocks)
	if err != nil {
		return fields, err
	}
	if state, ok := loadNetworkMockState(run); ok && !state.Stopped {
		return mockErr(map[string]string{"pid": strconv.Itoa(state.PID), "mode": state.Mode, "next": "a run has one mock; stop it first with network.mock.stop"}, "network_mock_already_running")
	}
	if pid := findRunningNetworkPID(run); pid > 0 {
		return mockErr(map[string]string{"pid": strconv.Itoa(pid), "next": "network.start captures through the real backend and a mock replaces it; use one or the other in a run"}, "network_mock_conflicts_capture")
	}
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return mockErr(map[string]string{"error": err.Error()}, "config_invalid")
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return mockErr(map[string]string{"error": err.Error()}, "network_mock_target_failed")
	}
	if kind := targetKind(cfg); kind != drivers.KindSim {
		return mockErr(map[string]string{
			"platform": targetKindLabel(kind),
			"next":     "a network mock needs a simulator: mav intercepts the apps a simulator installs, which a device or a Mac app is not",
		}, "network_mock_unsupported")
	}
	if cfg.SimulatorUDID == "" {
		return mockErr(map[string]string{"next": "select a simulator with mav sim select"}, "network_mock_target_failed")
	}
	mitmdump, err := exec.LookPath("mitmdump")
	if err != nil {
		return mockErr(map[string]string{"next": "mav setup --install mitmproxy"}, "network_mock_mitmdump_missing")
	}
	if err := c.ensureOpenSimulatorBooted(ctx, cfg, run); err != nil {
		return mockErr(map[string]string{"udid": cfg.SimulatorUDID, "error": err.Error()}, "network_mock_boot_failed")
	}
	pattern, err := simulatorAppsDir(cfg.SimulatorUDID)
	if err != nil {
		return mockErr(map[string]string{"error": err.Error()}, "network_mock_start_failed")
	}
	spec := network.MockSpec{
		Mode:         opts.Mode,
		LocalPattern: pattern,
		Hosts:        opts.Hosts,
		IgnoreHosts:  opts.IgnoreHosts,
	}
	if opts.Mode == network.MockReplay {
		spec.ReplayPath = opts.Replay
		spec.Unmatched = opts.Unmatched
		spec.MatchBody = opts.MatchBody
		spec.IgnoreParams = opts.IgnoreParams
	}
	state := networkMockState{
		Mode: string(opts.Mode), Record: opts.Record, Replay: opts.Replay,
		Unmatched: opts.Unmatched, Strict: opts.Strict, MatchBody: opts.MatchBody,
		IgnoreParams: opts.IgnoreParams, Hosts: opts.Hosts, IgnoreHosts: opts.IgnoreHosts,
		UDID: cfg.SimulatorUDID, Pattern: pattern,
	}
	proc, err := c.launchNetworkMock(ctx, run, mitmdump, spec, &state)
	if err != nil {
		return proc, err
	}
	// mitmproxy creates its CA the first time it starts, so the simulator
	// can only be told to trust it once mitmdump is up.
	cert := mitmproxyCACert()
	trust := c.Runner.Run(ctx, "xcrun", "simctl", "keychain", cfg.SimulatorUDID, "add-root-cert", cert)
	appendCommand(run, "xcrun simctl keychain "+cfg.SimulatorUDID+" add-root-cert "+cert, trust)
	if trust.Err != nil {
		c.terminateNetworkMock(state)
		return mockErr(map[string]string{"udid": cfg.SimulatorUDID, "cert": cert, "error": firstLine(trust.Stderr)}, "network_mock_cert_failed")
	}
	appendProcess(run, "network", state.PID, fmt.Sprintf("mitmproxy-mock --mode %s --hardump %s", state.Mode, state.HAR))
	if !state.Background {
		// See networkStart: a mock started outside mav run still needs the
		// lease watchdog that reaps the run's processes when nobody renews.
		c.ensureRunWorker(run)
	}
	state.StartedAt = time.Now().Format(time.RFC3339)
	if err := saveNetworkMockState(run, state); err != nil {
		c.terminateNetworkMock(state)
		removeProcess(run, state.PID)
		return mockErr(map[string]string{"error": err.Error()}, "network_mock_start_failed")
	}
	appendCommand(run, "mav network mock --"+state.Mode+" "+opts.Record+opts.Replay, CommandResult{})
	out := map[string]string{
		"mode":   state.Mode,
		"pid":    strconv.Itoa(state.PID),
		"har":    state.HAR,
		"events": state.Events,
		"udid":   state.UDID,
		"run":    run.ID,
	}
	if opts.Record != "" {
		out["record"] = opts.Record
	} else {
		out["replay"] = opts.Replay
		out["unmatched"] = strconv.Itoa(opts.Unmatched)
		if opts.Strict {
			out["strict"] = "true"
		}
	}
	return out, nil
}

// launchNetworkMock writes the addon, starts mitmdump and waits until it
// listens. Inside mav run the run's helper registry owns it, so it stops on
// every way out of the run; from the CLI it is started detached, like
// network.start, and `mav network stop` ends it.
func (c CLI) launchNetworkMock(ctx context.Context, run RunState, mitmdump string, spec network.MockSpec, state *networkMockState) (map[string]string, error) {
	spec.AddonPath = filepath.Join(run.Dir, "network-mock-addon.py")
	spec.EventsPath = filepath.Join(run.Dir, "network-mock.jsonl")
	spec.ReadyPath = filepath.Join(run.Dir, "network-mock.ready")
	if spec.Mode == network.MockRecord {
		spec.HARPath = filepath.Join(run.Dir, "network-mock-record.har")
	} else {
		// What a replay served goes where a capture would have written, so
		// the report's network section shows it unchanged.
		spec.HARPath = filepath.Join(run.Dir, "network.har")
	}
	for _, path := range []string{spec.EventsPath, spec.ReadyPath, spec.HARPath} {
		_ = os.Remove(path)
	}
	if err := os.WriteFile(spec.AddonPath, networkMockAddon, 0o644); err != nil {
		return mockErr(map[string]string{"error": err.Error()}, "network_mock_start_failed")
	}
	args, err := network.MockArgs(spec)
	if err != nil {
		return mockErr(map[string]string{"error": err.Error()}, "network_mock_start_failed")
	}
	state.HAR, state.Events = spec.HARPath, spec.EventsPath
	state.Log = filepath.Join(run.Dir, "network-mock.log")
	if c.background != nil {
		quoted := []string{"exec", shellQuote(mitmdump)}
		for _, arg := range args {
			quoted = append(quoted, shellQuote(arg))
		}
		proc, err := c.background.Start(ctx, backgroundSpec{
			Name:         networkMockName,
			Command:      strings.Join(quoted, " "),
			Dir:          run.Dir,
			Env:          os.Environ(),
			StdoutPath:   state.Log,
			StderrPath:   filepath.Join(run.Dir, "network-mock.err"),
			ReadyFile:    spec.ReadyPath,
			ReadyTimeout: networkMockReadyTimeout,
		})
		if err != nil {
			fields := map[string]string{}
			var failure *backgroundError
			if errors.As(err, &failure) {
				for k, v := range failure.fields {
					fields[k] = v
				}
			}
			return networkMockStartFailure(fields, state.Log, filepath.Join(run.Dir, "network-mock.err"))
		}
		state.PID, state.Background = proc.pgid, true
		return nil, nil
	}
	pid, err := c.Runner.Start(ctx, state.Log, mitmdump, args...)
	if err != nil {
		return mockErr(map[string]string{"error": err.Error()}, "network_mock_start_failed")
	}
	state.PID = pid
	deadline := time.Now().Add(networkMockReadyTimeout)
	for !fileExists(spec.ReadyPath) {
		if !pidAlive(pid) {
			return networkMockStartFailure(map[string]string{"pid": strconv.Itoa(pid)}, state.Log)
		}
		if time.Now().After(deadline) {
			c.terminateNetworkMock(*state)
			return networkMockStartFailure(map[string]string{"pid": strconv.Itoa(pid), "timeout": networkMockReadyTimeout.String()}, state.Log)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil, nil
}

// networkMockStartFailure names why mitmdump did not come up. The common
// one on a new Mac is the network extension local mode needs, which macOS
// asks the user to approve once.
func networkMockStartFailure(fields map[string]string, logs ...string) (map[string]string, error) {
	text := ""
	for _, path := range logs {
		if data, err := os.ReadFile(path); err == nil {
			text += string(data)
		}
	}
	fields["log"] = logs[0]
	if line := lastNonEmptyLine(text); line != "" {
		fields["detail"] = line
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "system extension") || strings.Contains(lower, "redirector") {
		fields["next"] = "approve mitmproxy's network extension once in System Settings > General > Login Items & Extensions > Network Extensions (Mitmproxy Redirector); if it is already approved, run again: it can refuse for a moment right after another mock stops"
		return mockErr(fields, "network_mock_redirector_unavailable")
	}
	fields["next"] = "read the mock's log in the run directory"
	return mockErr(fields, "network_mock_start_failed")
}

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// terminateNetworkMock stops mitmdump: SIGTERM, so it writes the HAR it
// holds, then SIGKILL if it is still there after the grace period. A mock
// the run's registry owns is stopped through the registry, which also
// retires its watchdog.
func (c CLI) terminateNetworkMock(state networkMockState) {
	if state.Background && c.background != nil {
		if _, err := c.background.Stop(networkMockName, networkMockStopGrace); err == nil {
			return
		}
	}
	if state.PID <= 0 || !pidAlive(state.PID) {
		return
	}
	_ = syscall.Kill(state.PID, syscall.SIGTERM)
	deadline := time.Now().Add(networkMockStopGrace)
	for pidAlive(state.PID) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(state.PID, syscall.SIGKILL)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stopNetworkMock stops the run's mock and writes its summary. passed says
// whether the run got this far without failing: only then does a recording
// replace the file the flow named, so a failed run never overwrites a good
// recording.
func (c CLI) stopNetworkMock(run RunState, passed bool) (map[string]string, error) {
	state, ok := loadNetworkMockState(run)
	if !ok || state.Stopped {
		return mockErr(map[string]string{"next": "start one with network.mock"}, "network_mock_not_running")
	}
	c.terminateNetworkMock(state)
	removeProcess(run, state.PID)
	state.Stopped = true
	_ = saveNetworkMockState(run, state)
	appendCommand(run, "mav network mock stop", CommandResult{})

	summary := summarizeNetworkMockEvents(state.Events)
	summary.Mode, summary.Events = state.Mode, state.Events
	summary.HAR = state.HAR
	if state.Mode == string(network.MockReplay) {
		summary.Replay = state.Replay
		summary.Strict = state.Strict
		summary.UnmatchedStatus = state.Unmatched
	} else {
		saveNetworkMockRecording(state, passed, &summary)
	}
	data, _ := json.MarshalIndent(summary, "", "  ")
	_ = os.WriteFile(networkMockSummaryPath(run), data, 0o644)

	fields := networkMockResultFields(summary)
	fields["summary"] = networkMockSummaryPath(run)
	if state.Mode == string(network.MockReplay) {
		if summary.ReachedServer > 0 || summary.ServerConnects > 0 {
			fields["reached_server"] = strconv.Itoa(summary.ReachedServer)
			fields["server_connects"] = strconv.Itoa(summary.ServerConnects)
			fields["next"] = "a replay opened a connection to a real server; this is a bug in mav or its mitmproxy settings, report it with " + state.Events
			return mockErr(fields, "network_mock_not_hermetic")
		}
		if state.Strict && summary.Unmatched > 0 {
			listed := summary.UnmatchedRequests
			if len(listed) > 5 {
				listed = listed[:5]
			}
			fields["requests"] = strings.Join(listed, "; ")
			fields["next"] = "record the flow again so the recording has these requests, add the changing query parameters to ignoreParams, or drop strict"
			return mockErr(fields, "network_mock_unmatched")
		}
	}
	return fields, nil
}

// saveNetworkMockRecording moves a recording to the file the flow named,
// when the run passed and something was recorded. Cancelled requests whose
// HAR entry has status 0 are dropped before saving (#183).
func saveNetworkMockRecording(state networkMockState, passed bool, summary *networkMockSummary) {
	summary.Recording = state.HAR
	info, err := os.Stat(state.HAR)
	if err != nil || info.Size() == 0 {
		summary.RecordingNote = "mitmdump wrote no recording; " + state.Record + " was not changed"
		return
	}
	kept, droppedIncomplete, droppedIgnored, filterErr := filterRecordedHAREntries(state.HAR, state.Hosts, state.IgnoreHosts)
	if filterErr == nil && droppedIncomplete > 0 {
		summary.RecordingDropped = droppedIncomplete
	}
	switch {
	case filterErr == nil && (droppedIncomplete > 0 || droppedIgnored > 0) && kept == 0:
		if droppedIgnored > 0 && droppedIncomplete == 0 {
			summary.RecordingNote = "nothing matched the host filter; " + state.Record + " was not changed"
		} else {
			summary.RecordingNote = "nothing completed (cancelled requests had no response); " + state.Record + " was not changed"
		}
		return
	case summary.Recorded == 0:
		summary.RecordingNote = "nothing was recorded; " + state.Record + " was not changed"
		return
	case !passed:
		summary.RecordingNote = "the run failed, so the recording stays in the run directory and " + state.Record + " was not changed"
		return
	}
	if err := os.MkdirAll(filepath.Dir(state.Record), 0o755); err == nil {
		if err := moveFile(state.HAR, state.Record); err == nil {
			summary.Recording, summary.RecordingSaved = state.Record, true
			return
		} else {
			summary.RecordingNote = "could not save the recording to " + state.Record + ": " + err.Error()
			return
		}
	}
	summary.RecordingNote = "could not create the folder of " + state.Record
}

// dropIncompleteHAREntries removes HAR entries whose response status is 0 --
// requests cancelled before receiving a response, which mitmproxy's hardump
// writes and --server-replay would otherwise replay as status 0.
func dropIncompleteHAREntries(path string) (int, int, error) {
	kept, dropped, _, err := filterRecordedHAREntries(path, nil, nil)
	return kept, dropped, err
}

// filterRecordedHAREntries drops cancelled entries (status <= 0) and entries
// excluded by hosts/ignoreHosts before saving a recorded HAR.
func filterRecordedHAREntries(path string, hosts, ignoreHosts []string) (int, int, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, 0, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return 0, 0, 0, err
	}
	rawLog, ok := root["log"]
	if !ok {
		return 0, 0, 0, nil
	}
	var logObj map[string]json.RawMessage
	if err := json.Unmarshal(rawLog, &logObj); err != nil {
		return 0, 0, 0, err
	}
	rawEntries, ok := logObj["entries"]
	if !ok {
		return 0, 0, 0, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(rawEntries, &entries); err != nil {
		return 0, 0, 0, err
	}
	kept := make([]json.RawMessage, 0, len(entries))
	droppedIncomplete, droppedIgnored := 0, 0
	for _, raw := range entries {
		var probe struct {
			Request struct {
				URL string `json:"url"`
			} `json:"request"`
			Response struct {
				Status int `json:"status"`
			} `json:"response"`
		}
		if err := json.Unmarshal(raw, &probe); err == nil {
			if probe.Response.Status <= 0 {
				droppedIncomplete++
				continue
			}
			if (len(hosts) > 0 || len(ignoreHosts) > 0) && isHostIgnored(extractHARHost(probe.Request.URL), hosts, ignoreHosts) {
				droppedIgnored++
				continue
			}
		}
		kept = append(kept, raw)
	}
	if droppedIncomplete == 0 && droppedIgnored == 0 {
		return len(kept), 0, 0, nil
	}
	encodedEntries, err := json.Marshal(kept)
	if err != nil {
		return len(kept), droppedIncomplete, droppedIgnored, err
	}
	logObj["entries"] = encodedEntries
	encodedLog, err := json.Marshal(logObj)
	if err != nil {
		return len(kept), droppedIncomplete, droppedIgnored, err
	}
	root["log"] = encodedLog
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return len(kept), droppedIncomplete, droppedIgnored, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return len(kept), droppedIncomplete, droppedIgnored, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return len(kept), droppedIncomplete, droppedIgnored, err
	}
	return len(kept), droppedIncomplete, droppedIgnored, nil
}

func moveFile(from, to string) error {
	if err := os.Rename(from, to); err == nil {
		return nil
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := to + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, to); err != nil {
		return err
	}
	return os.Remove(from)
}

// summarizeNetworkMockEvents counts what the addon wrote.
func summarizeNetworkMockEvents(path string) networkMockSummary {
	summary := networkMockSummary{}
	file, err := os.Open(path)
	if err != nil {
		return summary
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var event struct {
			Event         string `json:"event"`
			Address       string `json:"address"`
			Type          string `json:"type"`
			Method        string `json:"method"`
			URL           string `json:"url"`
			Status        *int   `json:"status"`
			ReachedServer bool   `json:"reached_server"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		switch event.Event {
		case "server_connect":
			if !isDNSServerAddress(event.Address) {
				summary.ServerConnects++
			}
			continue
		case "request":
		default:
			continue
		}
		summary.Requests++
		if event.ReachedServer {
			summary.ReachedServer++
		}
		switch event.Type {
		case "recorded":
			if event.Status == nil || *event.Status > 0 {
				summary.Recorded++
			}
		case "replayed":
			summary.Replayed++
		case "unmatched":
			summary.Unmatched++
			if len(summary.UnmatchedRequests) < networkMockListedUnmatched {
				summary.UnmatchedRequests = append(summary.UnmatchedRequests, event.Method+" "+event.URL)
			}
		case "ignored":
			summary.Ignored++
		}
	}
	return summary
}

func isDNSServerAddress(address string) bool {
	_, port, err := net.SplitHostPort(address)
	return err == nil && port == "53"
}

// networkMockResultFields are the counters the result line of mav run and
// of `mav network stop` print.
func networkMockResultFields(summary networkMockSummary) map[string]string {
	fields := map[string]string{"mock_mode": summary.Mode}
	if summary.Ignored > 0 {
		fields["mock_ignored"] = strconv.Itoa(summary.Ignored)
	}
	if summary.Mode == string(network.MockRecord) {
		fields["mock_recorded"] = strconv.Itoa(summary.Recorded)
		if summary.RecordingDropped > 0 {
			fields["mock_recording_dropped"] = strconv.Itoa(summary.RecordingDropped)
		}
		if summary.Recording != "" {
			fields["mock_recording"] = summary.Recording
		}
		if summary.RecordingNote != "" {
			fields["mock_recording_note"] = summary.RecordingNote
		}
		return fields
	}
	fields["mock_replayed"] = strconv.Itoa(summary.Replayed)
	fields["mock_unmatched"] = strconv.Itoa(summary.Unmatched)
	return fields
}

// networkMockReportIssues is what report.json warns about a mock: requests a
// replay had no recording for, a replay that reached a server, and a
// recording that did not replace the file the flow named.
func networkMockReportIssues(mock networkMockSummary) []ReportIssue {
	var issues []ReportIssue
	if mock.ReachedServer > 0 || mock.ServerConnects > 0 {
		issues = append(issues, ReportIssue{
			Severity: "blocker",
			Title:    "Network mock replay reached a real server",
			Detail:   fmt.Sprintf("%d requests reached a server and %d server connections were opened; see %s", mock.ReachedServer, mock.ServerConnects, mock.Events),
		})
	}
	if mock.Unmatched > 0 {
		issues = append(issues, ReportIssue{
			Severity: "warning",
			Title:    "Network mock had requests with no recording",
			Detail:   fmt.Sprintf("%d requests got %d without going to the network: %s", mock.Unmatched, mock.UnmatchedStatus, strings.Join(mock.UnmatchedRequests, "; ")),
		})
	}
	if mock.Mode == string(network.MockRecord) && !mock.RecordingSaved && mock.RecordingNote != "" {
		issues = append(issues, ReportIssue{
			Severity: "warning",
			Title:    "Network mock recording was not saved",
			Detail:   mock.RecordingNote + " (recording: " + mock.Recording + ")",
		})
	}
	return issues
}

// finishNetworkMock is the end of mav run for its mock: it stops one still
// running and returns the counters for the result line. A mock a
// network.mock.stop step already stopped only reports: that step already
// passed or failed the run on what it found.
func (c CLI) finishNetworkMock(run RunState, passed bool) (map[string]string, error) {
	state, ok := loadNetworkMockState(run)
	if !ok {
		return nil, nil
	}
	if !state.Stopped {
		fields, err := c.stopNetworkMock(run, passed)
		delete(fields, "summary")
		return fields, err
	}
	if summary, ok := loadNetworkMockSummary(run); ok {
		return networkMockResultFields(summary), nil
	}
	return nil, nil
}

// failFlowOnNetworkMock fails a run whose steps all passed when its mock
// finds what fails a run: a strict replay with unrecorded requests, or a
// replay that reached a server.
func (c CLI) failFlowOnNetworkMock(ctx context.Context, run RunState, flow Flow, mockFields map[string]string, err error, start time.Time) error {
	fields := map[string]string{}
	for key, value := range mockFields {
		fields[key] = value
	}
	fields["code"] = err.Error()
	fields["run"] = run.ID
	fields["action"] = "network.mock"
	runData, _ := json.MarshalIndent(map[string]any{
		"id": run.ID, "name": flow.Name, "status": "failed", "action": "network.mock",
		"code": err.Error(), "elapsed": time.Since(start).String(),
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(run.Dir, "run.json"), runData, 0o644)
	c.cleanupFailedFlow(ctx, run, fields)
	return Fail(err.Error(), fields).Write(c.Stdout)
}

// networkMock runs `mav network mock`.
func (c CLI) networkMock(ctx context.Context, args []string) error {
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	fields, err := c.startNetworkMock(ctx, run, networkMockCLIParams(args))
	if err != nil {
		return Fail(err.Error(), fields).Write(c.Stdout)
	}
	fields["next"] = "mav network stop"
	return c.OK("network.mock", fields).Write(c.Stdout)
}

// networkMockStatusFields adds the live mock counters to `mav network status`.
func networkMockStatusFields(run RunState, fields map[string]string) {
	state, ok := loadNetworkMockState(run)
	if !ok {
		return
	}
	fields["mock_mode"] = state.Mode
	fields["mock_active"] = strconv.FormatBool(!state.Stopped)
	summary := summarizeNetworkMockEvents(state.Events)
	summary.Mode = state.Mode
	for key, value := range networkMockResultFields(summary) {
		if key != "mock_recording" {
			fields[key] = value
		}
	}
	fields["mock_requests"] = strconv.Itoa(summary.Requests)
}

// resolveNetworkMockStepPaths makes a step's file/record/replay paths
// relative to the flow file, like sim.push's payload.
func resolveNetworkMockStepPaths(step *FlowStep, baseDir string) {
	if step.Action != "network.mock" {
		return
	}
	keys := []string{"record", "replay"}
	if step.Params["file"] != "" {
		keys = []string{"file"}
	}
	for _, key := range keys {
		path := step.Params[key]
		if path != "" && !filepath.IsAbs(path) && !isFlowBinding(path) {
			step.Params[key] = filepath.Join(baseDir, path)
		}
	}
}

// lintNetworkMockStep checks one network.mock step.
func lintNetworkMockStep(step FlowStep, cfg Config, add func(severity, code, message string)) {
	if step.Action != "network.mock" {
		return
	}
	file := strings.TrimSpace(step.Params["file"])
	record := strings.TrimSpace(step.Params["record"])
	replay := strings.TrimSpace(step.Params["replay"])
	if file != "" {
		if replay != "" {
			add("error", "network_mock_mode_conflict", "network.mock takes file or replay, not both")
		}
		recMode := strings.ToLower(record)
		switch recMode {
		case "", "false", "true", "missing":
		default:
			add("error", "network_mock_record_mode_invalid", "with file:, record must be true, false, or missing")
		}
		if recMode == "" || recMode == "false" {
			if problem := lintFlowFile(file); problem != "" {
				add("error", "network_mock_replay_missing", "the replay file does not exist yet: "+problem+"; record it first with --record-mocks or record: missing")
			}
		}
	} else {
		switch {
		case record != "" && replay != "":
			add("error", "network_mock_mode_conflict", "network.mock takes record or replay, not both")
		case record == "" && replay == "":
			add("error", "network_mock_mode_missing", "network.mock needs file: FILE, record: FILE, or replay: FILE")
		}
		if replay != "" {
			if problem := lintFlowFile(replay); problem != "" {
				add("error", "network_mock_replay_missing", "the replay file does not exist yet: "+problem+"; record it first with record:")
			}
		}
		if replay == "" {
			for _, key := range []string{"strict", "matchBody", "ignoreParams", "unmatched"} {
				if step.Params[key] != "" {
					add("error", "network_mock_option_requires_replay", key+" only applies to replay")
				}
			}
		}
	}
	if raw := step.Params["unmatched"]; raw != "" {
		if code, err := strconv.Atoi(raw); err != nil || !network.ValidStatus(code) {
			add("error", "network_mock_unmatched_invalid", "unmatched must be an HTTP status between 100 and 599")
		}
	}
	if kind := targetKind(cfg); kind != drivers.KindSim {
		add("error", "network_mock_unsupported", "network.mock needs a simulator; this project targets a "+targetKindLabel(kind))
	}
}

// lintNetworkMockFlow checks what only the whole flow shows: a mock and a
// capture in the same run, or two mocks.
func lintNetworkMockFlow(flow Flow) []flowLintIssue {
	var issues []flowLintIssue
	mockActive, captures := false, 0
	mocks := 0
	var walk func([]FlowStep)
	index := 0
	walk = func(steps []FlowStep) {
		for _, step := range steps {
			index++
			switch step.Action {
			case "network.mock":
				mocks++
				if mockActive {
					issues = append(issues, flowLintIssue{Severity: "warning", Step: index, Code: "network_mock_already_running", Message: "a run has one mock: stop the first with network.mock.stop before starting another"})
				}
				mockActive = true
				if captures > 0 {
					issues = append(issues, flowLintIssue{Severity: "error", Step: index, Code: "network_mock_conflicts_capture", Message: "network.mock and network.start cannot share a run"})
				}
			case "network.mock.stop":
				mockActive = false
			case "network.mock.assert":
				if mocks == 0 {
					issues = append(issues, flowLintIssue{Severity: "warning", Step: index, Code: "network_mock_assert_without_mock", Message: "no network.mock step comes before this assert; it fails unless a mock was started outside the flow"})
				}
			case "network.start":
				captures++
				if mocks > 0 {
					issues = append(issues, flowLintIssue{Severity: "error", Step: index, Code: "network_mock_conflicts_capture", Message: "network.mock and network.start cannot share a run"})
				}
			}
			if len(step.Do) > 0 {
				walk(step.Do)
			}
		}
	}
	walk(flow.Steps)
	return issues
}
