package network

import (
	"strings"
	"testing"
)

func baseMockSpec(mode MockMode) MockSpec {
	return MockSpec{
		Mode:         mode,
		LocalPattern: "/sims/ABC/data/Containers/Bundle/Application/",
		HARPath:      "/run/out.har",
		AddonPath:    "/run/addon.py",
		EventsPath:   "/run/events.jsonl",
		ReadyPath:    "/run/ready",
	}
}

// setValues collects every `--set key=value` mitmdump gets, in order.
func setValues(args []string) map[string][]string {
	out := map[string][]string{}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--set" {
			key, value, _ := strings.Cut(args[i+1], "=")
			out[key] = append(out[key], value)
		}
	}
	return out
}

func flagValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func TestMockArgsRecordUsesLocalModeAndWritesTheHAR(t *testing.T) {
	args, err := MockArgs(baseMockSpec(MockRecord))
	if err != nil {
		t.Fatal(err)
	}
	if got := flagValue(args, "--mode"); got != "local:/sims/ABC/data/Containers/Bundle/Application/" {
		t.Fatalf("--mode = %q", got)
	}
	sets := setValues(args)
	if got := sets["hardump"]; len(got) != 1 || got[0] != "/run/out.har" {
		t.Fatalf("hardump = %v", got)
	}
	if got := sets["http3"]; len(got) != 1 || got[0] != "false" {
		t.Fatalf("http3 = %v", got)
	}
	if flagValue(args, "-s") != "/run/addon.py" || sets["mav_mock_events"][0] != "/run/events.jsonl" || sets["mav_mock_ready"][0] != "/run/ready" {
		t.Fatalf("addon options missing: %v", args)
	}
	if flagValue(args, "--server-replay") != "" || len(sets["server_replay_extra"]) > 0 {
		t.Fatalf("a recording must not replay: %v", args)
	}
}

func TestMockArgsReplayIsHermeticByDefault(t *testing.T) {
	spec := baseMockSpec(MockReplay)
	spec.ReplayPath = "/mocks/search.har"
	args, err := MockArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := flagValue(args, "--server-replay"); got != "/mocks/search.har" {
		t.Fatalf("--server-replay = %q", got)
	}
	sets := setValues(args)
	want := map[string]string{
		"server_replay_extra":          "404",
		"server_replay_reuse":          "true",
		"server_replay_ignore_content": "true",
		"connection_strategy":          "lazy",
		"upstream_cert":                "false",
		"http3":                        "false",
		"hardump":                      "/run/out.har",
	}
	for key, value := range want {
		if got := sets[key]; len(got) != 1 || got[0] != value {
			t.Errorf("%s = %v, want %s", key, got, value)
		}
	}
	if len(sets["server_replay_ignore_params"]) != 0 {
		t.Errorf("no ignoreParams given, got %v", sets["server_replay_ignore_params"])
	}
}

func TestMockArgsReplayUnmatchedStatus(t *testing.T) {
	spec := baseMockSpec(MockReplay)
	spec.ReplayPath = "/mocks/a.har"
	spec.Unmatched = 503
	args, err := MockArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := setValues(args)["server_replay_extra"]; len(got) != 1 || got[0] != "503" {
		t.Fatalf("server_replay_extra = %v", got)
	}
	for _, bad := range []int{99, 600, -1} {
		spec.Unmatched = bad
		if _, err := MockArgs(spec); err == nil {
			t.Errorf("unmatched %d accepted", bad)
		}
	}
}

func TestMockArgsReplayMatchBody(t *testing.T) {
	spec := baseMockSpec(MockReplay)
	spec.ReplayPath = "/mocks/a.har"
	spec.MatchBody = true
	args, err := MockArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := setValues(args)["server_replay_ignore_content"]; len(got) != 1 || got[0] != "false" {
		t.Fatalf("server_replay_ignore_content = %v", got)
	}
}

func TestMockArgsReplayIgnoreParams(t *testing.T) {
	spec := baseMockSpec(MockReplay)
	spec.ReplayPath = "/mocks/a.har"
	spec.IgnoreParams = []string{"ts", " nonce ", ""}
	args, err := MockArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	got := setValues(args)["server_replay_ignore_params"]
	if strings.Join(got, ",") != "ts,nonce" {
		t.Fatalf("server_replay_ignore_params = %v", got)
	}
}

func TestMockArgsRegularModeForTests(t *testing.T) {
	spec := baseMockSpec(MockRecord)
	spec.LocalPattern = ""
	spec.ListenPort = 18080
	args, err := MockArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	if flagValue(args, "--mode") != "" || flagValue(args, "--listen-port") != "18080" || flagValue(args, "--listen-host") != "127.0.0.1" {
		t.Fatalf("regular mode args = %v", args)
	}
}

func TestMockArgsRejectsIncompleteSpecs(t *testing.T) {
	cases := map[string]func(*MockSpec){
		"no mode":             func(s *MockSpec) { s.Mode = "" },
		"replay without file": func(s *MockSpec) { s.Mode = MockReplay },
		"record with replay options": func(s *MockSpec) {
			s.MatchBody = true
		},
		"no interception": func(s *MockSpec) { s.LocalPattern = "" },
		"no har":          func(s *MockSpec) { s.HARPath = "" },
		"no addon":        func(s *MockSpec) { s.AddonPath = "" },
	}
	for name, mutate := range cases {
		spec := baseMockSpec(MockRecord)
		mutate(&spec)
		if _, err := MockArgs(spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMockArgsHostFiltersAndUnmatchedOption(t *testing.T) {
	rec := baseMockSpec(MockRecord)
	rec.Hosts = []string{"*.wallapop.com", "api.wallapop.com"}
	rec.IgnoreHosts = []string{"*.braze.com"}
	recArgs, err := MockArgs(rec)
	if err != nil {
		t.Fatal(err)
	}
	recSets := setValues(recArgs)
	if got := strings.Join(recSets["mav_mock_hosts"], ","); got != "*.wallapop.com,api.wallapop.com" {
		t.Fatalf("record mav_mock_hosts = %q", got)
	}
	if got := strings.Join(recSets["mav_mock_ignore_hosts"], ","); got != "*.braze.com" {
		t.Fatalf("record mav_mock_ignore_hosts = %q", got)
	}

	rep := baseMockSpec(MockReplay)
	rep.ReplayPath = "/mocks/a.har"
	rep.Unmatched = 503
	rep.Hosts = []string{"*.wallapop.com"}
	repArgs, err := MockArgs(rep)
	if err != nil {
		t.Fatal(err)
	}
	repSets := setValues(repArgs)
	if got := strings.Join(repSets["mav_mock_hosts"], ","); got != "*.wallapop.com" {
		t.Fatalf("replay mav_mock_hosts = %q", got)
	}
	if got := strings.Join(repSets["mav_mock_unmatched"], ","); got != "503" {
		t.Fatalf("replay mav_mock_unmatched = %q", got)
	}
}
