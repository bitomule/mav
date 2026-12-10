package mav

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitomule/mav/internal/mav/drivers/network"
)

// The mock against a real mitmdump, in regular proxy mode: local mode needs
// a simulator and the Mac's network extension, but everything else -- the
// arguments, the embedded addon, readiness, the HAR replay, the 404 for an
// unrecorded request, the hermetic settings and strict -- is the same code.
// Skipped where mitmdump is not installed.
func TestNetworkMockRecordsThenReplaysWithTheBackendDown(t *testing.T) {
	mitmdump, err := exec.LookPath("mitmdump")
	if err != nil {
		t.Skip("mitmdump not installed")
	}
	var hits atomic.Int32
	slowStarted := make(chan struct{}, 1)
	slowRelease := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cancelled" {
			select {
			case slowStarted <- struct{}{}:
			default:
			}
			<-slowRelease
			return
		}
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"n": n, "path": r.URL.Path})
	}))
	base := backend.URL
	recording := filepath.Join(t.TempDir(), "mocks", "search.har")

	// Record against the real backend, including one request cancelled
	// before the server answers (#183).
	run, cli, stop := mockIntegrationRun(t)
	state := networkMockState{Mode: "record", Record: recording}
	proxy := launchIntegrationMock(t, cli, run, mitmdump, network.MockSpec{Mode: network.MockRecord}, &state)
	for _, path := range []string{"/items", "/items", "/search?q=shoes&ts=1"} {
		if status, _ := proxyGet(t, proxy, base+path); status != 200 {
			t.Fatalf("record %s: status %d", path, status)
		}
	}
	proxyCancelBeforeResponse(t, proxy, base+"/cancelled", slowStarted)
	close(slowRelease)
	fields, err := cli.stopNetworkMock(run, true)
	stop()
	if err != nil {
		t.Fatalf("stop record: %v %v", err, fields)
	}
	if fields["mock_recorded"] != "3" || fields["mock_recording_dropped"] != "1" || fields["mock_recording"] != recording {
		t.Fatalf("record fields = %v", fields)
	}
	savedHAR, err := os.ReadFile(recording)
	if err != nil {
		t.Fatalf("recording not saved: %v", err)
	}
	if strings.Contains(string(savedHAR), "/cancelled") {
		t.Fatalf("cancelled request kept in saved HAR:\n%s", savedHAR)
	}

	// The backend goes away; the replay must not need it. A tripwire takes
	// its address and counts every connection anything opens to it.
	addr := backend.Listener.Addr().String()
	backend.Close()
	hitsAfterRecording := hits.Load()
	tripwire, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("tripwire on %s: %v", addr, err)
	}
	defer tripwire.Close()
	var tripped atomic.Int32
	go func() {
		for {
			conn, err := tripwire.Accept()
			if err != nil {
				return
			}
			tripped.Add(1)
			_ = conn.Close()
		}
	}()

	replay := func(t *testing.T, strict bool) (map[string]string, error, map[string]int) {
		run, cli, stop := mockIntegrationRun(t)
		defer stop()
		state := networkMockState{Mode: "replay", Replay: recording, Unmatched: 404, Strict: strict}
		spec := network.MockSpec{Mode: network.MockReplay, ReplayPath: recording, Unmatched: 404, IgnoreParams: []string{"ts"}}
		proxy := launchIntegrationMock(t, cli, run, mitmdump, spec, &state)
		got := map[string]int{}
		// Equal requests get the recorded responses in order, then the last.
		for i, want := range []float64{1, 2, 2} {
			status, body := proxyGet(t, proxy, base+"/items")
			if status != 200 || body["n"] != want {
				t.Fatalf("replay /items #%d: status %d body %v, want n=%v", i+1, status, body, want)
			}
		}
		// ts is ignored, so a new timestamp still matches the recording.
		// Through a CONNECT tunnel, because then the proxy knows the server
		// before any request, as it does for every connection in local
		// mode: this is where the default eager strategy would connect.
		if status := tunnelGet(t, proxy, addr, "/search?q=shoes&ts=999"); status != 200 {
			t.Fatalf("replay /search with another ts: status %d", status)
		}
		status, _ := proxyGet(t, proxy, base+"/never-recorded")
		got["unrecorded"] = status
		fields, err := cli.stopNetworkMock(run, true)
		summary, _ := loadNetworkMockSummary(run)
		got["replayed"], got["unmatched"] = summary.Replayed, summary.Unmatched
		got["reached_server"], got["server_connects"] = summary.ReachedServer, summary.ServerConnects
		return fields, err, got
	}

	t.Run("replay", func(t *testing.T) {
		fields, err, got := replay(t, false)
		if err != nil {
			t.Fatalf("replay failed: %v %v", err, fields)
		}
		if got["unrecorded"] != 404 {
			t.Fatalf("unrecorded request got %d, want 404", got["unrecorded"])
		}
		if got["replayed"] != 4 || got["unmatched"] != 1 {
			t.Fatalf("counters = %v", got)
		}
		if got["reached_server"] != 0 || got["server_connects"] != 0 {
			t.Fatalf("the replay reached a server: %v", got)
		}
		if fields["mock_replayed"] != "4" || fields["mock_unmatched"] != "1" {
			t.Fatalf("fields = %v", fields)
		}
	})
	t.Run("strict", func(t *testing.T) {
		fields, err, _ := replay(t, true)
		if err == nil || err.Error() != "network_mock_unmatched" {
			t.Fatalf("strict replay err = %v, want network_mock_unmatched (%v)", err, fields)
		}
		if want := "GET " + base + "/never-recorded"; fields["requests"] != want {
			t.Fatalf("requests = %q, want %q", fields["requests"], want)
		}
	})
	if hits.Load() != hitsAfterRecording || tripped.Load() != 0 {
		t.Fatalf("the replay connected to the backend's address %d times", tripped.Load())
	}
}

