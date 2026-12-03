package mav

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRepeatStep(t *testing.T) {
	flow, err := ParseFlow([]byte(`steps:
  - repeat:
      times: 3
      do:
        - tap: { id: next }
        - delay: 100ms
  - repeat: { times: "${params.n}" }
    do:
      - tap: { id: more }
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(flow.Steps) != 2 {
		t.Fatalf("steps=%d", len(flow.Steps))
	}
	first := flow.Steps[0]
	if first.Action != "repeat" || first.Params["times"] != "3" || len(first.Do) != 2 || first.Do[0].Action != "tap" {
		t.Fatalf("first=%+v", first)
	}
	second := flow.Steps[1]
	if second.Action != "repeat" || second.Params["times"] != "${params.n}" || len(second.Do) != 1 {
		t.Fatalf("second=%+v", second)
	}
}

func TestParseRepeatStepRefusals(t *testing.T) {
	cases := map[string]struct {
		flow string
		want string
	}{
		"missing times":    {"steps:\n  - repeat: { do: [ { tap: { id: a } } ] }\n", "repeat_times_missing"},
		"zero":             {"steps:\n  - repeat: { times: 0, do: [ { tap: { id: a } } ] }\n", "repeat_times_invalid"},
		"negative":         {"steps:\n  - repeat: { times: -2, do: [ { tap: { id: a } } ] }\n", "repeat_times_invalid"},
		"not a number":     {"steps:\n  - repeat: { times: many, do: [ { tap: { id: a } } ] }\n", "repeat_times_invalid"},
		"over the cap":     {"steps:\n  - repeat: { times: 1001, do: [ { tap: { id: a } } ] }\n", "repeat_times_invalid"},
		"no do":            {"steps:\n  - repeat: { times: 2 }\n", "repeat_do_missing"},
		"empty do":         {"steps:\n  - repeat: { times: 2, do: [] }\n", "repeat_do_missing"},
		"exec child":       {"steps:\n  - repeat: { times: 2, do: [ { exec: { cmd: ls } } ] }\n", "repeat_child_unsupported action=exec"},
		"unknown field":    {"steps:\n  - repeat: { times: 2, until: x, do: [ { tap: { id: a } } ] }\n", "repeat_field_unknown field=until"},
		"unknown sibling":  {"steps:\n  - repeat: { times: 2 }\n    other: 1\n    do: [ { tap: { id: a } } ]\n", "repeat_field_unknown field=other"},
		"times not scalar": {"steps:\n  - repeat: 3\n    do: [ { tap: { id: a } } ]\n", "repeat_times_missing"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseFlow([]byte(tc.flow))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
		})
	}
}

func TestParseWhenComparisons(t *testing.T) {
	flow, err := ParseFlow([]byte(`steps:
  - when: { equals: ["${exec.item.exists}", "false"] }
    do:
      - tap: { id: create }
  - when:
      notEquals: ["${vars.mode}", "skip"]
      visible: { id: banner }
    do:
      - tap: { id: banner }
`))
	if err != nil {
		t.Fatal(err)
	}
	first := flow.Steps[0]
	if len(first.Compare) != 1 || first.Compare[0] != (FlowComparison{Op: "equals", Left: "${exec.item.exists}", Right: "false"}) {
		t.Fatalf("first=%+v", first.Compare)
	}
	second := flow.Steps[1]
	if len(second.Compare) != 1 || second.Compare[0].Op != "notEquals" || second.Params["id"] != "banner" {
		t.Fatalf("second=%+v params=%v", second.Compare, second.Params)
	}
}

func TestParseWhenComparisonRefusals(t *testing.T) {
	for name, flow := range map[string]string{
		"one value":    "steps:\n  - when: { equals: [a] }\n    do: [ { tap: { id: x } } ]\n",
		"three values": "steps:\n  - when: { notEquals: [a, b, c] }\n    do: [ { tap: { id: x } } ]\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseFlow([]byte(flow))
			if err == nil || !strings.Contains(err.Error(), "exactly two values") {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestLintAcceptsWhenWithOnlyAComparison(t *testing.T) {
	flow, err := ParseFlow([]byte(`steps:
  - when: { equals: ["${exec.item.exists}", "false"] }
    do:
      - tap: { id: create }
  - repeat: { times: 2, do: [ { tap: { id: a } } ] }
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, issue := range lintFlow(flow, DefaultConfig(t.TempDir())) {
		if issue.Severity == "error" {
			t.Fatalf("unexpected lint error: %+v", issue)
		}
	}
}

func TestFlowComparisonsHold(t *testing.T) {
	cases := []struct {
		name string
		in   []FlowComparison
		want bool
	}{
		{"none", nil, true},
		{"equal", []FlowComparison{{Op: "equals", Left: "a", Right: "a"}}, true},
		{"unequal", []FlowComparison{{Op: "equals", Left: "a", Right: "b"}}, false},
		{"not equal holds", []FlowComparison{{Op: "notEquals", Left: "a", Right: "b"}}, true},
		{"not equal fails", []FlowComparison{{Op: "notEquals", Left: "a", Right: "a"}}, false},
		{"all must hold", []FlowComparison{{Op: "equals", Left: "a", Right: "a"}, {Op: "notEquals", Left: "a", Right: "a"}}, false},
		{"case matters", []FlowComparison{{Op: "equals", Left: "False", Right: "false"}}, false},
	}
	for _, tc := range cases {
		if got := flowComparisonsHold(tc.in); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

// runControlFlow writes a flow into a fresh project and runs it, returning the
// pass/fail line and the step trail.
func runControlFlow(t *testing.T, flow string, shell bool) (string, []map[string]any) {
	t.Helper()
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.AllowShell = shell
	cfg.Tools = map[string]bool{"axe": true, "idb": true}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte(flow), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &sequenceRecordingRunner{
		tools: cfg.Tools,
		out:   map[string]string{"axe --output json describe-ui": `[]`},
		err: map[string]CommandResult{
			"axe --output json tap --tap-style physical --label Entendido": rejectedAXeTapFixture(),
		},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"run", flowPath}))
	run, err := LoadRun(root, "")
	if err != nil {
		t.Fatal(err)
	}
	// A flow that fails before any step finished leaves no trail at all.
	data, err := os.ReadFile(run.Commands)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var trail []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			continue
		}
		if _, isStep := record["action"]; isStep {
			trail = append(trail, record)
		}
	}
	return out.String(), trail
}

