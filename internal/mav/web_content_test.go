package mav

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// The fixtures below are shaped like AXe 2.2.0's real answers on an
// ASWebAuthenticationSession sign-in sheet: the tree shows the app's own
// buttons and nothing of the page, while `describe-ui --agent --web` lists the
// page's controls as w refs.

const (
	webTreeWithoutPage = `[{"AXLabel":"Demo","type":"Application","role_description":"application","AXFrame":"{{0, 0}, {402, 874}}","children":[{"AXUniqueId":"sign-in","AXLabel":"Sign in","type":"Button","role_description":"button","AXFrame":"{{175, 466}, {51, 20}}"}]}]`
	webTreeAuthHost    = `[{"AXLabel":"Demo","type":"Application","role_description":"application","AXFrame":"{{0, 0}, {402, 874}}","children":[{"type":"SFAuthenticationView","role_description":"group","AXFrame":"{{0, 62}, {402, 812}}"}]}]`
	axeNotFoundTap     = `{"command":"tap","data":{},"didError":true,"error":{"code":"elementNotFound","message":"No accessibility element matched --label 'Log in'."},"nextSteps":[],"schema":"axe.output.command-result","schemaVersion":"1"}`
	axeWebRefTapOK     = `{"data":{"action":{"cleanup":"notNeeded","enqueuedEventCount":2,"kind":"tap","outcome":"enqueuedAndDrained","replayed":false},"cache":{"requiresRefresh":false,"status":"refreshed"},"capture":{"applicationPID":1782,"context":{"bootIdentity":"boot","screenID":1},"snapshotID":"AFTER","targets":[],"scroll":[]}},"didError":false,"schema":"axe.output.agent-result","schemaVersion":"1"}`
)

func webCapture(targets ...string) string {
	rows := `"` + strings.Join(targets, `","`) + `"`
	if len(targets) == 0 {
		rows = ""
	}
	web := 0
	for _, row := range targets {
		if strings.HasPrefix(row, "w") {
			web++
		}
	}
	return `{"data":{"cache":{"requiresRefresh":false,"status":"refreshed"},"capture":{"applicationPID":1782,"context":{"bootIdentity":"boot","screenID":1},"snapshotID":"SNAP-1","targets":[` + rows + `],"scroll":[],"webContent":{"controls":` + strconv.Itoa(web) + `}}},"didError":false,"schema":"axe.output.agent-result","schemaVersion":"1"}`
}

var signInSheet = webCapture(
	"e9|tap|button|Sign in||sign-in",
	"w1|typeText|text-field|Username|Username|",
	"w2|typeText|text-field||Password|",
	"w3|tap|button|Log in||",
)

// webRunner answers like AXe on a screen whose page the tree cannot see.
func webRunner(r *nativeTestRunner, version, tree, capture string) {
	r.version = version
	r.respond = func(args []string) (CommandResult, bool) {
		joined := " " + strings.Join(args, " ") + " "
		switch {
		case strings.Contains(joined, " tap ") && strings.Contains(joined, " --ref "):
			return CommandResult{Stdout: axeWebRefTapOK}, true
		case strings.Contains(joined, " tap ") && (strings.Contains(joined, " --label ") || strings.Contains(joined, " --id ")):
			return CommandResult{Stdout: axeNotFoundTap, Code: 1, Err: errors.New("exit status 1")}, true
		case strings.Contains(joined, " describe-ui ") && strings.Contains(joined, " --web "):
			return CommandResult{Stdout: capture}, true
		case strings.Contains(joined, " describe-ui "):
			return CommandResult{Stdout: `{"schema":"axe.output.command-result","schemaVersion":"1","didError":false,"data":{"result":` + tree + `}}`}, true
		}
		return CommandResult{}, false
	}
}

func commandsMatching(r *nativeTestRunner, parts ...string) []string {
	var out []string
	for _, cmd := range r.commands {
		joined := " " + strings.Join(cmd, " ") + " "
		all := true
		for _, p := range parts {
			all = all && strings.Contains(joined, p)
		}
		if all {
			out = append(out, strings.TrimSpace(joined))
		}
	}
	return out
}

