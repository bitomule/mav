package mav

import (
	"bytes"
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSuiteFlowSelected(t *testing.T) {
	cases := []struct {
		name                   string
		tags, include, exclude []string
		want                   bool
	}{
		{"no filters selects untagged", nil, nil, nil, true},
		{"no filters selects tagged", []string{"smoke"}, nil, nil, true},
		{"include matches any tag", []string{"smoke", "fast"}, []string{"fast", "slow"}, nil, true},
		{"include with no match filters out", []string{"fast"}, []string{"smoke"}, nil, false},
		{"include filters out untagged", nil, []string{"smoke"}, nil, false},
		{"exclude removes", []string{"smoke", "flaky"}, nil, []string{"flaky"}, false},
		{"exclude wins over include", []string{"smoke", "flaky"}, []string{"smoke"}, []string{"flaky"}, false},
		{"exclude of absent tag keeps", []string{"smoke"}, []string{"smoke"}, []string{"flaky"}, true},
		{"exclude keeps untagged", nil, nil, []string{"flaky"}, true},
		{"tags are case sensitive", []string{"Smoke"}, []string{"smoke"}, nil, false},
	}
	for _, tc := range cases {
		if got := suiteFlowSelected(tc.tags, tc.include, tc.exclude); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestParseFlowTags(t *testing.T) {
	flow, err := ParseFlow([]byte("name: x\ntags: [smoke, \" fast \", smoke]\nsteps:\n  - sleep: 1ms\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"smoke", "fast"}; !reflect.DeepEqual(flow.Tags, want) {
		t.Fatalf("tags = %v, want %v (trimmed, deduplicated, order kept)", flow.Tags, want)
	}
	for _, bad := range []string{`tags: ["a,b"]`, "tags: [\"a b\"]", "tags: [\"\"]", "tags: smoke", "tags: [[a]]"} {
		if _, err := ParseFlow([]byte("name: x\n" + bad + "\nsteps:\n  - sleep: 1ms\n")); err == nil {
			t.Errorf("%s: want a parse error", bad)
		}
	}
	// A flow without tags is unchanged.
	flow, err = ParseFlow([]byte("steps:\n  - sleep: 1ms\n"))
	if err != nil || len(flow.Tags) != 0 {
		t.Fatalf("untagged flow: %v %v", flow.Tags, err)
	}
}

func TestParseSuiteArgs(t *testing.T) {
	parsed, err := parseSuiteArgs([]string{"flows/", "extra.yaml", "--include-tags", "a,b", "--include-tags=c", "--exclude-tags", "flaky",
		"--continue-on-failure", "--junit=out/r.xml", "--param", "k=v=w", "--skip-build", "--target", "udid"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(parsed.Paths, []string{"flows/", "extra.yaml"}) ||
		!reflect.DeepEqual(parsed.IncludeTags, []string{"a", "b", "c"}) ||
		!reflect.DeepEqual(parsed.ExcludeTags, []string{"flaky"}) ||
		!parsed.ContinueOnFailure || parsed.JUnit != "out/r.xml" ||
		parsed.Params["k"] != "v=w" ||
		!reflect.DeepEqual(parsed.Passthrough, []string{"--skip-build", "--target", "udid"}) {
		t.Fatalf("unexpected parse: %+v", parsed)
	}
	for _, bad := range [][]string{
		{"flows/", "--run", "abc"},
		{"flows/", "--include-tags"},
		{"flows/", "--include-tags", "a,,b"},
		{"flows/", "--junit"},
		{"flows/", "--param", "novalue"},
	} {
		if _, err := parseSuiteArgs(bad); err == nil {
			t.Errorf("%v: want an error", bad)
		}
	}
}

func TestIsSuiteInvocation(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.yaml")
	if err := os.WriteFile(file, []byte("steps:\n  - sleep: 1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{file}, false},
		{[]string{file, "--param", "a=b", "--skip-build"}, false},
		{[]string{file, "--target", "x"}, false},
		{[]string{dir}, true},
		{[]string{file, "--junit", "r.xml"}, true},
		{[]string{file, "--include-tags=smoke"}, true},
		{[]string{file, "--continue-on-failure"}, true},
		{[]string{file, file}, true},
		{[]string{"--skip-build"}, false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := isSuiteInvocation(tc.args); got != tc.want {
			t.Errorf("%v: got %v want %v", tc.args, got, tc.want)
		}
	}
}

// suiteProject lays out a project with flows that need no simulator: a
// `sleep` flow passes, a `tap` against a target that does not exist fails.
func suiteProject(t *testing.T, files map[string]string) *CLI {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Each flow runs in a child process: this very test binary, as mav.
	t.Setenv("MAV_TEST_CHILD", "1")
	t.Setenv("MAV_TARGET_UDID", "00000000-0000-0000-0000-000000000000")
	return &CLI{Runner: ExecRunner{}, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Root: root}
}

const (
	passingFlow = "name: %s\ntags: [%s]\nsteps:\n  - sleep: 1ms\n"
	failingFlow = "name: %s\ntags: [%s]\nsteps:\n  - sleep: 1ms\n  - tap: { id: does_not_exist }\n"
)

func suiteFlow(format, name, tags string) string {
	out := strings.Replace(format, "%s", name, 1)
	return strings.Replace(out, "%s", tags, 1)
}

type junitDoc struct {
	XMLName  xml.Name `xml:"testsuites"`
	Tests    int      `xml:"tests,attr"`
	Failures int      `xml:"failures,attr"`
	Errors   int      `xml:"errors,attr"`
	Skipped  int      `xml:"skipped,attr"`
	Suites   []struct {
		Name      string `xml:"name,attr"`
		Tests     int    `xml:"tests,attr"`
		Failures  int    `xml:"failures,attr"`
		Errors    int    `xml:"errors,attr"`
		Skipped   int    `xml:"skipped,attr"`
		Timestamp string `xml:"timestamp,attr"`
		Cases     []struct {
			Name      string `xml:"name,attr"`
			Classname string `xml:"classname,attr"`
			File      string `xml:"file,attr"`
			Time      string `xml:"time,attr"`
			Failure   *struct {
				Message string `xml:"message,attr"`
				Type    string `xml:"type,attr"`
				Text    string `xml:",chardata"`
			} `xml:"failure"`
			Error *struct {
				Message string `xml:"message,attr"`
				Type    string `xml:"type,attr"`
			} `xml:"error"`
			Skipped *struct {
				Message string `xml:"message,attr"`
			} `xml:"skipped"`
		} `xml:"testcase"`
	} `xml:"testsuite"`
}

// readJUnit parses the report the way a CI parser does and enforces the
// invariants every one of them relies on: the declared counts match the
// elements, a case carries at most one status child, times are numbers.
func readJUnit(t *testing.T, path string) junitDoc {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), `<?xml version="1.0" encoding="UTF-8"?>`) {
		t.Fatalf("missing XML declaration: %.80s", data)
	}
	var doc junitDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("report is not well-formed XML: %v\n%s", err, data)
	}
	var tests, failures, errs, skipped int
	for _, suite := range doc.Suites {
		var sf, se, ss int
		for _, tc := range suite.Cases {
			children := 0
			if tc.Failure != nil {
				sf++
				children++
			}
			if tc.Error != nil {
				se++
				children++
			}
			if tc.Skipped != nil {
				ss++
				children++
			}
			if children > 1 {
				t.Errorf("%s has %d status children", tc.Name, children)
			}
			if tc.Name == "" || tc.Classname == "" || tc.Time == "" {
				t.Errorf("testcase missing name/classname/time: %+v", tc)
			}
			if _, err := time.ParseDuration(tc.Time + "s"); err != nil {
				t.Errorf("time %q is not a number of seconds", tc.Time)
			}
		}
		if suite.Tests != len(suite.Cases) || suite.Failures != sf || suite.Errors != se || suite.Skipped != ss {
			t.Errorf("testsuite counts disagree with its cases: %+v (cases=%d f=%d e=%d s=%d)", suite, len(suite.Cases), sf, se, ss)
		}
		if _, err := time.Parse("2006-01-02T15:04:05", suite.Timestamp); err != nil {
			t.Errorf("timestamp %q is not ISO 8601", suite.Timestamp)
		}
		tests += len(suite.Cases)
		failures += sf
		errs += se
		skipped += ss
	}
	if doc.Tests != tests || doc.Failures != failures || doc.Errors != errs || doc.Skipped != skipped {
		t.Errorf("testsuites counts disagree with its suites: %+v", doc)
	}
	return doc
}

func TestSuiteRunsFolderWithTagsAndJUnit(t *testing.T) {
	cli := suiteProject(t, map[string]string{
		"flows/login.yaml":        suiteFlow(passingFlow, "login", "smoke"),
		"flows/checkout/pay.yaml": suiteFlow(failingFlow, "pay", "smoke, regression"),
		"flows/flaky.yaml":        suiteFlow(failingFlow, "flaky_one", "smoke, flaky"),
		"flows/settings.yaml":     suiteFlow(passingFlow, "settings", "regression"),
		"flows/.hidden/skip.yaml": suiteFlow(failingFlow, "hidden", "smoke"),
	})
	report := filepath.Join(cli.Root, "reports", "junit.xml")
	err := cli.runSuite(context.Background(), GlobalOptions{}, []string{
		filepath.Join(cli.Root, "flows"), "--include-tags", "smoke", "--exclude-tags", "flaky",
		"--continue-on-failure", "--junit", report,
	})
	if err == nil {
		t.Fatal("a failing flow must fail the suite")
	}
	out := cli.Stdout.(*bytes.Buffer).String()
	for _, want := range []string{"fail ", "code=suite_failed", "total=2", "passed=1", "failed=1", "filtered=2", "junit=" + report} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q: %s", want, out)
		}
	}
	doc := readJUnit(t, report)
	if doc.Tests != 2 || doc.Failures != 1 || doc.Errors != 0 || doc.Skipped != 0 {
		t.Fatalf("counts = %+v", doc)
	}
	cases := doc.Suites[0].Cases
	// Lexical file order: checkout/pay.yaml sorts before login.yaml.
	if cases[0].Name != "pay" || cases[0].Classname != "flows.checkout.pay" || cases[0].Failure == nil ||
		cases[0].Failure.Type != "tap_failed" || !strings.Contains(cases[0].Failure.Text, "code=tap_failed") {
		t.Errorf("failing case = %+v", cases[0])
	}
	if cases[1].Name != "login" || cases[1].Failure != nil {
		t.Errorf("passing case = %+v", cases[1])
	}
	if !strings.Contains(cli.Stderr.(*bytes.Buffer).String(), "suite 2/2 PASS flows/login.yaml") {
		t.Errorf("progress missing: %s", cli.Stderr.(*bytes.Buffer).String())
	}
}

func TestSuiteStopsAtFirstFailureUnlessContinuing(t *testing.T) {
	cli := suiteProject(t, map[string]string{
		"a.yaml": suiteFlow(passingFlow, "a", "x"),
		"b.yaml": suiteFlow(failingFlow, "b", "x"),
		"c.yaml": suiteFlow(passingFlow, "c", "x"),
	})
	report := filepath.Join(cli.Root, "r.xml")
	if err := cli.runSuite(context.Background(), GlobalOptions{}, []string{cli.Root, "--junit", report}); err == nil {
		t.Fatal("suite should fail")
	}
	doc := readJUnit(t, report)
	if doc.Tests != 3 || doc.Failures != 1 || doc.Skipped != 1 {
		t.Fatalf("counts = %+v", doc)
	}
	last := doc.Suites[0].Cases[2]
	if last.Name != "c" || last.Skipped == nil || !strings.Contains(last.Skipped.Message, "--continue-on-failure") {
		t.Errorf("c must be reported skipped with the reason: %+v", last)
	}
}

func TestSuitePassingExitsClean(t *testing.T) {
	cli := suiteProject(t, map[string]string{
		"a.yaml": suiteFlow(passingFlow, "a", "x"),
		"b.yml":  suiteFlow(passingFlow, "b", "y"),
	})
	report := filepath.Join(cli.Root, "r.xml")
	if err := cli.runSuite(context.Background(), GlobalOptions{}, []string{cli.Root, "--junit", report}); err != nil {
		t.Fatalf("passing suite failed: %v\n%s", err, cli.Stdout)
	}
	if out := cli.Stdout.(*bytes.Buffer).String(); !strings.HasPrefix(out, "ok ") || !strings.Contains(out, "passed=2") {
		t.Errorf("stdout = %s", out)
	}
	if doc := readJUnit(t, report); doc.Tests != 2 || doc.Failures != 0 {
		t.Errorf("counts = %+v", doc)
	}
	// The suite directory records the same outcome for tools that are not CI.
	manifests, _ := filepath.Glob(filepath.Join(cli.Root, ".mav", "runs", "*", "suite.json"))
	if len(manifests) != 1 {
		t.Errorf("suite.json files = %v", manifests)
	}
}

func TestSuiteEmptySelectionFailsButStillWritesReport(t *testing.T) {
	cli := suiteProject(t, map[string]string{"a.yaml": suiteFlow(passingFlow, "a", "x")})
	report := filepath.Join(cli.Root, "r.xml")
	if err := cli.runSuite(context.Background(), GlobalOptions{}, []string{cli.Root, "--include-tags", "nope", "--junit", report}); err == nil {
		t.Fatal("a suite that selects nothing must not look green")
	}
	if out := cli.Stdout.(*bytes.Buffer).String(); !strings.Contains(out, "code=suite_empty") {
		t.Errorf("stdout = %s", out)
	}
	if doc := readJUnit(t, report); doc.Tests != 0 {
		t.Errorf("counts = %+v", doc)
	}
}

func TestSuiteReportsUnparseableFlowAsError(t *testing.T) {
	cli := suiteProject(t, map[string]string{
		"a.yaml":   suiteFlow(passingFlow, "a", "x"),
		"bad.yaml": "name: bad\nsteps: []\n",
	})
	report := filepath.Join(cli.Root, "r.xml")
	// A broken file cannot say its tags, so a tag filter does not hide it.
	err := cli.runSuite(context.Background(), GlobalOptions{}, []string{cli.Root, "--include-tags", "x", "--continue-on-failure", "--junit", report})
	if err == nil {
		t.Fatal("an invalid flow must fail the suite")
	}
	doc := readJUnit(t, report)
	if doc.Tests != 2 || doc.Errors != 1 || doc.Failures != 0 {
		t.Fatalf("counts = %+v", doc)
	}
	if bad := doc.Suites[0].Cases[1]; bad.Error == nil || bad.Error.Type != "flow_invalid" {
		t.Errorf("bad case = %+v", bad)
	}
}

func TestSuiteParamsReachOnlyFlowsThatDeclareThem(t *testing.T) {
	cli := suiteProject(t, map[string]string{
		"with.yaml":    "name: with\nparams:\n  who: {default: nobody}\nsteps:\n  - sleep: 1ms\n",
		"without.yaml": suiteFlow(passingFlow, "without", "x"),
	})
	if err := cli.runSuite(context.Background(), GlobalOptions{}, []string{cli.Root, "--param", "who=ana"}); err != nil {
		t.Fatalf("param declared by one flow must not break the others: %v\n%s", err, cli.Stdout)
	}
	cli.Stdout.(*bytes.Buffer).Reset()
	if err := cli.runSuite(context.Background(), GlobalOptions{}, []string{cli.Root, "--param", "typo=1"}); err == nil {
		t.Fatal("a param no flow declares must be refused")
	}
	if out := cli.Stdout.(*bytes.Buffer).String(); !strings.Contains(out, "param_unknown name=typo") {
		t.Errorf("stdout = %s", out)
	}
}

func TestJUnitIsWellFormedForHostileOutput(t *testing.T) {
	hostile := "fail code=x \x00\x1b[31m red </failure><testcase name=\"evil\"/> ]]> & \"quoted\" é 日本 \U0001F600"
	manifest := suiteManifest{
		Started: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Seconds: 1.5,
		Results: []suiteResult{
			{Path: "flows/a b.yaml", Name: "a <&> \"b\"", Status: "failed", Code: "x", Message: hostile, Output: hostile, Elapsed: 0.25},
			{Path: "flows/ok.yaml", Name: "ok", Status: "passed", Output: hostile, Elapsed: 0.1},
		},
	}
	path := filepath.Join(t.TempDir(), "r.xml")
	if err := writeJUnit(path, manifest); err != nil {
		t.Fatal(err)
	}
	doc := readJUnit(t, path)
	if len(doc.Suites[0].Cases) != 2 {
		t.Fatalf("injected markup must stay text: %+v", doc)
	}
	if got := doc.Suites[0].Cases[0].Name; got != `a <&> "b"` {
		t.Errorf("name round-trip = %q", got)
	}
	if got := doc.Suites[0].Cases[0].Failure.Text; !strings.Contains(got, "</failure><testcase") || strings.ContainsRune(got, 0) {
		t.Errorf("failure text = %q", got)
	}
}