func trailActions(trail []map[string]any, action string) []map[string]any {
	var out []map[string]any
	for _, record := range trail {
		if record["action"] == action {
			out = append(out, record)
		}
	}
	return out
}

func TestRepeatRunsTheBlockTheCountedNumberOfTimes(t *testing.T) {
	got, trail := runControlFlow(t, "steps:\n  - repeat:\n      times: 3\n      do:\n        - delay: 1ms\n        - delay: 2ms\n", false)
	if !strings.Contains(got, "ok cmd=run") {
		t.Fatalf("got %q", got)
	}
	delays := trailActions(trail, "repeat.delay")
	if len(delays) != 6 {
		t.Fatalf("expected 6 child records (3 iterations x 2 steps), got %d: %v", len(delays), trail)
	}
	for i, want := range []string{"1", "1", "2", "2", "3", "3"} {
		if delays[i]["iteration"] != want {
			t.Fatalf("record %d iteration=%v want %s", i, delays[i]["iteration"], want)
		}
	}
	parent := trailActions(trail, "repeat")
	if len(parent) != 1 || parent[0]["iterations"] != "3" || parent[0]["executed"] != "6" || parent[0]["times"] != "3" {
		t.Fatalf("parent=%v", parent)
	}
}

func TestRepeatNestsAndMixesWithWhen(t *testing.T) {
	got, trail := runControlFlow(t, `steps:
  - repeat:
      times: 2
      do:
        - repeat:
            times: 3
            do:
              - delay: 1ms
`, false)
	if !strings.Contains(got, "ok cmd=run") {
		t.Fatalf("got %q", got)
	}
	if n := len(trailActions(trail, "repeat.repeat")); n != 2 {
		t.Fatalf("inner repeat records=%d", n)
	}
	// The inner repeat reports its children under its own action name, once per
	// outer iteration.
	if n := len(trailActions(trail, "repeat.delay")); n != 6 {
		t.Fatalf("delay records=%d", n)
	}
}

