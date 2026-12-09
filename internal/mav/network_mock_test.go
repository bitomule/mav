package mav

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mockTestRun(t *testing.T) RunState {
	t.Helper()
	run, err := newExactRunState(filepath.Join(t.TempDir(), "run"))
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// seedNetworkMock leaves a run as a started mock would: its state, and the
// addon's events. PID 0 means there is no process to stop.
func seedNetworkMock(t *testing.T, run RunState, state networkMockState, events ...string) {
	t.Helper()
	state.Events = filepath.Join(run.Dir, "network-mock.jsonl")
	if state.HAR == "" {
		state.HAR = filepath.Join(run.Dir, "network.har")
	}
	if err := os.WriteFile(state.Events, []byte(strings.Join(events, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveNetworkMockState(run, state); err != nil {
		t.Fatal(err)
	}
}

const (
	evReplayed   = `{"event":"request","type":"replayed","method":"GET","url":"https://api.example.com/items","status":200,"reached_server":false}`
	evUnmatched  = `{"event":"request","type":"unmatched","method":"POST","url":"https://api.example.com/new","status":404,"reached_server":false}`
	evRecorded   = `{"event":"request","type":"recorded","method":"GET","url":"https://api.example.com/items","status":200,"reached_server":true}`
	evReached    = `{"event":"request","type":"replayed","method":"GET","url":"https://api.example.com/x","status":200,"reached_server":true}`
	evConnect    = `{"event":"server_connect","address":"203.0.113.7:443"}`
	evDNSConnect = `{"event":"server_connect","address":"192.0.2.53:53"}`
	evIncomplete = `{"event":"request","type":"incomplete","method":"GET","url":"https://api.example.com/items?page=2","status":0,"reached_server":true,"error":"Client disconnected."}`
)

func TestSummarizeNetworkMockEventsCountsEachKind(t *testing.T) {
	run := mockTestRun(t)
	path := filepath.Join(run.Dir, "events.jsonl")
	lines := []string{evReplayed, evReplayed, evUnmatched, evRecorded, evReached, evConnect, "not json", `{"event":"other"}`}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	got := summarizeNetworkMockEvents(path)
	if got.Requests != 5 || got.Replayed != 3 || got.Unmatched != 1 || got.Recorded != 1 || got.ReachedServer != 2 || got.ServerConnects != 1 {
		t.Fatalf("summary = %+v", got)
	}
	if len(got.UnmatchedRequests) != 1 || got.UnmatchedRequests[0] != "POST https://api.example.com/new" {
		t.Fatalf("unmatched requests = %v", got.UnmatchedRequests)
	}
}

func TestSummarizeNetworkMockEventsListsOnlyTheFirstUnmatched(t *testing.T) {
	run := mockTestRun(t)
	path := filepath.Join(run.Dir, "events.jsonl")
	lines := []string{}
	for i := 0; i < networkMockListedUnmatched+5; i++ {
		lines = append(lines, evUnmatched)
	}
	_ = os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644)
	got := summarizeNetworkMockEvents(path)
	if got.Unmatched != networkMockListedUnmatched+5 || len(got.UnmatchedRequests) != networkMockListedUnmatched {
		t.Fatalf("unmatched = %d listed = %d", got.Unmatched, len(got.UnmatchedRequests))
	}
}

func TestStopNetworkMockStrictReplayFailsOnUnmatched(t *testing.T) {
	run := mockTestRun(t)
	seedNetworkMock(t, run, networkMockState{Mode: "replay", Replay: "/mocks/a.har", Unmatched: 404, Strict: true}, evReplayed, evUnmatched)
	fields, err := CLI{}.stopNetworkMock(run, true)
	if err == nil || err.Error() != "network_mock_unmatched" {
		t.Fatalf("err = %v, want network_mock_unmatched", err)
	}
	if !strings.Contains(fields["requests"], "POST https://api.example.com/new") || fields["mock_unmatched"] != "1" || fields["mock_replayed"] != "1" {
		t.Fatalf("fields = %v", fields)
	}
	summary, ok := loadNetworkMockSummary(run)
	if !ok || summary.Unmatched != 1 || summary.Replayed != 1 || !summary.Strict || summary.UnmatchedStatus != 404 {
		t.Fatalf("network-mock.json = %+v (%v)", summary, ok)
	}
	if state, _ := loadNetworkMockState(run); !state.Stopped {
		t.Fatal("the mock is not marked stopped")
	}
}

func TestStopNetworkMockReplayWithoutStrictPassesWithUnmatched(t *testing.T) {
	run := mockTestRun(t)
	seedNetworkMock(t, run, networkMockState{Mode: "replay", Replay: "/mocks/a.har", Unmatched: 404}, evReplayed, evUnmatched)
	fields, err := CLI{}.stopNetworkMock(run, true)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if fields["mock_unmatched"] != "1" {
		t.Fatalf("fields = %v", fields)
	}
	if _, err := (CLI{}).stopNetworkMock(run, true); err == nil || err.Error() != "network_mock_not_running" {
		t.Fatalf("second stop err = %v", err)
	}
}

func TestStopNetworkMockReplayThatReachedAServerIsNotHermetic(t *testing.T) {
	for name, event := range map[string]string{"request": evReached, "connection": evConnect} {
		t.Run(name, func(t *testing.T) {
			run := mockTestRun(t)
			seedNetworkMock(t, run, networkMockState{Mode: "replay", Replay: "/mocks/a.har", Unmatched: 404}, evReplayed, event)
			_, err := CLI{}.stopNetworkMock(run, true)
			if err == nil || err.Error() != "network_mock_not_hermetic" {
				t.Fatalf("err = %v, want network_mock_not_hermetic", err)
			}
		})
	}
}

func TestStopNetworkMockReplayIgnoresDNSConnections(t *testing.T) {
	run := mockTestRun(t)
	seedNetworkMock(t, run, networkMockState{Mode: "replay", Replay: "/mocks/a.har", Unmatched: 404},
		evReplayed, evDNSConnect, `{"event":"server_connect","address":"[2001:db8::53]:53"}`)
	fields, err := CLI{}.stopNetworkMock(run, true)
	if err != nil {
		t.Fatalf("err = %v (%v)", err, fields)
	}
	summary, ok := loadNetworkMockSummary(run)
	if !ok || summary.ServerConnects != 0 || summary.ReachedServer != 0 || summary.Replayed != 1 {
		t.Fatalf("summary = %+v (%v)", summary, ok)
	}
}

func TestStopNetworkMockRecordingDropsStatusZeroHAREntries(t *testing.T) {
	t.Run("drops cancelled entry and saves completed ones", func(t *testing.T) {
		run := mockTestRun(t)
		dest := filepath.Join(t.TempDir(), "mocks", "search.har")
		temp := filepath.Join(run.Dir, "network-mock-record.har")
		har := `{"log":{"version":"1.2","entries":[` +
			`{"request":{"method":"GET","url":"https://api.example.com/items"},"response":{"status":200}},` +
			`{"request":{"method":"GET","url":"https://api.example.com/items?page=2"},"response":{"status":0}}` +
			`]}}`
		if err := os.WriteFile(temp, []byte(har), 0o644); err != nil {
			t.Fatal(err)
		}
		seedNetworkMock(t, run, networkMockState{Mode: "record", Record: dest, HAR: temp}, evRecorded, evIncomplete)
		fields, err := CLI{}.stopNetworkMock(run, true)
		if err != nil {
			t.Fatal(err)
		}
		if fields["mock_recorded"] != "1" || fields["mock_recording_dropped"] != "1" || fields["mock_recording"] != dest {
			t.Fatalf("fields = %v", fields)
		}
		summary, _ := loadNetworkMockSummary(run)
		if !summary.RecordingSaved || summary.Recorded != 1 || summary.RecordingDropped != 1 {
			t.Fatalf("summary = %+v", summary)
		}
		saved, err := os.ReadFile(dest)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(saved), `"status": 0`) || strings.Contains(string(saved), `"status":0`) || !strings.Contains(string(saved), "https://api.example.com/items") {
			t.Fatalf("saved HAR = %s", saved)
		}
	})

	t.Run("only cancelled entries keeps old recording", func(t *testing.T) {
		run := mockTestRun(t)
		dest := filepath.Join(t.TempDir(), "mocks", "search.har")
		_ = os.MkdirAll(filepath.Dir(dest), 0o755)
		_ = os.WriteFile(dest, []byte("old"), 0o644)
		temp := filepath.Join(run.Dir, "network-mock-record.har")
		har := `{"log":{"version":"1.2","entries":[{"request":{"method":"GET","url":"https://api.example.com/items?page=2"},"response":{"status":0}}]}}`
		_ = os.WriteFile(temp, []byte(har), 0o644)
		seedNetworkMock(t, run, networkMockState{Mode: "record", Record: dest, HAR: temp}, evIncomplete)
		fields, err := CLI{}.stopNetworkMock(run, true)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(dest)
		summary, _ := loadNetworkMockSummary(run)
		if string(got) != "old" || summary.RecordingSaved || summary.RecordingDropped != 1 || fields["mock_recording_note"] == "" {
			t.Fatalf("dest=%q summary=%+v fields=%v", got, summary, fields)
		}
	})
}

func TestStopNetworkMockRecordingReplacesTheFileOnlyWhenTheRunPassed(t *testing.T) {
	cases := []struct {
		name   string
		passed bool
		events []string
		saved  bool
	}{
		{"passed", true, []string{evRecorded}, true},
		{"failed run keeps the old recording", false, []string{evRecorded}, false},
		{"nothing recorded keeps the old recording", true, []string{evConnect}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := mockTestRun(t)
			dest := filepath.Join(t.TempDir(), "mocks", "search.har")
			_ = os.MkdirAll(filepath.Dir(dest), 0o755)
			_ = os.WriteFile(dest, []byte("old"), 0o644)
			temp := filepath.Join(run.Dir, "network-mock-record.har")
			_ = os.WriteFile(temp, []byte(`{"log":{"entries":[]}}`), 0o644)
			seedNetworkMock(t, run, networkMockState{Mode: "record", Record: dest, HAR: temp}, tc.events...)
			fields, err := CLI{}.stopNetworkMock(run, tc.passed)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(dest)
			summary, _ := loadNetworkMockSummary(run)
			if tc.saved {
				if string(data) == "old" || fields["mock_recording"] != dest || !summary.RecordingSaved {
					t.Fatalf("recording not saved: dest=%q fields=%v summary=%+v", data, fields, summary)
				}
				return
			}
			if string(data) != "old" {
				t.Fatalf("the old recording was overwritten: %q", data)
			}
			if summary.RecordingSaved || summary.Recording != temp || summary.RecordingNote == "" || fields["mock_recording_note"] == "" {
				t.Fatalf("summary = %+v fields = %v", summary, fields)
			}
			if _, err := os.Stat(temp); err != nil {
				t.Fatalf("the run's recording is gone: %v", err)
			}
		})
	}
}

func TestParseNetworkMockParams(t *testing.T) {
	har := filepath.Join(t.TempDir(), "a.har")
	_ = os.WriteFile(har, []byte("{}"), 0o644)
	cases := map[string]struct {
		params map[string]string
		code   string
	}{
		"neither":             {map[string]string{}, "network_mock_mode_missing"},
		"both":                {map[string]string{"record": "x.har", "replay": har}, "network_mock_mode_conflict"},
		"replay missing file": {map[string]string{"replay": har + ".nope"}, "network_mock_replay_missing"},
		"bad unmatched":       {map[string]string{"replay": har, "unmatched": "700"}, "network_mock_unmatched_invalid"},
		"text unmatched":      {map[string]string{"replay": har, "unmatched": "nope"}, "network_mock_unmatched_invalid"},
		"strict on record":    {map[string]string{"record": "x.har", "strict": "true"}, "network_mock_option_requires_replay"},
		"matchBody on record": {map[string]string{"record": "x.har", "matchBody": "true"}, "network_mock_option_requires_replay"},
		"replay ok":           {map[string]string{"replay": har}, ""},
		"record ok":           {map[string]string{"record": "x.har"}, ""},
	}
	for name, tc := range cases {
		_, _, err := parseNetworkMockParams(tc.params)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != tc.code {
			t.Errorf("%s: code = %q, want %q", name, got, tc.code)
		}
	}
	opts, _, err := parseNetworkMockParams(map[string]string{"replay": har, "ignoreParams": "ts, nonce", "strict": "true", "matchBody": "true"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Unmatched != 404 || !opts.Strict || !opts.MatchBody || strings.Join(opts.IgnoreParams, ",") != "ts,nonce" {
		t.Fatalf("opts = %+v", opts)
	}
}

func TestNetworkMockCLIFlagsBecomeStepParams(t *testing.T) {
	got := networkMockCLIParams([]string{"--replay", "a.har", "--unmatched", "503", "--strict", "--match-body", "--ignore-params", "ts,nonce", "--run", "r1"})
	want := map[string]string{"replay": "a.har", "unmatched": "503", "strict": "true", "matchBody": "true", "ignoreParams": "ts,nonce"}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
	if len(got) != len(want) {
		t.Errorf("params = %v", got)
	}
}

func TestFlowParsesNetworkMockStepsRelativeToTheFlow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "flow.yaml")
	body := "name: mock\nsteps:\n" +
		"  - network.mock: { replay: mocks/search.har, unmatched: 503, strict: true, matchBody: true, ignoreParams: [ts, nonce] }\n" +
		"  - network.mock.stop: {}\n" +
		"  - network.mock: { record: /abs/out.har }\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	flow, err := LoadFlow(path)
	if err != nil {
		t.Fatal(err)
	}
	replay := flow.Steps[0].Params
	if replay["replay"] != filepath.Join(dir, "mocks", "search.har") || replay["unmatched"] != "503" || replay["strict"] != "true" || replay["matchBody"] != "true" || replay["ignoreParams"] != "ts,nonce" {
		t.Fatalf("replay params = %v", replay)
	}
	if flow.Steps[1].Action != "network.mock.stop" {
		t.Fatalf("step 2 = %s", flow.Steps[1].Action)
	}
	if flow.Steps[2].Params["record"] != "/abs/out.har" {
		t.Fatalf("record params = %v", flow.Steps[2].Params)
	}
}

func lintCodes(t *testing.T, body string, cfg Config) map[string]bool {
	t.Helper()
	path := filepath.Join(t.TempDir(), "flow.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	flow, err := LoadFlow(path)
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, issue := range lintFlow(flow, cfg) {
		if issue.Severity == "error" {
			codes[issue.Code] = true
		}
	}
	return codes
}

func TestLintNetworkMockStep(t *testing.T) {
	har := filepath.Join(t.TempDir(), "a.har")
	_ = os.WriteFile(har, []byte("{}"), 0o644)
	sim := DefaultConfig(t.TempDir())
	cases := map[string]struct {
		step string
		code string
	}{
		"neither":             {"network.mock: { unmatched: 404 }", "network_mock_mode_missing"},
		"both":                {"network.mock: { record: /tmp/x.har, replay: " + har + " }", "network_mock_mode_conflict"},
		"replay missing":      {"network.mock: { replay: " + har + ".nope }", "network_mock_replay_missing"},
		"bad unmatched":       {"network.mock: { replay: " + har + ", unmatched: 42 }", "network_mock_unmatched_invalid"},
		"strict on record":    {"network.mock: { record: /tmp/x.har, strict: true }", "network_mock_option_requires_replay"},
		"matchBody on record": {"network.mock: { record: /tmp/x.har, matchBody: true }", "network_mock_option_requires_replay"},
	}
	for name, tc := range cases {
		codes := lintCodes(t, "name: m\nsteps:\n  - "+tc.step+"\n", sim)
		if !codes[tc.code] {
			t.Errorf("%s: codes = %v, want %s", name, codes, tc.code)
		}
	}
	if codes := lintCodes(t, "name: m\nsteps:\n  - network.mock: { replay: "+har+", strict: true, unmatched: 503 }\n  - network.mock.stop: {}\n", sim); len(codes) != 0 {
		t.Errorf("a valid replay has lint errors: %v", codes)
	}
}

func TestLintNetworkMockRefusesDevicesMacsAndACaptureInTheSameRun(t *testing.T) {
	for _, kind := range []string{"device", "macos"} {
		cfg := DefaultConfig(t.TempDir())
		cfg.TargetKind = kind
		if codes := lintCodes(t, "name: m\nsteps:\n  - network.mock: { record: /tmp/x.har }\n", cfg); !codes["network_mock_unsupported"] {
			t.Errorf("%s: codes = %v", kind, codes)
		}
	}
	sim := DefaultConfig(t.TempDir())
	for _, body := range []string{
		"name: m\nsteps:\n  - network.start: {}\n  - network.mock: { record: /tmp/x.har }\n",
		"name: m\nsteps:\n  - network.mock: { record: /tmp/x.har }\n  - network.start: {}\n",
	} {
		if codes := lintCodes(t, body, sim); !codes["network_mock_conflicts_capture"] {
			t.Errorf("codes = %v for\n%s", codes, body)
		}
	}
}

// The end of mav run is where a strict replay that never had a
// network.mock.stop step fails: every step passed, and the run still has to
// go red on what the mock found.
func TestRunFlowFailsAStrictReplayWithUnmatchedRequestsAtRunEnd(t *testing.T) {
	cli, root, out := backgroundFlowCLI(t)
	flow := seedMockFlow(t, root, `{"mode":"replay","replay":"/mocks/a.har","unmatched":404,"strict":true,"pid":0}`, evUnmatched)
	_ = cli.runFlow(t.Context(), GlobalOptions{}, []string{flow})
	text := out.String()
	if !strings.HasPrefix(text, "fail code=network_mock_unmatched") {
		t.Fatalf("run did not fail on the mock:\n%s", text)
	}
	if !strings.Contains(text, "POST https://api.example.com/new") {
		t.Fatalf("the fail line does not name the request:\n%s", text)
	}
}

func TestRunFlowPrintsTheMockCountersOnItsResultLine(t *testing.T) {
	cli, root, out := backgroundFlowCLI(t)
	flow := seedMockFlow(t, root, `{"mode":"replay","replay":"/mocks/a.har","unmatched":404,"pid":0}`, evReplayed, evUnmatched)
	if err := cli.runFlow(t.Context(), GlobalOptions{}, []string{flow}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	text := out.String()
	if !strings.Contains(text, "mock_replayed=1") || !strings.Contains(text, "mock_unmatched=1") || !strings.HasPrefix(text, "ok") {
		t.Fatalf("result line = %s", text)
	}
}

// seedMockFlow is a flow whose only step leaves its run as a started mock
// would (state and events, no process), so runFlow's end has one to finish.
func seedMockFlow(t *testing.T, root, state string, events ...string) string {
	t.Helper()
	dir := filepath.Join(root, "seed")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(strings.Join(events, "\n")+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "state.json"), []byte(state), 0o644)
	script := `cp "` + filepath.Join(dir, "events.jsonl") + `" "$MAV_RUN_DIR/network-mock.jsonl"` + "\n" +
		`sed "s|\"pid\":0|\"pid\":0,\"events\":\"$MAV_RUN_DIR/network-mock.jsonl\"|" "` + filepath.Join(dir, "state.json") + `" > "$MAV_RUN_DIR/network-mock-state.json"` + "\n"
	_ = os.WriteFile(filepath.Join(dir, "seed.sh"), []byte(script), 0o755)
	return writeFlow(t, root, "name: seeded\nsteps:\n  - exec: { cmd: \"sh "+filepath.Join(dir, "seed.sh")+"\" }\n")
}

func TestReportCarriesTheNetworkMockSection(t *testing.T) {
	run := mockTestRun(t)
	seedNetworkMock(t, run, networkMockState{Mode: "replay", Replay: "/mocks/a.har", Unmatched: 404}, evReplayed, evUnmatched)
	if _, err := (CLI{}).stopNetworkMock(run, true); err != nil {
		t.Fatal(err)
	}
	path, err := GenerateReport(run)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	if !strings.Contains(text, `"network_mock"`) || !strings.Contains(text, `"unmatched": 1`) || !strings.Contains(text, "Network mock had requests with no recording") {
		t.Fatalf("report.json = %s", text)
	}
}

func TestParseRecordMocksFlag(t *testing.T) {
	t.Setenv("MAV_RECORD_MOCKS", "")
	cases := []struct {
		name    string
		env     string
		args    []string
		want    string
		wantErr bool
	}{
		{name: "none", args: []string{"--skip-build"}, want: ""},
		{name: "bare flag", args: []string{"--record-mocks"}, want: "all"},
		{name: "bare before flag", args: []string{"--record-mocks", "--skip-build"}, want: "all"},
		{name: "equals missing", args: []string{"--record-mocks=missing"}, want: "missing"},
		{name: "space none", args: []string{"--record-mocks", "none"}, want: "none"},
		{name: "env 1", env: "1", args: nil, want: "all"},
		{name: "env missing", env: "missing", args: nil, want: "missing"},
		{name: "flag overrides env", env: "all", args: []string{"--record-mocks=none"}, want: "none"},
		{name: "invalid flag", args: []string{"--record-mocks=bogus"}, wantErr: true},
		{name: "invalid env", env: "bogus", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MAV_RECORD_MOCKS", tc.env)
			got, err := parseRecordMocksFlag(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got mode %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseNetworkMockParamsSnapshotModeAndOverrides(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.har")
	missing := filepath.Join(dir, "missing.har")
	_ = os.WriteFile(existing, []byte("{}"), 0o644)

	// file: defaults to replay, tolerating replay options when switched to record.
	opts, _, err := parseNetworkMockParamsWithOverride(map[string]string{
		"file":         existing,
		"strict":       "true",
		"ignoreParams": "ts,nonce",
		"hosts":        "*.Wallapop.com, api.wallapop.com",
		"ignoreHosts":  "*.braze.com",
	}, "")
	if err != nil {
		t.Fatalf("default replay: %v", err)
	}
	if opts.Mode != "replay" || opts.Replay != existing || !opts.Strict || strings.Join(opts.Hosts, ",") != "*.wallapop.com,api.wallapop.com" || strings.Join(opts.IgnoreHosts, ",") != "*.braze.com" {
		t.Fatalf("opts = %+v", opts)
	}

	// file: + record: true records and tolerates strict/ignoreParams/matchBody/unmatched.
	opts, _, err = parseNetworkMockParamsWithOverride(map[string]string{
		"file":         missing,
		"record":       "true",
		"strict":       "true",
		"matchBody":    "true",
		"ignoreParams": "ts",
		"unmatched":    "503",
	}, "")
	if err != nil {
		t.Fatalf("snapshot record: %v", err)
	}
	if opts.Mode != "record" || opts.Record != missing || opts.Replay != "" {
		t.Fatalf("opts = %+v", opts)
	}

	// record: missing records when file does not exist, replays when it does.
	opts, _, err = parseNetworkMockParamsWithOverride(map[string]string{"file": missing, "record": "missing", "strict": "true"}, "")
	if err != nil || opts.Mode != "record" || opts.Record != missing {
		t.Fatalf("missing->record: opts=%+v err=%v", opts, err)
	}
	opts, _, err = parseNetworkMockParamsWithOverride(map[string]string{"file": existing, "record": "missing", "strict": "true"}, "")
	if err != nil || opts.Mode != "replay" || opts.Replay != existing {
		t.Fatalf("existing->replay: opts=%+v err=%v", opts, err)
	}

	// --record-mocks=all forces record even when record: false (or legacy replay:).
	opts, _, err = parseNetworkMockParamsWithOverride(map[string]string{"file": existing, "record": "false", "strict": "true"}, "all")
	if err != nil || opts.Mode != "record" || opts.Record != existing {
		t.Fatalf("override all on file: opts=%+v err=%v", opts, err)
	}
	opts, _, err = parseNetworkMockParamsWithOverride(map[string]string{"replay": existing, "strict": "true"}, "all")
	if err != nil || opts.Mode != "record" || opts.Record != existing {
		t.Fatalf("override all on legacy replay: opts=%+v err=%v", opts, err)
	}
	// --record-mocks=none forces replay even when record: true.
	opts, _, err = parseNetworkMockParamsWithOverride(map[string]string{"file": existing, "record": "true"}, "none")
	if err != nil || opts.Mode != "replay" || opts.Replay != existing {
		t.Fatalf("override none: opts=%+v err=%v", opts, err)
	}
	// Errors.
	if _, _, err := parseNetworkMockParamsWithOverride(map[string]string{"file": existing, "replay": existing}, ""); err == nil || err.Error() != "network_mock_mode_conflict" {
		t.Fatalf("file+replay err = %v", err)
	}
	if _, _, err := parseNetworkMockParamsWithOverride(map[string]string{"file": existing, "record": "sometimes"}, ""); err == nil || err.Error() != "network_mock_record_mode_invalid" {
		t.Fatalf("bad record mode err = %v", err)
	}
}

func TestFlowParsesAndLintsNetworkMockSnapshotForm(t *testing.T) {
	dir := t.TempDir()
	har := filepath.Join(dir, "mocks", "search.har")
	_ = os.MkdirAll(filepath.Dir(har), 0o755)
	_ = os.WriteFile(har, []byte("{}"), 0o644)

	flowPath := filepath.Join(dir, "flow.yaml")
	body := "name: snap\nsteps:\n" +
		"  - network.mock:\n" +
		"      file: mocks/search.har\n" +
		"      record: false\n" +
		"      strict: true\n" +
		"      ignoreParams: [ts, nonce]\n" +
		"      hosts: [\"*.wallapop.com\"]\n" +
		"      ignoreHosts: [\"*.braze.com\"]\n"
	if err := os.WriteFile(flowPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	flow, err := LoadFlow(flowPath)
	if err != nil {
		t.Fatal(err)
	}
	p := flow.Steps[0].Params
	if p["file"] != har || p["record"] != "false" || p["hosts"] != "*.wallapop.com" || p["ignoreHosts"] != "*.braze.com" {
		t.Fatalf("params = %v", p)
	}
	sim := DefaultConfig(t.TempDir())
	if codes := lintCodes(t, body, sim); len(codes) == 0 {
		// Relative path in lintCodes points to a different temp dir; test with abs path below.
	}
	validAbs := "name: snap\nsteps:\n  - network.mock: { file: " + har + ", record: false, strict: true, hosts: [\"*.wallapop.com\"] }\n"
	if codes := lintCodes(t, validAbs, sim); len(codes) != 0 {
		t.Fatalf("valid snapshot replay had lint errors: %v", codes)
	}
	validRecord := "name: snap\nsteps:\n  - network.mock: { file: " + har + ".new, record: true, strict: true, ignoreParams: [ts] }\n"
	if codes := lintCodes(t, validRecord, sim); len(codes) != 0 {
		t.Fatalf("valid snapshot record had lint errors: %v", codes)
	}
	validMissing := "name: snap\nsteps:\n  - network.mock: { file: " + har + ".new, record: missing, strict: true }\n"
	if codes := lintCodes(t, validMissing, sim); len(codes) != 0 {
		t.Fatalf("valid snapshot missing had lint errors: %v", codes)
	}
	missingReplay := "name: snap\nsteps:\n  - network.mock: { file: " + har + ".nope, record: false }\n"
	if codes := lintCodes(t, missingReplay, sim); !codes["network_mock_replay_missing"] {
		t.Fatalf("expected network_mock_replay_missing, got %v", codes)
	}
}

func TestFilterRecordedHAREntriesByHosts(t *testing.T) {
	har := filepath.Join(t.TempDir(), "rec.har")
	content := `{"log":{"entries":[
		{"request":{"url":"https://api.wallapop.com/api/v3/search?q=bike"},"response":{"status":200}},
		{"request":{"url":"https://cdn.wallapop.com/img/1.jpg"},"response":{"status":0}},
		{"request":{"url":"https://sdk.iad-01.braze.com/api/v3/data"},"response":{"status":200}},
		{"request":{"url":"https://analytics.adjust.com/event"},"response":{"status":200}}
	]}}`
	if err := os.WriteFile(har, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	kept, droppedIncomplete, droppedIgnored, err := filterRecordedHAREntries(har, []string{"*.wallapop.com"}, []string{"cdn.wallapop.com"})
	if err != nil {
		t.Fatal(err)
	}
	if kept != 1 || droppedIncomplete != 1 || droppedIgnored != 2 {
		t.Fatalf("kept=%d incomplete=%d ignored=%d", kept, droppedIncomplete, droppedIgnored)
	}
	data, _ := os.ReadFile(har)
	text := string(data)
	if !strings.Contains(text, "api.wallapop.com") || strings.Contains(text, "braze.com") || strings.Contains(text, "adjust.com") || strings.Contains(text, "cdn.wallapop.com") {
		t.Fatalf("filtered HAR = %s", text)
	}
}

func TestStopNetworkMockStrictReplayAllowsIgnoredHosts(t *testing.T) {
	run := mockTestRun(t)
	evIgnored := `{"event":"request","type":"ignored","method":"POST","url":"https://sdk.braze.com/data","status":404,"reached_server":false}`
	seedNetworkMock(t, run, networkMockState{Mode: "replay", Replay: "/mocks/a.har", Unmatched: 404, Strict: true}, evReplayed, evIgnored)
	fields, err := CLI{}.stopNetworkMock(run, true)
	if err != nil {
		t.Fatalf("strict replay with ignored host failed: %v %v", err, fields)
	}
	if fields["mock_replayed"] != "1" || fields["mock_unmatched"] != "0" || fields["mock_ignored"] != "1" {
		t.Fatalf("fields = %v", fields)
	}
}
