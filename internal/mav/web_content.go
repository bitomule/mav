package mav

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bitomule/mav/internal/mav/drivers"
	"github.com/bitomule/mav/internal/mav/drivers/axe"
)

// Web content is rendered out of process. A WKWebView page, Safari, an
// SFSafariViewController and the sign-in sheet of ASWebAuthenticationSession
// draw in WebKit's processes, and the accessibility tree AXe and idb walk
// shows at most their host view (an `SFAuthenticationView`, a scroll area):
// no fields, no buttons, no text. A selector that names a control on such a
// page therefore misses, and a wait for its text times out, while the
// screenshot shows it plainly.
//
// AXe 2.1.0 reaches those pages another way: it hit-tests the screen, finds
// each page and lists the controls a tap would reach as `w` refs in its agent
// snapshot, and checks the element under the ref again before the tap. mav
// uses that as a fallback behind the same selectors, only after the ordinary
// tree has missed, so nothing changes on screens without web content.

const webContentNoun = "web content (a web view, Safari or a sign-in sheet)"

// webContentDriver is the AXe driver when it can list web controls on this
// target. version is the installed AXe version, empty when AXe is not usable
// at all; ok is false for a physical device, a Mac or an AXe older than 2.1.0.
func (c CLI) webContentDriver(ctx context.Context, cfg Config) (d drivers.WebReferenceDriver, version string, ok bool) {
	if targetKind(cfg) != drivers.KindSim {
		return nil, "", false
	}
	driver := c.driverRegistry().Lookup(axe.ID)
	if driver == nil {
		return nil, "", false
	}
	report := driver.Probe(ctx, NewExecutor(c.Runner))
	if !report.IsHealthy() {
		return nil, "", false
	}
	version = report.Tools["axe.version"]
	web, isWeb := driver.(drivers.WebReferenceDriver)
	if !isWeb || !axe.WebSupported(version) {
		return nil, version, false
	}
	return web, version, true
}

func webControlsOf(s drivers.ReferenceSnapshot) []drivers.ReferenceElement {
	var out []drivers.ReferenceElement
	for _, el := range s.Elements {
		if drivers.IsWebReference(el.Ref) {
			out = append(out, el)
		}
	}
	return out
}

func normalizedWebRole(role string) string {
	return strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(role))
}

// matchWebControls finds the web controls a --text selector names: the label,
// exactly, as AXe's own --label does; then the value, which is where a field
// with no label carries its placeholder ("Password"). elementType narrows by
// role when the caller gave one.
func matchWebControls(controls []drivers.ReferenceElement, text, elementType string) []drivers.ReferenceElement {
	if text == "" {
		return nil
	}
	typed := func(el drivers.ReferenceElement) bool {
		return elementType == "" || normalizedWebRole(el.Role) == normalizedWebRole(elementType)
	}
	var byLabel, byValue []drivers.ReferenceElement
	for _, el := range controls {
		if !typed(el) {
			continue
		}
		if el.Label == text {
			byLabel = append(byLabel, el)
		} else if el.Value == text {
			byValue = append(byValue, el)
		}
	}
	if len(byLabel) > 0 {
		return byLabel
	}
	return byValue
}

func typedAs(elementType string) string {
	if elementType == "" {
		return ""
	}
	return " with type " + elementType
}

func describeWebControls(controls []drivers.ReferenceElement) string {
	parts := make([]string, 0, len(controls))
	for _, el := range controls {
		parts = append(parts, el.Ref+":"+el.Role)
	}
	return strings.Join(parts, ",")
}

// rawTreeShowsWebHost spots the host view of out-of-process web content in a
// raw AXe or idb tree. It is the only signal left when AXe is too old to list
// web controls, so it is only used to word a failure, never to act.
func rawTreeShowsWebHost(raw string) bool {
	for _, marker := range []string{"SFAuthenticationView", "SFSafariView", "WKWebView", "AXWebArea", `"WebView"`, `"web area"`} {
		if strings.Contains(raw, marker) {
			return true
		}
	}
	return false
}

func webUpgradeNext(version string) string {
	return "the screen shows " + webContentNoun + " that the accessibility tree cannot see, and AXe " + version +
		" cannot read it; upgrade to AXe >= " + axe.MinimumWebVersion +
		" (brew update && brew upgrade cameroncooke/axe/axe) so mav can tap its controls by label, or tap by coordinates (`mav ui tree --point X,Y` names the element under a point)"
}