func TestRepeatTimesFromFlowParameter(t *testing.T) {
	flow := `params:
  n: { default: "2" }
steps:
  - repeat: { times: "${params.n}", do: [ { delay: 1ms } ] }
`
	got, trail := runControlFlow(t, flow, false)
	if !strings.Contains(got, "ok cmd=run") || len(trailActions(trail, "repeat.delay")) != 2 {
		t.Fatalf("got %q trail=%v", got, trail)
	}

	got, trail = runControlFlow(t, strings.Replace(flow, `"2"`, `"0"`, 1), false)
	if !strings.Contains(got, "ok cmd=run") || len(trailActions(trail, "repeat.delay")) != 0 {
		t.Fatalf("zero from a binding should run nothing: %q trail=%v", got, trail)
	}
	parent := trailActions(trail, "repeat")
	if len(parent) != 1 || parent[0]["iterations"] != "0" {
		t.Fatalf("parent=%v", parent)
	}

	got, _ = runControlFlow(t, strings.Replace(flow, `"2"`, `"lots"`, 1), false)
	if !strings.Contains(got, "fail code=repeat_times_invalid") {
		t.Fatalf("got %q", got)
	}
	got, _ = runControlFlow(t, strings.Replace(flow, `"2"`, `"5000"`, 1), false)
	if !strings.Contains(got, "fail code=repeat_times_invalid") {
		t.Fatalf("got %q", got)
	}
}

func TestRepeatStopsAtTheFirstFailingChild(t *testing.T) {
	got, trail := runControlFlow(t, `steps:
  - repeat:
      times: 3
      do:
        - delay: 1ms
        - wait: { text: "Never", timeout: 100ms }
`, false)
	if !strings.Contains(got, "fail code=") || !strings.Contains(got, "action=repeat") {
		t.Fatalf("got %q", got)
	}
	for _, want := range []string{"child_step=2", "child_action=wait", "iteration=1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	if n := len(trailActions(trail, "repeat.delay")); n != 1 {
		t.Fatalf("the failing first iteration should be the only one: delay records=%d", n)
	}
}

func TestRepeatCountsOptionalChildrenSkippedInEveryIteration(t *testing.T) {
	got, trail := runControlFlow(t, `steps:
  - repeat:
      times: 2
      do:
        - tap: { text: "Entendido", optional: true }
`, false)
	if !strings.Contains(got, "ok cmd=run") {
		t.Fatalf("got %q", got)
	}
	taps := trailActions(trail, "repeat.tap")
	if len(taps) != 2 {
		t.Fatalf("taps=%v", taps)
	}
	for _, tap := range taps {
		if tap["status"] != "skipped" {
			t.Fatalf("a skipped optional child must not be logged as done: %v", tap)
		}
	}
	parent := trailActions(trail, "repeat")
	if len(parent) != 1 || parent[0]["skipped_children"] != "2" || parent[0]["executed"] != "0" {
		t.Fatalf("parent=%v", parent)
	}
	// Run-level skipped counts top-level steps only; the repeat itself ran.
	if resultLineSkippedField(got) != "" {
		t.Fatalf("a skipped child leaked into the run-level skipped count: %q", got)
	}
}

const execItemFlow = `steps:
  - exec:
      cmd: "printf '{\"item\":{\"exists\":false,\"count\":2}}'"
      out: api
`