func mockIntegrationRun(t *testing.T) (RunState, CLI, func()) {
	t.Helper()
	run, err := newExactRunState(filepath.Join(mkShortRoot(t), "run"))
	if err != nil {
		t.Fatal(err)
	}
	cli, stop := CLI{Runner: ExecRunner{}, Root: run.Dir, Stdout: io.Discard, Stderr: io.Discard}.withBackgroundProcesses(run)
	return run, cli, stop
}

// launchIntegrationMock starts the mock in regular mode on a free port and
// saves its state, as startNetworkMock does after the simulator checks.
func launchIntegrationMock(t *testing.T, cli CLI, run RunState, mitmdump string, spec network.MockSpec, state *networkMockState) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	spec.ListenPort = listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	if fields, err := cli.launchNetworkMock(t.Context(), run, mitmdump, spec, state); err != nil {
		t.Fatalf("launch: %v %v", err, fields)
	}
	if err := saveNetworkMockState(run, *state); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("http://127.0.0.1:%d", spec.ListenPort)
}

func proxyGet(t *testing.T, proxy, target string) (int, map[string]any) {
	t.Helper()
	proxyURL, _ := url.Parse(proxy)
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true},
	}
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	body := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

// tunnelGet sends one plain HTTP request through a CONNECT tunnel.
func tunnelGet(t *testing.T, proxy, hostport, path string) int {
	t.Helper()
	proxyURL, _ := url.Parse(proxy)
	conn, err := net.DialTimeout("tcp", proxyURL.Host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", hostport, hostport)
	reader := bufio.NewReader(conn)
	established, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || established.StatusCode != 200 {
		t.Fatalf("CONNECT %s: %v %v", hostport, established, err)
	}
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", path, hostport)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("GET %s through the tunnel: %v", path, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// proxyCancelBeforeResponse starts a GET through proxy and aborts the client
// connection once the backend has received the request, before any response
// headers are written, reproducing a cancelled in-flight request (#183).
func proxyCancelBeforeResponse(t *testing.T, proxy, target string, entered <-chan struct{}) {
	t.Helper()
	proxyURL, _ := url.Parse(proxy)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return
		}
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true},
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled request never reached backend")
	}
	cancel()
	<-done
	time.Sleep(100 * time.Millisecond)
}

