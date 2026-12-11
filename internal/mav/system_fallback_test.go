package mav

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// signInAlert is baguette 0.2.12's real answer on an iPhone 17 Pro / iOS 27.0
// simulator showing ASWebAuthenticationSession's consent alert: the question
// is static text, the answers are buttons, and none of it is in the app tree.
const signInAlert = `{"children":[` +
	`{"children":[],"enabled":true,"focused":false,"frame":{"height":64.333333333333314,"width":260,"x":71,"y":365},"identifier":null,"label":"“Wallapop” Wants to Use “accounts.example.com” to Sign In","role":"AXStaticText","value":null},` +
	`{"children":[],"enabled":true,"focused":false,"frame":{"height":38,"width":260,"x":71,"y":436.66666666666669},"identifier":null,"label":"This allows the app and website to share information about you.","role":"AXStaticText","value":null},` +
	`{"children":[],"enabled":true,"focused":false,"frame":{"height":48,"width":140,"x":57,"y":495},"identifier":null,"label":"Cancel","role":"AXButton","value":null},` +
	`{"children":[],"enabled":true,"focused":false,"frame":{"height":48,"width":140,"x":205,"y":495},"identifier":null,"label":"Continue","role":"AXButton","value":null}` +
	`],"enabled":true,"frame":{"height":874,"width":402,"x":0,"y":0},"identifier":null,"label":" ","role":"AXApplication","value":null}`

// appTreeWithContinue is an app screen with its own Continue button.
const appTreeWithContinue = `[{"AXLabel":"Demo","type":"Application","role_description":"application","AXFrame":"{{0, 0}, {402, 874}}","children":[{"AXUniqueId":"onboarding.continue","AXLabel":"Continue","type":"Button","role_description":"button","AXFrame":"{{20, 780}, {362, 50}}"}]}]`

// systemRunner is the AXe fake of web_content_test.go with baguette on PATH
// as well, answering its system tree.
type systemRunner struct {
	*nativeTestRunner
	system string
}

func (r *systemRunner) LookPath(name string) (string, error) {
	if name == "baguette" {
		return "baguette", nil
	}
	return r.nativeTestRunner.LookPath(name)
}

func (r *systemRunner) Run(ctx context.Context, name string, args ...string) CommandResult {
	if name != "baguette" {
		return r.nativeTestRunner.Run(ctx, name, args...)
	}
	r.commands = append(r.commands, append([]string{name}, args...))
	switch {
	case len(args) == 1 && args[0] == "--version":
		return CommandResult{Stdout: "0.2.12"}
	case len(args) > 0 && args[0] == "describe-ui":
		return CommandResult{Stdout: r.system}
	}
	return CommandResult{Err: errors.New("unexpected baguette call")}
}

func systemCLI(t *testing.T, kind, axeVersion, appTree, webCaptureJSON, system string) (CLI, *systemRunner, Config, *strings.Builder) {
	t.Helper()
	c, r, cfg, buf := nativeCLI(t, kind)
	webRunner(r, axeVersion, appTree, webCaptureJSON)
	if strings.Contains(appTree, `"AXLabel":"Continue"`) {
		// The app's own Continue is found by AXe's label tap.
		inner := r.respond
		r.respond = func(args []string) (CommandResult, bool) {
			joined := " " + strings.Join(args, " ") + " "
			if strings.Contains(joined, " tap ") && strings.Contains(joined, " --label Continue ") {
				return nativeSuccess(), true
			}
			return inner(args)
		}
	}
	sr := &systemRunner{nativeTestRunner: r, system: system}
	c.Runner = sr
	out := &strings.Builder{}
	c.Stdout = out
	_ = buf
	return c, sr, cfg, out
}

func systemTreeReads(r *systemRunner) int {
	n := 0
	for _, cmd := range r.commands {
		if cmd[0] == "baguette" && len(cmd) > 1 && cmd[1] == "describe-ui" {
			n++
		}
	}
	return n
}

func systemPointTaps(r *systemRunner) []string {
	var out []string
	for _, cmd := range r.commands {
		joined := " " + strings.Join(cmd, " ") + " "
		if cmd[0] == "axe" && strings.Contains(joined, " tap ") && strings.Contains(joined, " -x ") {
			out = append(out, strings.TrimSpace(joined))
		}
	}
	return out
}

