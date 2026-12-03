package mav

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadParityFlow(t *testing.T, body string) (Flow, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "flow.yaml")
	if err := os.WriteFile(path, []byte("name: parity\nsteps:\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return loadFlow(path, nil, nil, false)
}

func TestWaitAcceptsTextPredicatesDirectly(t *testing.T) {
	flow, err := loadParityFlow(t, "  - wait: { textRegex: \"^Order #\\\\d+\", timeout: 3s }\n  - assert: { textStartsWith: Hello }\n  - wait: { textContains: Done, valueContains: ok }\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := flow.Steps[0].Where.TextRegex; got != `^Order #\d+` {
		t.Fatalf("textRegex = %q", got)
	}
	if flow.Steps[0].Params["timeout"] != "3s" {
		t.Fatalf("timeout lost: %v", flow.Steps[0].Params)
	}
	if flow.Steps[1].Where.TextStartsWith != "Hello" {
		t.Fatalf("textStartsWith = %q", flow.Steps[1].Where.TextStartsWith)
	}
	if w := flow.Steps[2].Where; w.TextContains != "Done" || w.ValueContains != "ok" {
		t.Fatalf("where = %+v", w)
	}
	if issues := lintFlow(flow, Config{}); len(issues) != 0 {
		for _, i := range issues {
			if i.Code == "wait_target_missing" {
				t.Fatalf("lint rejected a shorthand wait: %+v", i)
			}
		}
	}
}

func TestPressKeyShorthands(t *testing.T) {
	flow, err := loadParityFlow(t, "  - press: enter\n  - press: backspace\n  - press: tab\n  - press: home\n")
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{40, 42, 43} {
		step := flow.Steps[i]
		if step.Action != "automation" || step.Automation.Command != "key" || step.Automation.Options["code"] != want {
			t.Fatalf("step %d = %+v", i, step)
		}
	}
	if s := flow.Steps[3]; s.Action != "press" || s.Params["button"] != "home" {
		t.Fatalf("hardware press = %+v", s)
	}
}

func TestEraseCharacters(t *testing.T) {
	flow, err := loadParityFlow(t, "  - erase: { characters: 3 }\n")
	if err != nil {
		t.Fatal(err)
	}
	step := flow.Steps[0]
	codes, _ := step.Automation.Options["codes"].([]int)
	if step.Automation.Command != "keySequence" || len(codes) != 3 || codes[0] != 42 {
		t.Fatalf("step = %+v", step.Automation)
	}
	for _, body := range []string{"  - erase: { characters: 0 }\n", "  - erase: { characters: abc }\n", "  - erase: { characters: 2, id: field }\n"} {
		if _, err := loadParityFlow(t, body); err == nil || !strings.Contains(err.Error(), "erase_characters") {
			t.Fatalf("%q: err = %v", body, err)
		}
	}
	// A plain erase keeps its old meaning.
	if flow, err := loadParityFlow(t, "  - erase: { focused: true }\n"); err != nil || flow.Steps[0].Action != "erase" {
		t.Fatalf("plain erase changed: %v %+v", err, flow.Steps)
	}
}
