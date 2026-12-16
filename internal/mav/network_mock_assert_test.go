package mav

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mockRequestLine(kind, method, url string) string {
	return `{"event":"request","type":"` + kind + `","method":"` + method + `","url":"` + url + `","status":200,"reached_server":false}`
}

func TestNetworkMockAssertURLMatching(t *testing.T) {
	const base = "https://api.example.com/api/v3/details"
	cases := []struct {
		rule    string
		request string
		want    bool
	}{
		{"/api/v3/details?item_hash=", base + "?item_hash=abc", false},
		{"/api/v3/details?item_hash=", base + "?item_hash=", true},
		{"/api/v3/details?item_hash", base + "?item_hash=abc", true},
		{"/api/v3/details?item_hash", base + "?other=1", false},
		{"/api/v3/details?item_hash=abc", base + "?lang=es&item_hash=abc", true},
		{"/api/v3/details?item_hash=abc", base + "?item_hash=abcd", false},
		{"/api/v3/details?item_hash=abc&lang=es", base + "?item_hash=abc", false},
		{"/api/v3/details", base + "?item_hash=abc", true},
		{"/api/v3/details", base + "/more", false},
		{"/api/v3", base, false},
		{"/search?q=a%20b", "https://api.example.com/search?q=a+b", true},
		{"https://api.example.com/api/v3/details", base, true},
		{"https://API.example.com/api/v3/details", base, true},
		{"https://other.example.com/api/v3/details", base, false},
		{"http://api.example.com/api/v3/details", base, false},
		{"https://api.example.com", "https://api.example.com/", true},
	}
	for _, tc := range cases {
		spec, problem := parseNetworkMockAssert(map[string]string{"url": tc.rule})
		if problem != nil {
			t.Fatalf("%s: %v", tc.rule, problem)
		}
		if got := spec.Matcher.matchesURL(tc.request); got != tc.want {
			t.Errorf("url %q against %q = %v, want %v", tc.rule, tc.request, got, tc.want)
		}
	}
}

func TestNetworkMockAssertRegexAndMethod(t *testing.T) {
	spec, problem := parseNetworkMockAssert(map[string]string{"urlRegex": `/details\?item_hash=[a-z]+`, "method": "get"})
	if problem != nil {
		t.Fatal(problem)
	}
	get := networkMockRequest{Method: "GET", URL: "https://api.example.com/details?item_hash=abc"}
	post := networkMockRequest{Method: "POST", URL: get.URL}
	empty := networkMockRequest{Method: "GET", URL: "https://api.example.com/details?item_hash="}
	if !spec.Matcher.matches(get) || spec.Matcher.matches(post) || spec.Matcher.matches(empty) {
		t.Fatalf("get=%v post=%v empty=%v", spec.Matcher.matches(get), spec.Matcher.matches(post), spec.Matcher.matches(empty))
	}
}

func TestParseNetworkMockAssertProblems(t *testing.T) {
	cases := map[string]struct {
		params map[string]string
		code   string
	}{
		"no url":         {map[string]string{}, "network_mock_assert_url_missing"},
		"both":           {map[string]string{"url": "/a", "urlRegex": "a"}, "network_mock_assert_url_conflict"},
		"relative":       {map[string]string{"url": "api/a"}, "network_mock_assert_url_invalid"},
		"bad regex":      {map[string]string{"urlRegex": "("}, "network_mock_assert_url_invalid"},
		"bad encoding":   {map[string]string{"url": "/a?k=%zz"}, "network_mock_assert_url_invalid"},
		"bad served":     {map[string]string{"url": "/a", "served": "yes"}, "network_mock_assert_served_invalid"},
		"bad timeout":    {map[string]string{"url": "/a", "timeout": "soon"}, "timeout_invalid"},
		"no scheme host": {map[string]string{"url": "//host/a"}, "network_mock_assert_url_invalid"},
	}
	for name, tc := range cases {
		_, problem := parseNetworkMockAssert(tc.params)
		if problem == nil || problem.Code != tc.code {
			t.Errorf("%s: problem = %v, want %s", name, problem, tc.code)
		}
	}
	spec, problem := parseNetworkMockAssert(map[string]string{"url": "/a"})
	if problem != nil || !spec.Served || spec.Timeout != networkMockAssertDefaultTimeout {
		t.Fatalf("defaults for served: true = %+v %v", spec, problem)
	}
	spec, problem = parseNetworkMockAssert(map[string]string{"url": "/a", "served": "false"})
	if problem != nil || spec.Served || spec.Timeout != 0 {
		t.Fatalf("defaults for served: false = %+v %v", spec, problem)
	}
}