// webContentFields explains a selector or condition that missed on a screen
// with web content, or returns nil when there is none to blame. wanted are
// the texts the caller looked for; a web control that carries one is named.
func (c CLI) webContentFields(ctx context.Context, cfg Config, wanted []string) map[string]string {
	web, version, ok := c.webContentDriver(ctx, cfg)
	return c.webContentFieldsWith(ctx, cfg, web, version, ok, wanted)
}

func (c CLI) webContentFieldsWith(ctx context.Context, cfg Config, web drivers.WebReferenceDriver, version string, ok bool, wanted []string) map[string]string {
	if !ok {
		if version == "" {
			return nil
		}
		tree, err := c.describeUITree(ctx, cfg, "axe", false)
		if err != nil || !rawTreeShowsWebHost(tree.Result.Stdout) {
			return nil
		}
		return map[string]string{"web_content": "unreadable", "next": webUpgradeNext(version)}
	}
	snapshot, err := web.WebReferenceSnapshot(ctx, targetFromConfig(cfg))
	if err != nil {
		return nil
	}
	controls := webControlsOf(snapshot)
	if len(controls) == 0 {
		return nil
	}
	fields := map[string]string{"web_controls": strconv.Itoa(len(controls))}
	for _, text := range wanted {
		if matches := matchWebControls(controls, text, ""); len(matches) > 0 {
			fields["web_match"] = describeWebControls(matches)
			fields["next"] = fmt.Sprintf("%q is a control of %s, which the accessibility tree cannot see, so waits and assertions cannot match it; tap it by its label (`mav ui tap --text %q`, or a flow `tap: {text: ...}`) and mav reaches it through AXe web refs, or list the page's controls with `mav ui web`", text, webContentNoun, text)
			return fields
		}
	}
	fields["next"] = "the screen shows " + webContentNoun + " that the accessibility tree cannot see, so waits and assertions cannot match its text; check the text on the screenshot, or wait for one of its controls by tapping it by label (`mav ui web` lists them)"
	return fields
}

