package mav

import (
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
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"n": n, "path": r.URL.Path})
	}))
	base := backend.URL
	recording := filepath.Join(t.TempDir(), "mocks", "search.har")

	// Record against the real backend.
	run, cli, stop := mockIntegrationRun(t)
	state := networkMockState{Mode: "record", Record: recording}
	proxy := launchIntegrationMock(t, cli, run, mitmdump, network.MockSpec{Mode: network.MockRecord}, &state)
	for _, path := range []string{"/items", "/items", "/search?q=shoes&ts=1"} {
		if status, _ := proxyGet(t, proxy, base+path); status != 200 {
			t.Fatalf("record %s: status %d", path, status)
		}
	}
	fields, err := cli.stopNetworkMock(run, true)
	stop()
	if err != nil {
		t.Fatalf("stop record: %v %v", err, fields)
	}
	if fields["mock_recorded"] != "3" || fields["mock_recording"] != recording {
		t.Fatalf("record fields = %v", fields)
	}
	if _, err := os.Stat(recording); err != nil {
		t.Fatalf("recording not saved: %v", err)
	}

	// The backend goes away; the replay must not need it.
	backend.Close()
	hitsAfterRecording := hits.Load()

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
		if status, _ := proxyGet(t, proxy, base+"/search?q=shoes&ts=999"); status != 200 {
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
	if hits.Load() != hitsAfterRecording {
		t.Fatalf("the backend was hit during replay")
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