func TestTapResolutionOrderAppThenWebThenSystem(t *testing.T) {
	noWeb := webCapture("e9|tap|button|Sign in||sign-in")
	webContinue := webCapture("w1|tap|button|Continue||")
	cases := []struct {
		name       string
		appTree    string
		web        string
		wantSource string // "" means the app's own tap, with no source field
		wantReads  int    // system tree reads
	}{
		{name: "app wins", appTree: appTreeWithContinue, web: webContinue, wantSource: "", wantReads: 0},
		{name: "web before system", appTree: webTreeWithoutPage, web: webContinue, wantSource: "web", wantReads: 0},
		{name: "system last", appTree: webTreeWithoutPage, web: noWeb, wantSource: "system", wantReads: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, r, _, out := systemCLI(t, "simulator", "v2.2.0", tc.appTree, tc.web, signInAlert)
			_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Continue"})
			got := out.String()
			if !strings.HasPrefix(got, "ok cmd=ui.tap") {
				t.Fatalf("tap failed:\n%s", got)
			}
			if tc.wantSource == "" && strings.Contains(got, " source=") {
				t.Fatalf("an app match must not report a fallback source:\n%s", got)
			}
			if tc.wantSource != "" && !strings.Contains(got, " source="+tc.wantSource) {
				t.Fatalf("want source=%s:\n%s", tc.wantSource, got)
			}
			if reads := systemTreeReads(r); reads != tc.wantReads {
				t.Fatalf("system tree reads=%d, want %d: %v", reads, tc.wantReads, r.commands)
			}
			taps := systemPointTaps(r)
			if tc.wantSource == "system" {
				// Continue is {{205, 495}, {140, 48}}: its centre is (275, 519).
				if len(taps) != 1 || !strings.Contains(taps[0], "-x 275 -y 519") || !strings.Contains(taps[0], "--udid SIM-TEST") {
					t.Fatalf("the system button must be tapped at its centre: %v", taps)
				}
				if !strings.Contains(got, "matched_text=Continue") || !strings.Contains(got, "role=button") {
					t.Fatalf("ok line must name the system match:\n%s", got)
				}
			} else if len(taps) != 0 {
				t.Fatalf("no coordinate tap expected: %v", taps)
			}
		})
	}
}

func TestSystemFallbackNeedsAMatch(t *testing.T) {
	c, r, _, out := systemCLI(t, "simulator", "v2.2.0", webTreeWithoutPage, webCapture("e9|tap|button|Sign in||sign-in"), signInAlert)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Allow"})
	if got := out.String(); !strings.HasPrefix(got, "fail code=elementNotFound") || strings.Contains(got, "source=system") {
		t.Fatalf("a label the system tree lacks keeps the original failure:\n%s", got)
	}
	if taps := systemPointTaps(r); len(taps) != 0 {
		t.Fatalf("nothing matched, nothing may be tapped: %v", taps)
	}
}

func TestSystemFallbackIsSimulatorOnly(t *testing.T) {
	c, r, _, out := systemCLI(t, "device", "v2.2.0", webTreeWithoutPage, webCapture(), signInAlert)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Continue"})
	if got := out.String(); !strings.HasPrefix(got, "fail code=elementNotFound") {
		t.Fatalf("a device keeps its failure:\n%s", got)
	}
	if reads := systemTreeReads(r); reads != 0 {
		t.Fatalf("a device must not read a system tree: %v", r.commands)
	}
}

func TestSystemFallbackLeavesComposedTapsAlone(t *testing.T) {
	c, r, _, out := systemCLI(t, "simulator", "v2.2.0", webTreeWithoutPage, webCapture(), signInAlert)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Continue", "--count", "2"})
	if got := out.String(); !strings.HasPrefix(got, "fail code=elementNotFound") {
		t.Fatalf("a repeated tap cannot become one coordinate tap:\n%s", got)
	}
	if taps := systemPointTaps(r); len(taps) != 0 {
		t.Fatalf("a repeated tap was sent as a single point: %v", taps)
	}
}

func TestMatchSystemElementsPrefersExactLabelThenButtons(t *testing.T) {
	elements := []Element{
		{Label: " ", Role: "AXApplication", Frame: "{{0, 0}, {402, 874}}"},
		{Label: "Continue", Role: "AXStaticText", Frame: "{{20, 100}, {100, 20}}"},
		{Title: "Continue", Role: "AXButton", Frame: "{{20, 200}, {100, 40}}"},
		{Label: "Continue", Role: "AXButton", Frame: "{{20, 300}, {100, 40}}"},
	}
	got := matchSystemElements(elements, Selector{Text: "Continue"})
	if len(got) != 1 || got[0].Frame != "{{20, 300}, {100, 40}}" {
		t.Fatalf("exact label, then button: %+v", got)
	}
	// Without a labelled button, the labelled static text beats a button whose
	// title only happens to match.
	got = matchSystemElements(elements[:3], Selector{Text: "Continue"})
	if len(got) != 1 || got[0].Role != "AXStaticText" {
		t.Fatalf("an exact label wins over a title: %+v", got)
	}
	// The application root never matches, even by its label.
	if got := matchSystemElements(elements, Selector{Text: " "}); len(got) != 0 {
		t.Fatalf("application roots are not targets: %+v", got)
	}
}

func TestParseElementFrameReadsBaguetteObjectFrames(t *testing.T) {
	els := ExtractElements(signInAlert)
	var frame string
	for _, el := range els {
		if el.Label == "Continue" {
			frame = el.Frame
		}
	}
	x, y, w, h, ok := parseElementFrame(frame)
	if !ok || x != 205 || y != 495 || w != 140 || h != 48 {
		t.Fatalf("frame %q parsed as %v %v %v %v %v", frame, x, y, w, h, ok)
	}
}