// webTapFallback runs after AXe could not find a tap's element in the tree.
// It taps the one web control the --text selector names, or explains the miss
// when the screen shows web content.
//
// handled is false when there is nothing to say, and the caller reports the
// original failure unchanged. When handled, a failure line is already written
// and okFields is nil; a tap that landed returns okFields for the caller's ok
// line, which may still have a wait to run.
func (c CLI) webTapFallback(ctx context.Context, cfg Config, req Automation, tapErr error) (okFields map[string]string, handled bool, err error) {
	var native *drivers.DriverError
	// Only a miss that provably sent nothing may be followed by other input:
	// an elementNotFound that carries a partial or unclean receipt keeps its
	// uncertainty and is reported as it is, never tapped again.
	if !errors.As(tapErr, &native) || native.Code != "elementNotFound" || native.Delivery != drivers.DeliveryNotSent {
		return nil, false, nil
	}
	var spec drivers.TapSpec
	if decodeOptions(req.Options, &spec) != nil || spec.Selector.IsZero() {
		return nil, false, nil
	}
	// A ref tap is one plain tap, by label, with AXe's own checks. An id or a
	// value names something else (AXe resolved the id, not the text), and a
	// held, repeated, delayed, styled or multi-touch tap, or one bound to a
	// selected display or process, is not that tap: those are explained,
	// never sent another way.
	byLabelOnly := spec.Selector.Text != "" && spec.Selector.ID == "" && spec.Selector.Value == ""
	plain := byLabelOnly && spec.Count <= 1 && spec.Touches <= 1 && spec.Duration == 0 && !spec.SemanticPress &&
		spec.TapStyle == "" && spec.PreDelayMs == 0 && spec.PostDelayMs == 0 &&
		!contextRequested(req.Context) && !contextRequested(cfg.InputContext)
	// The system tree is the last place a selector is looked for: after the
	// app tree (which already missed) and after the web content, and only
	// where the web content names no control (see system_fallback.go).
	system := func() (map[string]string, bool, error) {
		return c.systemTapFallback(ctx, cfg, req, spec)
	}
	web, version, ok := c.webContentDriver(ctx, cfg)
	if !ok {
		if okFields, handled, err := system(); handled {
			return okFields, handled, err
		}
		fields := c.webContentFieldsWith(ctx, cfg, web, version, ok, nil)
		if fields == nil {
			return nil, false, nil
		}
		return nil, true, c.automationFailureWith(tapErr, c.noteTapFallback(fields))
	}
	target := targetFromConfig(cfg)
	snapshot, snapErr := web.WebReferenceSnapshot(ctx, target)
	if snapErr != nil {
		return system()
	}
	controls := webControlsOf(snapshot)
	if len(controls) == 0 {
		return system()
	}
	matches := matchWebControls(controls, spec.Selector.Text, spec.ElementType)
	if len(matches) == 0 {
		if okFields, handled, err := system(); handled {
			return okFields, handled, err
		}
	}
	if !plain || len(matches) == 0 {
		fields := map[string]string{
			"web_controls": strconv.Itoa(len(controls)),
			"next":         "the screen shows " + webContentNoun + " that the accessibility tree cannot see; none of its controls is labelled " + strconv.Quote(spec.Selector.Text) + typedAs(spec.ElementType) + "; run `mav ui web` to list them, or tap by coordinates",
		}
		if len(matches) > 0 {
			fields["web_match"] = describeWebControls(matches)
		}
		switch {
		case spec.Selector.ID != "" || spec.Selector.Value != "" || spec.Selector.Text == "":
			fields["next"] = "the screen shows " + webContentNoun + " that the accessibility tree cannot see; its controls carry no accessibility ids, so only a --text selector alone names one; tap it by its label (`mav ui web` lists them) or by coordinates"
		case len(matches) > 0:
			fields["next"] = "the element is a control of " + webContentNoun + "; mav taps web controls with one plain tap only, so drop the hold, count, touches, delay, tap style or selected-input options, or tap by coordinates"
		}
		return nil, true, c.automationFailureWith(tapErr, c.noteTapFallback(fields))
	}
	if len(matches) > 1 {
		fields := map[string]string{
			"text":        spec.Selector.Text,
			"web_matches": describeWebControls(matches),
			"next":        "the label names more than one control of " + webContentNoun + "; add --element-type (for example Button or TextField), or tap by coordinates",
		}
		return nil, true, Fail("selector_ambiguous", c.noteTapFallback(fields)).Write(c.Stdout)
	}
	match := matches[0]
	result, tapRefErr := web.ExecuteReference(ctx, target, snapshot, drivers.ReferenceOperation{Kind: "tap", Ref: match.Ref})
	if tapRefErr != nil {
		delivery := drivers.DeliveryNotSent
		if result.Delivery != "not_sent" {
			delivery = drivers.DeliveryUncertain
		}
		if c.tapFallbackSink != nil {
			*c.tapFallbackSink = map[string]string{"selector_via": "web", "selector_error": tapRefErr.Error()}
		}
		return nil, true, c.automationFailureWith(&drivers.DriverError{Driver: axe.ID, Code: "web_tap_failed", Message: tapRefErr.Error(), Delivery: delivery, Receipt: result.Receipt},
			map[string]string{"web_ref": match.Ref})
	}
	if c.tapFallbackSink != nil {
		*c.tapFallbackSink = map[string]string{"selector_via": "web", "source": "web"}
	}
	fields := map[string]string{"driver": axe.ID, "source": "web", "via": "web", "web_ref": match.Ref, "web_role": match.Role}
	if result.Receipt != nil {
		if b, err := json.Marshal(result.Receipt); err == nil {
			fields["receipt"] = string(b)
		}
	}
	return fields, true, nil
}

// selectorTapAutomation is the typed form of a simple selector tap, for the
// fallback of a tap that went through the driver interface.
func selectorTapAutomation(id, text, value string) Automation {
	return Automation{Command: "tap", Options: map[string]any{"Selector": drivers.ElementSelector{ID: id, Text: text, Value: value}}}
}

// noteTapFallback hands a flow the explanation of a missed tap: a flow runs
// the tap into a private buffer and keeps only these keys of it.
func (c CLI) noteTapFallback(fields map[string]string) map[string]string {
	if c.tapFallbackSink != nil {
		*c.tapFallbackSink = map[string]string{"next": fields["next"]}
	}
	return fields
}