func TestAssertNetworkMockServed(t *testing.T) {
	const details = "https://api.example.com/api/v3/details?item_hash=abc"
	cases := map[string]struct {
		params map[string]string
		events []string
		code   string
		field  string
		value  string
	}{
		"replayed passes": {
			params: map[string]string{"url": "/api/v3/details?item_hash=abc", "method": "GET", "timeout": "0s"},
			events: []string{mockRequestLine("replayed", "GET", details)},
			field:  "request", value: "GET " + details + " (replayed)",
		},
		"recorded counts as served": {
			params: map[string]string{"url": "/api/v3/details", "timeout": "0s"},
			events: []string{mockRequestLine("recorded", "GET", details)},
			field:  "matched", value: "1",
		},
		"unmatched is not served": {
			params: map[string]string{"url": "/api/v3/details?item_hash=abc", "timeout": "0s"},
			events: []string{mockRequestLine("unmatched", "GET", details)},
			code:   "network_mock_assert_failed", field: "seen", value: "GET " + details + " (unmatched)",
		},
		"other query is listed by path": {
			params: map[string]string{"url": "/api/v3/details?item_hash=", "timeout": "0s"},
			events: []string{mockRequestLine("replayed", "GET", details)},
			code:   "network_mock_assert_failed", field: "same_path", value: "GET " + details + " (replayed)",
		},
		"wrong method fails": {
			params: map[string]string{"url": "/api/v3/details", "method": "POST", "timeout": "0s"},
			events: []string{mockRequestLine("replayed", "GET", details)},
			code:   "network_mock_assert_failed", field: "matched", value: "0",
		},
		"not served passes with none": {
			params: map[string]string{"url": "/api/v3/details", "served": "false"},
			events: []string{mockRequestLine("replayed", "GET", "https://api.example.com/api/v3/other")},
			field:  "matched", value: "0",
		},
		"not served fails on unmatched": {
			params: map[string]string{"url": "/api/v3/details", "served": "false"},
			events: []string{mockRequestLine("unmatched", "GET", details)},
			code:   "network_mock_assert_failed", field: "seen", value: "GET " + details + " (unmatched)",
		},
		"not served fails on ignored": {
			params: map[string]string{"url": "/api/v3/details", "served": "false"},
			events: []string{mockRequestLine("ignored", "GET", details)},
			code:   "network_mock_assert_failed", field: "seen", value: "GET " + details + " (ignored)",
		},
	}
	for name, tc := range cases {
		run := mockTestRun(t)
		seedNetworkMock(t, run, networkMockState{Mode: "replay", Replay: "/mocks/a.har", Unmatched: 404}, tc.events...)
		fields, err := CLI{}.assertNetworkMock(t.Context(), run, tc.params)
		switch {
		case tc.code == "" && err != nil:
			t.Errorf("%s: err = %v fields = %v", name, err, fields)
		case tc.code != "" && (err == nil || err.Error() != tc.code):
			t.Errorf("%s: err = %v, want %s; fields = %v", name, err, tc.code, fields)
		case fields[tc.field] != tc.value:
			t.Errorf("%s: %s = %q, want %q; fields = %v", name, tc.field, fields[tc.field], tc.value, fields)
		}
	}
}

func TestAssertNetworkMockWithoutMock(t *testing.T) {
	_, err := CLI{}.assertNetworkMock(t.Context(), mockTestRun(t), map[string]string{"url": "/a"})
	if err == nil || err.Error() != "network_mock_assert_without_mock" {
		t.Fatalf("err = %v", err)
	}
}