func TestTapByTextReachesAControlOfASignInSheet(t *testing.T) {
	// The typed path (a plain `mav ui tap --text`) and the selector path (what
	// a flow tap and `--where-json` take, through the tap driver) must both
	// fall back.
	for _, args := range [][]string{
		{"ui", "tap", "--text", "Log in"},
		{"ui", "tap", "--where-json", `{"text":"Log in"}`, "--text", "Log in"},
	} {
		t.Run(args[2], func(t *testing.T) {
			c, r, _, out := nativeCLI(t, "simulator")
			webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
			_ = c.Run(context.Background(), args)
			got := out.String()
			if !strings.HasPrefix(got, "ok cmd=ui.tap") || !strings.Contains(got, "via=web") || !strings.Contains(got, "web_ref=w3") {
				t.Fatalf("a web control named by --text was not tapped:\n%s", got)
			}
			taps := commandsMatching(r, " tap ", " --ref w3 ")
			if len(taps) != 1 || !strings.Contains(taps[0], "--snapshot-id SNAP-1") || !strings.Contains(taps[0], "--expected-pid 1782") || !strings.Contains(taps[0], "--udid SIM-TEST") {
				t.Fatalf("the ref tap must be checked against its snapshot, process and simulator: %v", taps)
			}
		})
	}
}

// stdinRunner lets AXe's type read its text from stdin, as it does for real.
type stdinRunner struct {
	*nativeTestRunner
	typed []string
}

func (r *stdinRunner) RunInput(_ context.Context, input, name string, args ...string) CommandResult {
	r.commands = append(r.commands, append([]string{name}, args...))
	r.typed = append(r.typed, input)
	return nativeSuccess()
}

func TestTypeIntoAFieldOfASignInSheetByItsPlaceholder(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	stdin := &stdinRunner{nativeTestRunner: r}
	c.Runner = stdin
	_ = c.Run(context.Background(), []string{"ui", "type", "secret", "--text", "Password"})
	if !strings.HasPrefix(out.String(), "ok cmd=ui.type") {
		t.Fatalf("typing into a web field named by its placeholder failed:\n%s", out.String())
	}
	if taps := commandsMatching(r, " tap ", " --ref w2 "); len(taps) != 1 {
		t.Fatalf("the field without a label is named by its value: %v", r.commands)
	}
	if len(stdin.typed) != 1 || stdin.typed[0] != "secret" {
		t.Fatalf("the text was not typed after focusing the field: %v %v", stdin.typed, r.commands)
	}
}

func TestTapMissOnAPageSaysTheTreeCannotSeeIt(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Continue"})
	got := out.String()
	if !strings.HasPrefix(got, "fail code=elementNotFound") || !strings.Contains(got, "web_controls=3") || !strings.Contains(got, "mav ui web") {
		t.Fatalf("a miss on a screen with web content must say so:\n%s", got)
	}
	if taps := commandsMatching(r, " --ref "); len(taps) != 0 {
		t.Fatalf("nothing matched, nothing may be tapped: %v", taps)
	}
}

func TestTapAmbiguousWebLabelIsRefused(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, webCapture("w1|tap|button|Accept||", "w2|tap|link|Accept||"))
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Accept"})
	if !strings.HasPrefix(out.String(), "fail code=selector_ambiguous") || !strings.Contains(out.String(), "w1:button,w2:link") {
		t.Fatalf("two web controls with one label must not be guessed between:\n%s", out.String())
	}
	if taps := commandsMatching(r, " --ref "); len(taps) != 0 {
		t.Fatalf("an ambiguous label sent a tap: %v", taps)
	}
	out.Reset()
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Accept", "--element-type", "Link"})
	if !strings.Contains(out.String(), "web_ref=w2") {
		t.Fatalf("--element-type narrows web controls by role:\n%s", out.String())
	}
}

func TestHeldTapOnAWebControlIsExplainedNotSent(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Log in", "--count", "2"})
	if !strings.HasPrefix(out.String(), "fail code=elementNotFound") || !strings.Contains(out.String(), "web_match=w3:button") {
		t.Fatalf("a repeated tap cannot be a ref tap and must say why:\n%s", out.String())
	}
	if taps := commandsMatching(r, " --ref "); len(taps) != 0 {
		t.Fatalf("a repeated tap became a single ref tap: %v", taps)
	}
}

func TestScreenWithoutWebContentKeepsTheOriginalFailure(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, webCapture("e9|tap|button|Sign in||sign-in"))
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Log in"})
	got := out.String()
	if !strings.HasPrefix(got, "fail code=elementNotFound") || strings.Contains(got, "web") {
		t.Fatalf("no web content, nothing to add:\n%s", got)
	}
}

func TestOldAXeNamesTheUpgradeWhenTheTreeShowsASignInSheet(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.0.4", webTreeAuthHost, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Log in"})
	got := out.String()
	if !strings.HasPrefix(got, "fail code=elementNotFound") || !strings.Contains(got, "web_content=unreadable") || !strings.Contains(got, "AXe >= 2.1.0") {
		t.Fatalf("an AXe that cannot read the page must say what to upgrade:\n%s", got)
	}
	if web := commandsMatching(r, " --web "); len(web) != 0 {
		t.Fatalf("AXe 2.0.4 has no --web flag and must not be sent one: %v", web)
	}
}