// conditionTexts are the literal texts a wait or assertion looked for.
func conditionTexts(conditions []FlowCondition) []string {
	var out []string
	for _, cond := range conditions {
		for _, text := range []string{cond.Text, cond.Value} {
			if text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

// waitTimeoutWebFields explains a positive wait that timed out on a screen
// with web content. A wait for something to disappear is left alone: web
// content cannot be what keeps it on screen.
func (c CLI) waitTimeoutWebFields(ctx context.Context, err error, params map[string]string, all []FlowCondition, not *FlowCondition) map[string]string {
	if len(all) == 0 && (params["text"] != "" || params["value"] != "") {
		// The legacy form, `wait: {text: ...}`, keeps its condition in params.
		all = []FlowCondition{{Text: params["text"], Value: params["value"]}}
	}
	if err == nil || err.Error() != "wait_timeout" || not != nil || len(all) == 0 {
		return nil
	}
	cfg, cfgErr := c.mustLoadConfig()
	if cfgErr != nil {
		return nil
	}
	return c.webContentFields(ctx, cfg, conditionTexts(all))
}

// uiWeb lists the controls of the web content on screen.
func (c CLI) uiWeb(ctx context.Context, _ GlobalOptions, cfg Config, args []string) error {
	if len(args) > 0 {
		return Fail("ui_web_invalid", map[string]string{"usage": "mav ui web"}).Write(c.Stdout)
	}
	if targetKind(cfg) != drivers.KindSim {
		return Fail("web_content_unsupported", map[string]string{"why": "AXe lists web controls on simulators only", "next": "tap by coordinates; `mav ui tree --point X,Y` names the element under a point"}).Write(c.Stdout)
	}
	web, version, ok := c.webContentDriver(ctx, cfg)
	if !ok {
		if version == "" {
			report := c.driverRegistry().Lookup(axe.ID).Probe(ctx, NewExecutor(c.Runner))
			return Fail("driver_unhealthy", map[string]string{"driver": axe.ID, "detail": report.Detail, "next": report.Next}).Write(c.Stdout)
		}
		return Fail("web_content_unsupported", map[string]string{"axe_version": version, "next": "upgrade to AXe >= " + axe.MinimumWebVersion + " (brew update && brew upgrade cameroncooke/axe/axe), or tap by coordinates"}).Write(c.Stdout)
	}
	snapshot, err := web.WebReferenceSnapshot(ctx, targetFromConfig(cfg))
	if err != nil {
		return Fail("web_content_failed", map[string]string{"driver": axe.ID, "error": err.Error()}).Write(c.Stdout)
	}
	controls := webControlsOf(snapshot)
	fields := map[string]string{"driver": axe.ID, "controls": strconv.Itoa(len(controls))}
	if len(controls) > 0 {
		fields["next"] = "tap a control with `mav ui tap --text LABEL` (or its value when it has no label); type into a field with `mav ui type TEXT --text LABEL`"
	}
	if err := c.OK("ui.web", fields).Write(c.Stdout); err != nil {
		return err
	}
	return writeWebControlLines(c, controls)
}

func writeWebControlLines(c CLI, controls []drivers.ReferenceElement) error {
	for _, el := range controls {
		fields := map[string]string{"ref": el.Ref, "role": el.Role, "label": el.Label, "value": el.Value, "action": el.Action}
		parts := []string{"web"}
		for _, key := range []string{"ref", "role", "label", "value", "action"} {
			if fields[key] != "" {
				parts = append(parts, key+"="+quoteIfNeeded(fields[key]))
			}
		}
		if _, err := fmt.Fprintln(c.Stdout, strings.Join(parts, " ")); err != nil {
			return err
		}
	}
	return nil
}

const webHelp = `Usage: mav ui web

Lists the controls of the web content on screen, which the accessibility tree
cannot see: WKWebView pages, Safari, SFSafariViewController and the sign-in
sheets of ASWebAuthenticationSession render in another process, so ` + "`mav ui tree`" + `
shows at most their host view. Needs AXe >= 2.1.0 and a simulator.

Prints an ok line with controls=N, then one line per control:
  web ref=w1 role=text-field label=Username value=Username action=typeText

Refs are AXe's and expire with the snapshot; act on a control by its label:
  mav ui tap --text "Log in"            taps the web control when the tree has no match
  mav ui type ana --text Username       taps the field, then types into it
A field with no label is named by its value (its placeholder). Flows do the
same: tap: {text: ...} and type: {where: {text: ...}, text: ...}.

Only controls are listed; page text is not. A wait or assertion on web text
cannot match, and mav says so when one times out. Check it on a screenshot.
`
