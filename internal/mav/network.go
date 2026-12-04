package mav

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// network dispatches the `mav network` family.
func (c CLI) network(ctx context.Context, opts GlobalOptions, args []string) error {
	if len(args) == 0 {
		return Fail("network_command_missing", map[string]string{"usage": "mav network start|mock|stop|status"}).Write(c.Stdout)
	}
	switch args[0] {
	case "start":
		return c.networkStart(ctx, opts, args[1:])
	case "mock":
		return c.networkMock(ctx, args[1:])
	case "stop":
		return c.networkStop(ctx, opts, args[1:])
	case "status":
		return c.networkStatus(opts, args[1:])
	default:
		return Fail("network_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

// networkStart routes a CapNetworkCapture request through the router (mitmproxy
// on sim) and persists the PID of the background mitmdump process under the
// current run. Subsequent `mav network stop` finds the PID via processes.jsonl
// without the caller having to track it.
func (c CLI) networkStart(ctx context.Context, _ GlobalOptions, args []string) error {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}

	target := targetFromConfig(cfg)
	if target.IsDevice() {
		return Fail("network_unsupported_on_device", map[string]string{
			"next": "point the device at an externally-running proxy; mav does not bundle device capture",
		}).Write(c.Stdout)
	}

	if networkMockActive(run) {
		return Fail("network_mock_conflicts_capture", map[string]string{
			"next": "a network mock is running in this run; a capture and a mock cannot share a run",
		}).Write(c.Stdout)
	}

	// Refuse to start a second capture for the same run; the PID file is
	// the source of truth so users get a deterministic error rather than
	// two competing mitmdumps fighting for the proxy plist.
	if pid := findRunningNetworkPID(run); pid > 0 {
		return Fail("network_already_running", map[string]string{
			"pid":  strconv.Itoa(pid),
			"next": "mav network stop",
		}).Write(c.Stdout)
	}

	spec := drivers.NetworkCaptureSpec{
		OutPath:    networkHARPath(run, args),
		LogPath:    filepath.Join(run.Dir, "network.log"),
		ListenPort: portFlag(args),
	}

	driver, _, err := c.router().Route(ctx, drivers.CapNetworkCapture, target, "")
	if err != nil {
		return Fail("driver_unavailable", map[string]string{
			"capability": "network.capture",
			"error":      err.Error(),
			"next":       "mav setup --install mitmproxy",
		}).Write(c.Stdout)
	}
	nd, ok := driver.(drivers.NetworkDriver)
	if !ok {
		return Fail("driver_unavailable", map[string]string{
			"driver":     driver.ID(),
			"capability": "network.capture",
		}).Write(c.Stdout)
	}

	result, err := nd.NetworkStart(ctx, target, spec)
	if err != nil {
		return Fail("network_start_failed", map[string]string{
			"driver": driver.ID(),
			"error":  err.Error(),
		}).Write(c.Stdout)
	}

	appendProcess(run, "network", result.PID, fmt.Sprintf("%s --listen-port %d --hardump %s", driver.ID(), result.ListenPort, result.OutPath))
	// See ensureRunWorker: guarantees a lease-expiry watchdog exists for this
	// run even when mitmdump was started without ever going through open().
	c.ensureRunWorker(run)

	fields := map[string]string{
		"driver":      driver.ID(),
		"pid":         strconv.Itoa(result.PID),
		"har":         result.OutPath,
		"listen_port": strconv.Itoa(result.ListenPort),
		"proxy_url":   result.ProxyURL,
		"run":         run.ID,
	}
	// On macOS bringing up the proxy is not enough: the system must be
	// pointed at it, or mitmdump records an empty file without a single
	// error. mav does it because it is a fixed command with no decisions,
	// and above all because it must be UNDONE; an agent that forgets to
	// restore it leaves the machine pointing at a dead proxy, that is,
	// without network.
	if targetKind(cfg) == drivers.KindMac {
		if _, ok := c.pointMacAtProxy(ctx, run, result.ListenPort); ok {
			fields["system_proxy"] = "set"
		} else {
			fields["system_proxy"] = "unset"
			fields["next"] = "could not find the active network service; point the app at proxy_url yourself"
		}
		if !c.macProxyCATrusted(ctx) {
			// Without a trusted CA mitmdump keeps recording, but the https
			// comes out as CONNECT tunnels with no content: a capture that
			// looks like it works and is useless. It is said up front, not
			// after staring at the HAR.
			fields["ca_trusted"] = "no"
			fields["ca_next"] = "sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain ~/.mitmproxy/mitmproxy-ca-cert.pem"
		}
	}
	return c.OK("network.start", fields).Write(c.Stdout)
}

// networkStop terminates the background mitmdump for the current run.
// The HAR file flushes incrementally so the partial recording is usable
// even if mitmdump never receives the SIGTERM (e.g. a crashed run).
func (c CLI) networkStop(ctx context.Context, _ GlobalOptions, args []string) error {
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	if networkMockActive(run) {
		fields, err := c.stopNetworkMock(run, true)
		if err != nil {
			return Fail(err.Error(), fields).Write(c.Stdout)
		}
		fields["run"] = run.ID
		return c.OK("network.stop", fields).Write(c.Stdout)
	}
	pid := findRunningNetworkPID(run)
	if pid <= 0 {
		return Fail("network_not_running", map[string]string{"next": "mav network start"}).Write(c.Stdout)
	}

	// Look up the mitmproxy driver explicitly via --prefer so that the
	// stop call always reaches the same driver that started -- protects
	// against ordering bugs if multiple NetworkDriver implementations
	// are ever registered side by side.
	driver, _, err := c.router().Route(ctx, drivers.CapNetworkCapture, targetFromConfig(loadOrDefaultConfig(c.Root)), "mitmproxy")
	if err != nil {
		return Fail("driver_unavailable", map[string]string{
			"capability": "network.capture",
			"error":      err.Error(),
		}).Write(c.Stdout)
	}
	nd, ok := driver.(drivers.NetworkDriver)
	if !ok {
		return Fail("driver_unavailable", map[string]string{
			"driver": driver.ID(),
		}).Write(c.Stdout)
	}
	if err := nd.NetworkStop(ctx, pid); err != nil {
		return Fail("network_stop_failed", map[string]string{
			"pid":   strconv.Itoa(pid),
			"error": err.Error(),
		}).Write(c.Stdout)
	}
	removeProcess(run, pid)
	fields := map[string]string{"pid": strconv.Itoa(pid), "run": run.ID}
	if c.restoreMacProxy(ctx, run) {
		fields["system_proxy"] = "restored"
	}
	return c.OK("network.stop", fields).Write(c.Stdout)
}

// findRunningNetworkPID scans processes.jsonl for the latest "network" kind
// entry. Returns 0 if no capture is currently registered for this run.
func findRunningNetworkPID(run RunState) int {
	records := loadProcessRecords(run)
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == "network" && records[i].PID > 0 {
			return records[i].PID
		}
	}
	return 0
}

func latestNetworkRecord(run RunState) processRecord {
	records := loadProcessRecords(run)
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == "network" {
			return records[i]
		}
	}
	return processRecord{}
}