func TestOldAXeWithoutAWebHostKeepsTheOriginalFailure(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.0.4", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Log in"})
	if got := out.String(); !strings.HasPrefix(got, "fail code=elementNotFound") || strings.Contains(got, "web") {
		t.Fatalf("no sign of web content, nothing to add:\n%s", got)
	}
}

func TestWaitTimeoutNamesAWebControlItCannotMatch(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "wait", "--text", "Log in", "--timeout", "1ms"})
	got := out.String()
	if !strings.HasPrefix(got, "fail code=ui_wait_timeout") || !strings.Contains(got, "web_match=w3:button") || !strings.Contains(got, "mav ui tap --text") {
		t.Fatalf("a wait for a web control must say the tree cannot see it:\n%s", got)
	}
}

func TestFlowWaitTimeoutExplainsWebContent(t *testing.T) {
	c, r, _, _ := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	fields := c.waitTimeoutWebFields(context.Background(), errors.New("wait_timeout"), nil, []FlowCondition{{Text: "Submitted"}}, nil)
	if fields["web_controls"] != "3" || !strings.Contains(fields["next"], "screenshot") {
		t.Fatalf("a wait for page text must point at the screenshot: %v", fields)
	}
	if got := c.waitTimeoutWebFields(context.Background(), errors.New("wait_timeout"), nil, []FlowCondition{{Text: "Submitted"}}, &FlowCondition{Text: "Spinner"}); got != nil {
		t.Fatalf("a wait for something to disappear is not about web content: %v", got)
	}
	if got := c.waitTimeoutWebFields(context.Background(), errors.New("selector_invalid"), nil, []FlowCondition{{Text: "Submitted"}}, nil); got != nil {
		t.Fatalf("only a timeout is explained: %v", got)
	}
}

func TestUIWebListsTheControlsOfThePage(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "web"})
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "ok cmd=ui.web") || !strings.Contains(lines[0], "controls=3") {
		t.Fatalf("unexpected listing:\n%s", out.String())
	}
	if lines[1] != "web ref=w1 role=text-field label=Username value=Username action=typeText" || lines[3] != `web ref=w3 role=button label="Log in" action=tap` {
		t.Fatalf("unexpected control lines:\n%s", out.String())
	}
}

func TestUIWebRefusesAnAXeThatCannotReadPages(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.0.4", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "web"})
	if !strings.HasPrefix(out.String(), "fail code=web_content_unsupported") || !strings.Contains(out.String(), "axe_version=2.0.4") {
		t.Fatalf("unexpected answer:\n%s", out.String())
	}
	out.Reset()
	c, _, _, out = nativeCLI(t, "device")
	_ = c.Run(context.Background(), []string{"ui", "web"})
	if !strings.HasPrefix(out.String(), "fail code=web_content_unsupported") {
		t.Fatalf("a physical device has no web refs:\n%s", out.String())
	}
}

func TestFlowTapRecordsTheWebFallback(t *testing.T) {
	c, r, _, _ := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	fields, err := c.executeFlowStep(context.Background(), RunState{}, 0, FlowStep{Action: "tap", Where: Selector{Text: "Log in"}, Params: map[string]string{}})
	if err != nil || fields["selector_via"] != "web" {
		t.Fatalf("a flow tap must land on the web control and record how: %v %v", fields, err)
	}
	fields, err = c.executeFlowStep(context.Background(), RunState{}, 0, FlowStep{Action: "tap", Where: Selector{Text: "Continue"}, Params: map[string]string{}})
	if err == nil || !strings.Contains(fields["next"], "mav ui web") {
		t.Fatalf("a flow tap that misses on a page must carry the explanation: %v %v", fields, err)
	}
}

func TestWebFallbackNeverFollowsAnUncertainMiss(t *testing.T) {
	for _, receipt := range []string{
		`{"outcome":"failedNoReplay","enqueuedEventCount":2,"cleanup":"released"}`,
		`{"outcome":"failedBeforeInput","enqueuedEventCount":0,"cleanup":"uncertain"}`,
	} {
		for _, args := range [][]string{
			{"ui", "tap", "--text", "Log in"},
			{"ui", "tap", "--where-json", `{"text":"Log in"}`, "--text", "Log in"},
		} {
			t.Run(receipt+args[2], func(t *testing.T) {
				c, r, _, out := nativeCLI(t, "simulator")
				webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
				prior := r.respond
				r.respond = func(a []string) (CommandResult, bool) {
					joined := " " + strings.Join(a, " ") + " "
					if strings.Contains(joined, " tap ") && strings.Contains(joined, " --label ") {
						raw := `{"command":"tap","schema":"axe.output.command-result","schemaVersion":"1","didError":true,"error":{"code":"elementNotFound","message":"not found"},"data":{"result":` + receipt + `}}`
						return CommandResult{Stdout: raw, Code: 1, Err: errors.New("exit 1")}, true
					}
					return prior(a)
				}
				_ = c.Run(context.Background(), args)
				if taps := commandsMatching(r, " --ref "); len(taps) != 0 || !strings.Contains(out.String(), "retry=unsafe") {
					t.Fatalf("a miss that may have sent input was followed by a web tap: %v\n%s", taps, out.String())
				}
			})
		}
	}
}