// A replay answers at once, but the app sends the request some time after
// the tap that causes it: served: true has to wait for the line to land.
func TestAssertNetworkMockWaitsForTheRequest(t *testing.T) {
	run := mockTestRun(t)
	seedNetworkMock(t, run, networkMockState{Mode: "replay", Replay: "/mocks/a.har"}, evReplayed)
	events := filepath.Join(run.Dir, "network-mock.jsonl")
	go func() {
		time.Sleep(300 * time.Millisecond)
		file, err := os.OpenFile(events, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer file.Close()
		_, _ = file.WriteString(mockRequestLine("replayed", "GET", "https://api.example.com/late?id=1") + "\n")
	}()
	start := time.Now()
	fields, err := CLI{}.assertNetworkMock(t.Context(), run, map[string]string{"url": "/late?id=1", "timeout": "5s"})
	if err != nil {
		t.Fatalf("err = %v fields = %v", err, fields)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("took %s, it should pass as soon as the line lands", elapsed)
	}
	start = time.Now()
	_, err = CLI{}.assertNetworkMock(t.Context(), run, map[string]string{"url": "/never", "timeout": "300ms"})
	if err == nil || err.Error() != "network_mock_assert_failed" || time.Since(start) < 300*time.Millisecond {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
}

func TestFlowParsesAndLintsNetworkMockAssert(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "flow.yaml")
	body := "name: assert\nsteps:\n" +
		"  - network.mock: { replay: /abs/a.har }\n" +
		"  - network.mock.assert: { url: \"/api/v3/details?item_hash=abc\", method: GET, served: true, timeout: 2s }\n" +
		"  - network.mock.assert: { urlRegex: \"/other\", served: false }\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	flow, err := LoadFlow(path)
	if err != nil {
		t.Fatal(err)
	}
	got := flow.Steps[1].Params
	if flow.Steps[1].Action != "network.mock.assert" || got["url"] != "/api/v3/details?item_hash=abc" || got["method"] != "GET" || got["served"] != "true" || got["timeout"] != "2s" {
		t.Fatalf("step = %s %v", flow.Steps[1].Action, got)
	}
	if flow.Steps[2].Params["urlRegex"] != "/other" || flow.Steps[2].Params["served"] != "false" {
		t.Fatalf("step = %v", flow.Steps[2].Params)
	}

	sim := DefaultConfig(t.TempDir())
	har := filepath.Join(t.TempDir(), "a.har")
	_ = os.WriteFile(har, []byte("{}"), 0o644)
	mock := "  - network.mock: { replay: " + har + " }\n"
	for step, code := range map[string]string{
		"network.mock.assert: { method: GET }":            "network_mock_assert_url_missing",
		"network.mock.assert: { url: /a, urlRegex: a }":   "network_mock_assert_url_conflict",
		"network.mock.assert: { url: api/a }":             "network_mock_assert_url_invalid",
		"network.mock.assert: { urlRegex: \"(\" }":        "network_mock_assert_url_invalid",
		"network.mock.assert: { url: /a, served: maybe }": "network_mock_assert_served_invalid",
		"network.mock.assert: { url: /a, timeout: soon }": "timeout_invalid",
	} {
		if codes := lintCodes(t, "name: m\nsteps:\n"+mock+"  - "+step+"\n", sim); !codes[code] {
			t.Errorf("%s: codes = %v, want %s", step, codes, code)
		}
	}
	if codes := lintCodes(t, "name: m\nsteps:\n"+mock+"  - network.mock.assert: { url: /a, served: false }\n", sim); len(codes) != 0 {
		t.Errorf("a valid assert has lint errors: %v", codes)
	}
	warned := false
	for _, issue := range lintNetworkMockFlow(Flow{Steps: []FlowStep{{Action: "network.mock.assert", Params: map[string]string{"url": "/a"}}}}) {
		warned = warned || issue.Code == "network_mock_assert_without_mock"
	}
	if !warned {
		t.Error("an assert with no mock before it is not warned about")
	}
}

// The step runs inside mav run and is recorded like any other step: a pass
// in the run's step records, a failure in run.json and the fail line.
func TestRunFlowRecordsNetworkMockAssert(t *testing.T) {
	for _, tc := range []struct {
		assert string
		prefix string
		file   string
		record string
	}{
		{`{ url: "/items", method: GET, timeout: 0s }`, "ok", "commands.jsonl", `"action":"network.mock.assert"`},
		{`{ url: "/items", served: false }`, "fail code=network_mock_assert_failed", "run.json", `"action": "network.mock.assert"`},
	} {
		cli, root, out := backgroundFlowCLI(t)
		seedMockFlow(t, root, `{"mode":"replay","replay":"/mocks/a.har","unmatched":404,"pid":0}`, evReplayed)
		flow := writeFlow(t, root, "name: seeded\nsteps:\n"+
			"  - exec: { cmd: \"sh "+filepath.Join(root, "seed", "seed.sh")+"\" }\n"+
			"  - network.mock.assert: "+tc.assert+"\n")
		_ = cli.runFlow(t.Context(), GlobalOptions{}, []string{flow})
		text := out.String()
		if !strings.HasPrefix(text, tc.prefix) {
			t.Fatalf("%s: result = %s", tc.assert, text)
		}
		records, _ := filepath.Glob(filepath.Join(root, MavDir, "runs", "*", tc.file))
		found := false
		for _, path := range records {
			data, _ := os.ReadFile(path)
			found = found || strings.Contains(string(data), tc.record)
		}
		if !found {
			t.Fatalf("%s: no network.mock.assert record in %v", tc.assert, records)
		}
	}
}
