package mav

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bitomule/mav/internal/mav/drivers"
)

func TestParseTypeDelay(t *testing.T) {
	good := map[string]time.Duration{
		"100ms": 100 * time.Millisecond,
		"0.1s":  100 * time.Millisecond,
		"250":   250 * time.Millisecond,
		" 50ms": 50 * time.Millisecond,
		"0":     0,
		"1.5":   1500 * time.Microsecond,
	}
	for in, want := range good {
		got, err := parseTypeDelay(in)
		if err != nil || got != want {
			t.Errorf("parseTypeDelay(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "fast", "-5ms", "-1", "6s", "100s", "NaN"} {
		if got, err := parseTypeDelay(in); err == nil {
			t.Errorf("parseTypeDelay(%q) = %v; want an error", in, got)
		}
	}
}

func TestSplitTypeDelayFlag(t *testing.T) {
	cases := []struct {
		in      []string
		rest    []string
		value   string
		present bool
	}{
		{[]string{"hello"}, []string{"hello"}, "", false},
		{[]string{"hello", "--delay-per-char", "100ms"}, []string{"hello"}, "100ms", true},
		{[]string{"--delay-per-char=75ms", "hello", "--id", "q"}, []string{"hello", "--id", "q"}, "75ms", true},
		{[]string{"hello", "--delay-per-char"}, []string{"hello"}, "", true},
	}
	for _, tc := range cases {
		rest, value, present := splitTypeDelayFlag(tc.in)
		if !reflect.DeepEqual(rest, tc.rest) || value != tc.value || present != tc.present {
			t.Errorf("splitTypeDelayFlag(%v) = %v, %q, %v; want %v, %q, %v", tc.in, rest, value, present, tc.rest, tc.value, tc.present)
		}
	}
}

type recordingTypeDriver struct {
	portableTapDriver
	typed   []drivers.TextSpec
	events  []string
	failAt  int // 1-based call that fails; 0 never
	failErr error
}

func (d *recordingTypeDriver) Type(_ context.Context, _ drivers.Target, spec drivers.TextSpec) error {
	d.typed = append(d.typed, spec)
	d.events = append(d.events, "type:"+spec.Text)
	if d.failAt != 0 && len(d.typed) == d.failAt {
		return d.failErr
	}
	return nil
}

func TestTypeWithDelaySendsOneCharacterPerCallAndPausesBetween(t *testing.T) {
	d := &recordingTypeDriver{}
	wait := func(_ context.Context, delay time.Duration) error {
		d.events = append(d.events, "wait:"+delay.String())
		return nil
	}
	spec := drivers.TextSpec{Text: "abc", Selector: drivers.ElementSelector{ID: "search"}}
	sent, err := typeWithDelay(t.Context(), d, drivers.Target{}, spec, 100*time.Millisecond, wait)
	if err != nil || sent != 3 {
		t.Fatalf("sent=%d err=%v", sent, err)
	}
	want := []string{"type:a", "wait:100ms", "type:b", "wait:100ms", "type:c"}
	if !reflect.DeepEqual(d.events, want) {
		t.Fatalf("events = %v; want %v (no pause before the first or after the last character)", d.events, want)
	}
	if d.typed[0].Selector.ID != "search" || d.typed[1].Selector.ID != "" || d.typed[2].Selector.ID != "" {
		t.Fatalf("the selector must focus the field once, with the first character: %+v", d.typed)
	}
}

func TestTypeWithDelaySingleCharacterDoesNotWait(t *testing.T) {
	d := &recordingTypeDriver{}
	wait := func(context.Context, time.Duration) error { t.Fatal("a one-character text must not pause"); return nil }
	if sent, err := typeWithDelay(t.Context(), d, drivers.Target{}, drivers.TextSpec{Text: "x"}, time.Second, wait); err != nil || sent != 1 {
		t.Fatalf("sent=%d err=%v", sent, err)
	}
}

func TestTypeWithDelayReportsHowFarItGotOnFailure(t *testing.T) {
	boom := errors.New("boom")
	d := &recordingTypeDriver{failAt: 3, failErr: boom}
	wait := func(context.Context, time.Duration) error { return nil }
	sent, err := typeWithDelay(t.Context(), d, drivers.Target{}, drivers.TextSpec{Text: "abcde"}, time.Millisecond, wait)
	if !errors.Is(err, boom) || sent != 2 || len(d.typed) != 3 {
		t.Fatalf("sent=%d typed=%d err=%v; want 2 sent, stopped at the third call", sent, len(d.typed), err)
	}
}

func TestTypeWithDelayStopsWhenCancelledDuringAPause(t *testing.T) {
	d := &recordingTypeDriver{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sent, err := typeWithDelay(ctx, d, drivers.Target{}, drivers.TextSpec{Text: "abc"}, time.Hour, sleepContext)
	if !errors.Is(err, context.Canceled) || sent != 1 {
		t.Fatalf("sent=%d err=%v; want 1 sent then a cancellation", sent, err)
	}
}

// typeInputRunner is the axe runner nativeCLI builds, plus the stdin channel
// the axe driver sends typed text through. It records each text that arrived.
type typeInputRunner struct {
	*nativeTestRunner
	texts []string
}

func (r *typeInputRunner) RunInput(_ context.Context, input, name string, args ...string) CommandResult {
	r.commands = append(r.commands, append([]string{name}, args...))
	if name == "axe" && containsArg(args, "type") {
		r.texts = append(r.texts, input)
	}
	return r.response
}

func typeCLI(t *testing.T) (CLI, *typeInputRunner, Config, *bytes.Buffer) {
	t.Helper()
	c, base, cfg, out := nativeCLI(t, "simulator")
	r := &typeInputRunner{nativeTestRunner: base}
	c.Runner = r
	return c, r, cfg, out
}

func axeTypeCalls(r *typeInputRunner) []string { return r.texts }

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestUITypeDelayPerCharTypesEachCharacterSeparately(t *testing.T) {
	c, r, cfg, out := typeCLI(t)
	if err := c.uiType(t.Context(), GlobalOptions{}, cfg, []string{"Table", "--delay-per-char", "1ms"}); err != nil {
		t.Fatal(err)
	}
	if got := axeTypeCalls(r); !reflect.DeepEqual(got, []string{"T", "a", "b", "l", "e"}) {
		t.Fatalf("axe type calls = %v; output: %s", got, out)
	}
	if o := out.String(); !strings.Contains(o, "delay_per_char=1ms") || !strings.Contains(o, "chars_sent=5") {
		t.Fatalf("the result must report the pause and what was sent: %s", o)
	}
}

func TestUITypeWithoutDelayStaysOneCall(t *testing.T) {
	c, r, cfg, out := typeCLI(t)
	if err := c.uiType(t.Context(), GlobalOptions{}, cfg, []string{"Table"}); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := axeTypeCalls(r); !reflect.DeepEqual(got, []string{"Table"}) {
		t.Fatalf("axe type calls = %v; output: %s", got, out)
	}
	if strings.Contains(out.String(), "delay_per_char") {
		t.Fatalf("no delay was asked for: %s", out)
	}
}

func TestUITypeRejectsAnInvalidDelayBeforeTyping(t *testing.T) {
	for _, bad := range []string{"fast", "-1ms", "1h"} {
		c, r, cfg, out := typeCLI(t)
		_ = c.uiType(t.Context(), GlobalOptions{}, cfg, []string{"Table", "--delay-per-char", bad})
		if got := axeTypeCalls(r); len(got) != 0 {
			t.Fatalf("%q typed %v despite the invalid delay", bad, got)
		}
		if !strings.Contains(out.String(), "type_delay_invalid") {
			t.Fatalf("%q: expected type_delay_invalid, got %s", bad, out)
		}
	}
}

func TestUITypeDelayIsRefusedWithSpecInput(t *testing.T) {
	c, r, cfg, out := typeCLI(t)
	_ = c.uiType(t.Context(), GlobalOptions{}, cfg, []string{"--stdin", "--delay-per-char", "10ms"})
	if len(axeTypeCalls(r)) != 0 || !strings.Contains(out.String(), "type_delay_invalid") {
		t.Fatalf("a delay that cannot be honoured must be refused, not ignored: %s", out)
	}
}

func TestFlowTypeStepDelayPerChar(t *testing.T) {
	flow, err := ParseFlow([]byte("name: f\nsteps:\n  - type: { text: \"Kitchen\", delayPerChar: 100ms }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := flow.Steps[0].Params["delayPerChar"]; got != "100ms" {
		t.Fatalf("delayPerChar = %q; params %+v", got, flow.Steps[0].Params)
	}
	if err := validateFlowSteps(flow.Steps); err != nil {
		t.Fatal(err)
	}
}

func TestFlowDelayPerCharIsValidatedAtLoad(t *testing.T) {
	for name, step := range map[string]string{
		"unreadable": `type: { text: "x", delayPerChar: fast }`,
		"negative":   `type: { text: "x", delayPerChar: -5ms }`,
		"wrong step": `tap: { id: "x", delayPerChar: 100ms }`,
		"over limit": `type: { text: "x", delayPerChar: 1m }`,
	} {
		flow, err := ParseFlow([]byte("name: f\nsteps:\n  - " + step + "\n"))
		if err == nil {
			err = validateFlowSteps(flow.Steps)
		}
		if err == nil || !strings.Contains(err.Error(), "delayPerChar") {
			t.Errorf("%s: expected a delayPerChar error at load, got %v", name, err)
		}
	}
}