func (c CLI) networkStatus(opts GlobalOptions, args []string) error {
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	record := latestNetworkRecord(run)
	har := networkHARPath(run, args)
	fields := map[string]string{"run": run.ID, "har": har}
	if record.PID > 0 {
		fields["active"] = "true"
		fields["pid"] = strconv.Itoa(record.PID)
		addNetworkCommandFields(fields, record.Command)
	} else {
		fields["active"] = "false"
	}
	if info, err := os.Stat(har); err == nil {
		fields["har_size"] = strconv.FormatInt(info.Size(), 10)
		summary := summarizeHAR(har)
		for key, value := range summary {
			fields[key] = value
		}
	}
	networkMockStatusFields(run, fields)
	if opts.Raw || hasFlag(args, "--raw") {
		for key, value := range fields {
			fmt.Fprintf(c.Stdout, "%s=%s\n", key, value)
		}
	}
	return c.OK("network.status", fields).Write(c.Stdout)
}

// networkHARPath resolves --har: explicit value wins, otherwise default to
// <runDir>/network.har so the evidence report finds it without configuration.
func networkHARPath(run RunState, args []string) string {
	if v := flagValue(args, "--har"); v != "" {
		return v
	}
	return filepath.Join(run.Dir, "network.har")
}

// portFlag pulls the --port value, returning 0 (driver picks free port) when
// absent or malformed.
func portFlag(args []string) int {
	v := flagValue(args, "--port")
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

func addNetworkCommandFields(fields map[string]string, command string) {
	parts := strings.Fields(command)
	for i, part := range parts {
		switch part {
		case "--listen-port":
			if i+1 < len(parts) {
				fields["listen_port"] = parts[i+1]
				fields["proxy_url"] = "http://127.0.0.1:" + parts[i+1]
			}
		case "--hardump":
			if i+1 < len(parts) {
				fields["har"] = parts[i+1]
			}
		}
	}
}

func summarizeHAR(path string) map[string]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc struct {
		Log struct {
			Entries []struct {
				Request struct {
					URL string `json:"url"`
				} `json:"request"`
				Response struct {
					Status int `json:"status"`
				} `json:"response"`
			} `json:"entries"`
		} `json:"log"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return map[string]string{"har_parse": "failed"}
	}
	domains := map[string]struct{}{}
	responses, err4xx, err5xx := 0, 0, 0
	for _, entry := range doc.Log.Entries {
		if host := harHost(entry.Request.URL); host != "" {
			domains[host] = struct{}{}
		}
		if entry.Response.Status > 0 {
			responses++
		}
		if entry.Response.Status >= 400 && entry.Response.Status < 500 {
			err4xx++
		}
		if entry.Response.Status >= 500 {
			err5xx++
		}
	}
	return map[string]string{
		"requests":       strconv.Itoa(len(doc.Log.Entries)),
		"responses":      strconv.Itoa(responses),
		"status_4xx":     strconv.Itoa(err4xx),
		"status_5xx":     strconv.Itoa(err5xx),
		"unique_domains": strconv.Itoa(len(domains)),
	}
}

func harHost(raw string) string {
	withoutScheme := strings.TrimSpace(raw)
	if i := strings.Index(withoutScheme, "://"); i >= 0 {
		withoutScheme = withoutScheme[i+3:]
	}
	if i := strings.IndexAny(withoutScheme, "/?#"); i >= 0 {
		withoutScheme = withoutScheme[:i]
	}
	if i := strings.IndexByte(withoutScheme, '@'); i >= 0 {
		withoutScheme = withoutScheme[i+1:]
	}
	if i := strings.IndexByte(withoutScheme, ':'); i >= 0 {
		withoutScheme = withoutScheme[:i]
	}
	return withoutScheme
}

// loadOrDefaultConfig is a tiny shim so networkStop can route without
// hard-failing when the project lacks a config -- the stop call only needs
// the target kind to disambiguate sim vs device, and stop is intentionally
// resilient (we want to terminate a stale mitmdump even if the project
// state has drifted).
func loadOrDefaultConfig(root string) Config {
	cfg, err := LoadConfig(root)
	if err != nil || cfg.Root == "" {
		return DefaultConfig(root)
	}
	return cfg
}