// An existing HAR recorded with an older mav can still hold a status 0 entry
// for a cancelled request; replay must answer unmatched rather than status 0.
func TestNetworkMockReplayIgnoresStatusZeroEntriesInExistingHAR(t *testing.T) {
	mitmdump, err := exec.LookPath("mitmdump")
	if err != nil {
		t.Skip("mitmdump not installed")
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	base := backend.URL

	// Record one valid exchange so mitmproxy produces a real HAR, then
	// inject a status-0 entry as hardump writes for a cancelled request.
	recRun, recCLI, recStop := mockIntegrationRun(t)
	recording := filepath.Join(t.TempDir(), "legacy.har")
	recState := networkMockState{Mode: "record", Record: recording}
	recProxy := launchIntegrationMock(t, recCLI, recRun, mitmdump, network.MockSpec{Mode: network.MockRecord}, &recState)
	if status, _ := proxyGet(t, recProxy, base+"/ok"); status != 200 {
		t.Fatalf("record /ok: status %d", status)
	}
	if _, err := recCLI.stopNetworkMock(recRun, true); err != nil {
		recStop()
		t.Fatal(err)
	}
	recStop()
	backend.Close()

	appendStatusZeroHAREntry(t, recording, base+"/cancelled")

	run, cli, stop := mockIntegrationRun(t)
	defer stop()
	state := networkMockState{Mode: "replay", Replay: recording, Unmatched: 404}
	spec := network.MockSpec{Mode: network.MockReplay, ReplayPath: recording, Unmatched: 404}
	proxy := launchIntegrationMock(t, cli, run, mitmdump, spec, &state)
	if status, _ := proxyGet(t, proxy, base+"/ok"); status != 200 {
		t.Fatalf("replay /ok: got %d, want 200", status)
	}
	if status, _ := proxyGet(t, proxy, base+"/cancelled"); status != 404 {
		t.Fatalf("replay /cancelled: got %d, want 404 unmatched", status)
	}
	fields, err := cli.stopNetworkMock(run, true)
	if err != nil {
		t.Fatalf("stop replay: %v %v", err, fields)
	}
	if fields["mock_replayed"] != "1" || fields["mock_unmatched"] != "1" {
		t.Fatalf("fields = %v", fields)
	}
}

func appendStatusZeroHAREntry(t *testing.T, path, rawURL string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	logObj := root["log"].(map[string]any)
	entries := logObj["entries"].([]any)
	first, err := json.Marshal(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	var clone map[string]any
	if err := json.Unmarshal(first, &clone); err != nil {
		t.Fatal(err)
	}
	req := clone["request"].(map[string]any)
	req["url"] = rawURL
	resp := clone["response"].(map[string]any)
	resp["status"] = 0
	resp["statusText"] = ""
	resp["content"] = map[string]any{"size": 0, "mimeType": "x-unknown", "text": ""}
	logObj["entries"] = append(entries, clone)
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Local mode intercepts the app's DNS lookups and forwards them upstream,
// firing mitmproxy's server_connected hook (#182). Replay must stay hermetic
// for HTTP while ignoring DNS resolution connections.
func TestNetworkMockReplayIgnoresDNSLookups(t *testing.T) {
	mitmdump, err := exec.LookPath("mitmdump")
	if err != nil {
		t.Skip("mitmdump not installed")
	}
	var dnsQueries atomic.Int32
	dnsConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dnsConn.Close()
	go func() {
		buf := make([]byte, 512)
		for {
			n, clientAddr, err := dnsConn.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			dnsQueries.Add(1)
			resp := make([]byte, 0, n+16)
			resp = append(resp, buf[0], buf[1], 0x81, 0x80, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00)
			resp = append(resp, buf[12:n]...)
			resp = append(resp, 0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x04, 192, 0, 2, 1)
			_, _ = dnsConn.WriteTo(resp, clientAddr)
		}
	}()

	// Record one HTTP response first.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	base := backend.URL
	recording := filepath.Join(t.TempDir(), "dns.har")
	recRun, recCLI, recStop := mockIntegrationRun(t)
	recState := networkMockState{Mode: "record", Record: recording}
	recProxy := launchIntegrationMock(t, recCLI, recRun, mitmdump, network.MockSpec{Mode: network.MockRecord}, &recState)
	if status, _ := proxyGet(t, recProxy, base+"/ok"); status != 200 {
		t.Fatalf("record /ok: status %d", status)
	}
	if _, err := recCLI.stopNetworkMock(recRun, true); err != nil {
		recStop()
		t.Fatal(err)
	}
	recStop()
	backend.Close()

	// Start replay with an additional reverse DNS listener on mitmdump so
	// DNS queries flow through mitmproxy's DNS layer and open a real
	// upstream UDP connection, just as local mode does.
	run, cli, stop := mockIntegrationRun(t)
	defer stop()
	httpPort := freeTCPPort(t)
	dnsPort := freeUDPPort(t)
	spec := network.MockSpec{
		Mode:       network.MockReplay,
		ListenPort: httpPort,
		ReplayPath: recording,
		Unmatched:  404,
		HARPath:    filepath.Join(run.Dir, "network.har"),
		AddonPath:  filepath.Join(run.Dir, "network-mock-addon.py"),
		EventsPath: filepath.Join(run.Dir, "network-mock.jsonl"),
		ReadyPath:  filepath.Join(run.Dir, "network-mock.ready"),
	}
	if err := os.WriteFile(spec.AddonPath, networkMockAddon, 0o644); err != nil {
		t.Fatal(err)
	}
	args, err := network.MockArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	// Replace --listen-host/--listen-port with explicit regular + reverse:dns modes.
	filtered := make([]string, 0, len(args)+4)
	for i := 0; i < len(args); i++ {
		if args[i] == "--listen-host" || args[i] == "--listen-port" {
			i++
			continue
		}
		filtered = append(filtered, args[i])
	}
	filtered = append([]string{
		"--mode", fmt.Sprintf("regular@127.0.0.1:%d", httpPort),
		"--mode", fmt.Sprintf("reverse:dns://%s@127.0.0.1:%d", dnsConn.LocalAddr().String(), dnsPort),
	}, filtered...)

	logPath := filepath.Join(run.Dir, "network-mock.log")
	pid, err := cli.Runner.Start(t.Context(), logPath, mitmdump, filtered...)
	if err != nil {
		t.Fatal(err)
	}
	state := networkMockState{
		Mode: "replay", Replay: recording, Unmatched: 404,
		PID: pid, HAR: spec.HARPath, Events: spec.EventsPath, Log: logPath,
	}
	if err := saveNetworkMockState(run, state); err != nil {
		cli.terminateNetworkMock(state)
		t.Fatal(err)
	}
	deadline := time.Now().Add(networkMockReadyTimeout)
	for !fileExists(spec.ReadyPath) {
		if time.Now().After(deadline) {
			cli.terminateNetworkMock(state)
			logBytes, _ := os.ReadFile(logPath)
			t.Fatalf("mitmdump did not become ready:\n%s", logBytes)
		}
		time.Sleep(50 * time.Millisecond)
	}

	sendTestDNSQuery(t, fmt.Sprintf("127.0.0.1:%d", dnsPort))
	if dnsQueries.Load() == 0 {
		t.Fatal("DNS query did not reach upstream DNS server through mitmdump")
	}
	proxy := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	if status, _ := proxyGet(t, proxy, base+"/ok"); status != 200 {
		t.Fatalf("replay /ok: status %d", status)
	}

	fields, err := cli.stopNetworkMock(run, true)
	if err != nil {
		t.Fatalf("replay with DNS lookups failed: %v %v", err, fields)
	}
	summary, _ := loadNetworkMockSummary(run)
	if summary.ServerConnects != 0 || summary.ReachedServer != 0 || summary.Replayed != 1 {
		t.Fatalf("summary = %+v", summary)
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func sendTestDNSQuery(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("udp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	query := []byte{
		0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0,
		0x00, 0x01, 0x00, 0x01,
	}
	if _, err := conn.Write(query); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 512)
	if _, err := conn.Read(reply); err != nil {
		t.Fatalf("read DNS reply: %v", err)
	}
}

func TestNetworkMockHostFilteringRecordAndReplay(t *testing.T) {
	mitmdump, err := exec.LookPath("mitmdump")
	if err != nil {
		t.Skip("mitmdump not installed")
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"host": r.Host, "path": r.URL.Path})
	}))
	addr := backend.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	appURL := "http://127.0.0.1:" + port + "/app"
	sdkURL := "http://localhost:" + port + "/sdk"
	recording := filepath.Join(t.TempDir(), "mocks", "filtered.har")

	// Record with ignoreHosts: ["localhost"] so SDK traffic still succeeds during
	// recording but is excluded from the saved HAR.
	run, cli, stop := mockIntegrationRun(t)
	state := networkMockState{Mode: "record", Record: recording, IgnoreHosts: []string{"localhost"}}
	proxy := launchIntegrationMock(t, cli, run, mitmdump, network.MockSpec{
		Mode:        network.MockRecord,
		IgnoreHosts: []string{"localhost"},
	}, &state)
	if status, _ := proxyGet(t, proxy, appURL); status != 200 {
		t.Fatalf("record /app: status %d", status)
	}
	if status, _ := proxyGet(t, proxy, sdkURL); status != 200 {
		t.Fatalf("record /sdk: status %d", status)
	}
	fields, err := cli.stopNetworkMock(run, true)
	stop()
	if err != nil {
		t.Fatalf("stop record: %v %v", err, fields)
	}
	if fields["mock_recorded"] != "1" || fields["mock_ignored"] != "1" {
		t.Fatalf("record fields = %v", fields)
	}
	savedHAR, err := os.ReadFile(recording)
	if err != nil {
		t.Fatalf("recording not saved: %v", err)
	}
	if !strings.Contains(string(savedHAR), "/app") || strings.Contains(string(savedHAR), "/sdk") {
		t.Fatalf("saved HAR should contain /app and exclude /sdk:\n%s", savedHAR)
	}

	// Shut down backend and replay in strict mode: /app replays 200, /sdk is
	// answered locally as ignored (404) without touching the network or failing strict.
	backend.Close()
	run2, cli2, stop2 := mockIntegrationRun(t)
	defer stop2()
	state2 := networkMockState{
		Mode:        "replay",
		Replay:      recording,
		Unmatched:   404,
		Strict:      true,
		IgnoreHosts: []string{"localhost"},
	}
	proxy2 := launchIntegrationMock(t, cli2, run2, mitmdump, network.MockSpec{
		Mode:        network.MockReplay,
		ReplayPath:  recording,
		Unmatched:   404,
		IgnoreHosts: []string{"localhost"},
	}, &state2)
	if status, _ := proxyGet(t, proxy2, appURL); status != 200 {
		t.Fatalf("replay /app: status %d", status)
	}
	if status, _ := proxyGet(t, proxy2, sdkURL); status != 404 {
		t.Fatalf("replay /sdk: status %d, want 404", status)
	}
	fields2, err := cli2.stopNetworkMock(run2, true)
	if err != nil {
		t.Fatalf("strict replay with ignored host failed: %v %v", err, fields2)
	}
	if fields2["mock_replayed"] != "1" || fields2["mock_unmatched"] != "0" || fields2["mock_ignored"] != "1" {
		t.Fatalf("replay fields = %v", fields2)
	}
}