func TestWaitFallsBackToSystemUI(t *testing.T) {
	t.Run("system", func(t *testing.T) {
		c, r, _, out := systemCLI(t, "simulator", "v2.2.0", webTreeWithoutPage, webCapture(), signInAlert)
		_ = c.Run(context.Background(), []string{"ui", "wait", "--text", "Continue", "--timeout", "1ms"})
		if got := out.String(); !strings.HasPrefix(got, "ok cmd=ui.wait") || !strings.Contains(got, "source=system") {
			t.Fatalf("a wait for a system button must see it:\n%s", got)
		}
		if systemTreeReads(r) == 0 {
			t.Fatalf("the system tree was never read: %v", r.commands)
		}
	})
	t.Run("app wins", func(t *testing.T) {
		c, r, _, out := systemCLI(t, "simulator", "v2.2.0", appTreeWithContinue, webCapture(), signInAlert)
		_ = c.Run(context.Background(), []string{"ui", "wait", "--text", "Continue", "--timeout", "1ms"})
		if got := out.String(); !strings.HasPrefix(got, "ok cmd=ui.wait") || strings.Contains(got, " source=") {
			t.Fatalf("an app match must not consult the system tree:\n%s", got)
		}
		if reads := systemTreeReads(r); reads != 0 {
			t.Fatalf("system tree read although the app matched: %v", r.commands)
		}
	})
	t.Run("missing everywhere", func(t *testing.T) {
		c, _, _, out := systemCLI(t, "simulator", "v2.2.0", webTreeWithoutPage, webCapture(), signInAlert)
		_ = c.Run(context.Background(), []string{"ui", "wait", "--text", "Allow", "--timeout", "1ms"})
		if got := out.String(); !strings.HasPrefix(got, "fail code=ui_wait_timeout") {
			t.Fatalf("want a timeout:\n%s", got)
		}
	})
	t.Run("device", func(t *testing.T) {
		c, r, _, out := systemCLI(t, "device", "v2.2.0", webTreeWithoutPage, webCapture(), signInAlert)
		_ = c.Run(context.Background(), []string{"ui", "wait", "--text", "Continue", "--timeout", "1ms"})
		if got := out.String(); !strings.HasPrefix(got, "fail code=ui_wait_timeout") {
			t.Fatalf("a device keeps its timeout:\n%s", got)
		}
		if reads := systemTreeReads(r); reads != 0 {
			t.Fatalf("a device must not read a system tree: %v", r.commands)
		}
	})
}

func TestFlowConditionsSeeSystemUI(t *testing.T) {
	c, _, _, _ := systemCLI(t, "simulator", "v2.2.0", webTreeWithoutPage, webCapture(), signInAlert)
	// when: visible / whileNotVisible / wait all evaluate through here.
	visible, err := c.evaluateConditionSet(context.Background(), nil, nil, []FlowCondition{{Text: "Continue"}}, nil, "auto")
	if err != nil || !visible {
		t.Fatalf("visible=%v err=%v, want the system button visible", visible, err)
	}
	gone, err := c.evaluateConditionSet(context.Background(), nil, nil, nil, &FlowCondition{Text: "Continue"}, "auto")
	if err != nil || gone {
		t.Fatalf("not-visible=%v err=%v, want the system button counted as on screen", gone, err)
	}
}

func TestFlowTapAndWaitFallBackToSystemUI(t *testing.T) {
	c, r, _, out := systemCLI(t, "simulator", "v2.2.0", webTreeWithoutPage, webCapture(), signInAlert)
	path := filepath.Join(c.Root, "flow.yaml")
	flow := "steps:\n" +
		"  - wait: {text: Continue, timeout: 1ms}\n" +
		"  - when: { visible: { text: Continue } }\n    do:\n      - tap: {text: Continue, optional: true}\n"
	if err := os.WriteFile(path, []byte(flow), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Run(context.Background(), []string{"run", path}); err != nil {
		t.Fatalf("flow failed: %v\n%s", err, out.String())
	}
	if taps := systemPointTaps(r); len(taps) != 1 || !strings.Contains(taps[0], "-x 275 -y 519") {
		t.Fatalf("the flow tap must reach the system button: %v\n%s", taps, out.String())
	}
	// The step records say where the target was found.
	fields, err := c.executeFlowStep(context.Background(), RunState{}, 0, FlowStep{Action: "tap", Where: Selector{Text: "Continue"}, Params: map[string]string{}})
	if err != nil || fields["source"] != "system" || fields["selector_via"] != "system" {
		t.Fatalf("a flow tap must record the system fallback: %v %v", fields, err)
	}
	fields, err = c.executeFlowStep(context.Background(), RunState{}, 0, FlowStep{Action: "wait", Params: map[string]string{"text": "Continue", "timeout": "1ms"}})
	if err != nil || fields["source"] != "system" {
		t.Fatalf("a flow wait must record the system fallback: %v %v", fields, err)
	}
}