func TestIDSelectorIsNotRedirectedToAWebLabel(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--id", "native-only", "--text", "Log in"})
	if taps := commandsMatching(r, " --ref "); len(taps) != 0 {
		t.Fatalf("AXe resolved the id, so its text must not pick a web control: %v", taps)
	}
	if !strings.HasPrefix(out.String(), "fail code=elementNotFound") || !strings.Contains(out.String(), "web_match=w3:button") {
		t.Fatalf("the miss must name the web control and why it was not tapped:\n%s", out.String())
	}
	fields, err := c.executeFlowStep(context.Background(), RunState{}, 0, FlowStep{Action: "tap", Where: Selector{ID: "native-only", Text: "Log in"}, Params: map[string]string{}})
	if err == nil || fields["selector_via"] == "web" || len(commandsMatching(r, " --ref ")) != 0 {
		t.Fatalf("a flow tap with an id was redirected to a web control: %v %v", fields, err)
	}
}

func TestWebTapFailureKeepsItsDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, reply, want string
	}{
		{"partial", `{"data":{"action":{"cleanup":"released","enqueuedEventCount":1,"kind":"tap","outcome":"failedNoReplay","replayed":false}},"didError":true,"error":{"code":"inputFailed","message":"lost"},"schema":"axe.output.agent-result","schemaVersion":"1"}`, "retry=unsafe"},
		{"screen_changed", `{"data":{},"didError":true,"error":{"code":"screenChanged","message":"changed"},"schema":"axe.output.agent-result","schemaVersion":"1"}`, "delivery=notSent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, r, _, out := nativeCLI(t, "simulator")
			webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
			prior := r.respond
			r.respond = func(a []string) (CommandResult, bool) {
				if strings.Contains(" "+strings.Join(a, " ")+" ", " --ref ") {
					return CommandResult{Stdout: tc.reply, Code: 1, Err: errors.New("exit 1")}, true
				}
				return prior(a)
			}
			_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Log in"})
			got := out.String()
			if !strings.HasPrefix(got, "fail code=web_tap_failed") || !strings.Contains(got, tc.want) || !strings.Contains(got, "web_ref=w3") {
				t.Fatalf("a failed web tap must keep what it knows about delivery:\n%s", got)
			}
			if taps := commandsMatching(r, " --ref "); len(taps) != 1 {
				t.Fatalf("a failed web tap is never retried: %v", taps)
			}
		})
	}
}

func TestVerifyOnAWebTapSaysItCannotVerify(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "tap", "--text", "Log in", "--verify"})
	if got := out.String(); !strings.HasPrefix(got, "ok cmd=ui.tap") || !strings.Contains(got, "verified=unavailable") || !strings.Contains(got, "via=web") {
		t.Fatalf("the native tree cannot verify a web tap and must not claim unchanged:\n%s", got)
	}
}

func TestLegacyFlowWaitExplainsWebContent(t *testing.T) {
	c, r, _, _ := nativeCLI(t, "simulator")
	webRunner(r, "v2.2.0", webTreeWithoutPage, signInSheet)
	fields, err := c.executeFlowStep(context.Background(), RunState{}, 0, FlowStep{Action: "wait", Params: map[string]string{"text": "Log in", "timeout": "1ms"}})
	if err == nil || fields["web_match"] != "w3:button" || !strings.Contains(fields["next"], "mav ui tap --text") {
		t.Fatalf("`wait: {text: ...}` on a web control must say why it timed out: %v %v", fields, err)
	}
}

func TestUIWebWithAnUnusableAXeSaysWhy(t *testing.T) {
	c, r, _, out := nativeCLI(t, "simulator")
	webRunner(r, "1.7.0", webTreeWithoutPage, signInSheet)
	_ = c.Run(context.Background(), []string{"ui", "web"})
	if got := out.String(); !strings.HasPrefix(got, "fail ") || strings.Contains(got, "tool_missing") || !strings.Contains(got, "upgrade") {
		t.Fatalf("an AXe below mav's minimum must name the upgrade, not an install:\n%s", got)
	}
}