func TestWhenBranchesOnAnExecValue(t *testing.T) {
	got, trail := runControlFlow(t, execItemFlow+`  - when: { equals: ["${exec.api.item.exists}", "false"] }
    do:
      - delay: 1ms
  - when: { equals: ["${exec.api.item.exists}", "true"] }
    do:
      - delay: 2ms
  - when: { notEquals: ["${exec.api.item.count}", "5"] }
    do:
      - delay: 3ms
  - when: { notEquals: ["${exec.api.item.count}", "2"] }
    do:
      - delay: 4ms
`, true)
	if !strings.Contains(got, "ok cmd=run") {
		t.Fatalf("got %q", got)
	}
	var ran []string
	for _, record := range trailActions(trail, "when.delay") {
		ran = append(ran, record["duration"].(string))
	}
	if strings.Join(ran, ",") != "1ms,3ms" {
		t.Fatalf("branches that ran=%v, want [1ms 3ms]", ran)
	}
	matched := []string{}
	for _, record := range trailActions(trail, "when") {
		matched = append(matched, record["matched"].(string))
	}
	if strings.Join(matched, ",") != "true,false,true,false" {
		t.Fatalf("matched=%v", matched)
	}
}

func TestWhenComparisonNeverReadsTheScreen(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.AllowShell = true
	cfg.Tools = map[string]bool{"axe": true, "idb": true}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	flowPath := filepath.Join(root, "flow.yaml")
	flow := execItemFlow + "  - when: { equals: [\"${exec.api.item.exists}\", \"false\"] }\n    do:\n      - delay: 1ms\n"
	if err := os.WriteFile(flowPath, []byte(flow), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &sequenceRecordingRunner{tools: cfg.Tools}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"run", flowPath}); err != nil {
		t.Fatalf("err=%v out=%s", err, out.String())
	}
	for _, command := range runner.commands {
		if strings.Contains(command, "describe-ui") {
			t.Fatalf("a value-only when must not read the accessibility tree, ran %q", command)
		}
	}
}

func TestWhenComparisonAndScreenConditionBothHaveToHold(t *testing.T) {
	// The comparison holds but nothing on the (empty) screen matches, so the
	// block must not run.
	got, trail := runControlFlow(t, execItemFlow+`  - when:
      equals: ["${exec.api.item.exists}", "false"]
      visible: { text: "Nowhere" }
    do:
      - delay: 1ms
  - when:
      equals: ["${exec.api.item.exists}", "true"]
      visible: { text: "Nowhere" }
    do:
      - delay: 2ms
`, true)
	if !strings.Contains(got, "ok cmd=run") {
		t.Fatalf("got %q", got)
	}
	if n := len(trailActions(trail, "when.delay")); n != 0 {
		t.Fatalf("no block should have run, ran %d", n)
	}
}

func TestWhenComparisonOnAMissingBindingFailsLoudly(t *testing.T) {
	got, _ := runControlFlow(t, `steps:
  - when: { equals: ["${exec.nothing.item.exists}", "false"] }
    do:
      - delay: 1ms
`, true)
	if !strings.Contains(got, "exec_binding_missing name=nothing") {
		t.Fatalf("got %q", got)
	}
	got, _ = runControlFlow(t, execItemFlow+`  - when: { equals: ["${exec.api.item.nope}", "false"] }
    do:
      - delay: 1ms
`, true)
	if !strings.Contains(got, "exec_json_path_missing name=api path=item.nope") {
		t.Fatalf("got %q", got)
	}
}

func TestWhenComparisonCanBeInsideARepeat(t *testing.T) {
	got, trail := runControlFlow(t, execItemFlow+`  - repeat:
      times: 2
      do:
        - when: { equals: ["${exec.api.item.count}", "2"] }
          do:
            - delay: 1ms
`, true)
	if !strings.Contains(got, "ok cmd=run") {
		t.Fatalf("got %q", got)
	}
	if n := len(trailActions(trail, "repeat.when")); n != 2 {
		t.Fatalf("repeat.when records=%d", n)
	}
	if n := len(trailActions(trail, "when.delay")); n != 2 {
		t.Fatalf("when.delay records=%d", n)
	}
}
