package mav

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// System UI is drawn by other processes: the "“App” Wants to Use “example.com”
// to Sign In" alert of ASWebAuthenticationSession, permission prompts, the
// first-keyboard tip. The app's accessibility tree, which AXe and idb walk and
// every selector resolves against, does not contain it, so `tap --text
// Continue` missed and a wait for it timed out while `mav ui tree
// --include-system` listed the button plainly.
//
// Actions and conditions now fall back to that same system tree, and only
// after everything else has missed: the app tree first, then (for a tap by
// text) the controls of web content, then the system tree. A match in the app
// always wins, because the fallback is only consulted when the app had none.
// Simulator only: baguette reads the system tree, and a device keeps its
// behaviour and its errors.

// systemTreePrefer is the cache key of the fallback's reads. It is not a
// driver preference: describeUITreeUncached only looks at it to decide that a
// failed system read is an error rather than a cue to read the app tree, which
// would hand the fallback the very tree that just missed.
const systemTreePrefer = "system"

// systemElements reads the system tree, or reports ok=false when there is none
// to read: not a simulator, an input bound to a selected display or process,
// or no driver that reads it.
func (c CLI) systemElements(ctx context.Context, cfg Config) ([]Element, bool) {
	if targetKind(cfg) != drivers.KindSim || contextRequested(cfg.InputContext) {
		return nil, false
	}
	described, err := c.describeUITree(ctx, cfg, systemTreePrefer, true)
	if err != nil || !described.SystemSource || described.Result.Err != nil {
		return nil, false
	}
	elements := ExtractElements(described.Result.Stdout)
	return elements, len(elements) > 0
}

// matchSystemElements ranks the system nodes a selector names. Application
// roots never match (an alert's window is labelled too). An exact label beats
// a title or value that happens to equal the text, and when several remain a
// button beats static text: the sign-in alert carries its question as text
// and the answer as buttons, and only the buttons can be acted on.
func matchSystemElements(elements []Element, selector Selector) []Element {
	if selector.IsZero() || selector.Find != "" {
		return nil
	}
	all, err := MatchElements(elements, selector)
	if err != nil {
		return nil
	}
	matches := make([]Element, 0, len(all))
	for _, el := range all {
		if normalizedRole(el.Role) == "application" {
			continue
		}
		matches = append(matches, el)
	}
	if selector.Text != "" {
		if byLabel := filterElements(matches, func(el Element) bool { return el.Label == selector.Text }); len(byLabel) > 0 {
			matches = byLabel
		}
	}
	if len(matches) > 1 {
		if buttons := filterElements(matches, func(el Element) bool { return normalizedRole(el.Role) == "button" }); len(buttons) > 0 {
			matches = buttons
		}
	}
	return matches
}

func filterElements(elements []Element, keep func(Element) bool) []Element {
	var out []Element
	for _, el := range elements {
		if keep(el) {
			out = append(out, el)
		}
	}
	return out
}

// systemConditionMatches is the system half of a condition that missed in the
// app tree. A match is recorded in the CLI's systemMatchSink so a wait can say
// where it found its target.
func (c CLI) systemConditionMatches(ctx context.Context, cfg Config, condition FlowCondition) bool {
	selector := condition.Selector()
	if selector.IsZero() || selector.Find != "" {
		return false
	}
	elements, ok := c.systemElements(ctx, cfg)
	if !ok || len(matchSystemElements(elements, selector)) == 0 {
		return false
	}
	if c.systemMatchSink != nil {
		*c.systemMatchSink = true
	}
	return true
}

// systemTapFallback taps the system element a selector names, after the app
// tree and the web content both missed. It goes out as one plain tap at the
// centre of the element's frame, so a held, repeated, delayed, styled or
// multi-touch tap is left to the original failure rather than sent as
// something else.
//
// handled is false when the system tree has no such element, or could not be
// read; the caller then reports its own failure unchanged.
func (c CLI) systemTapFallback(ctx context.Context, cfg Config, req Automation, spec drivers.TapSpec) (okFields map[string]string, handled bool, err error) {
	if contextRequested(req.Context) || spec.Selector.IsZero() {
		return nil, false, nil
	}
	if spec.Count > 1 || spec.Touches > 1 || spec.Duration != 0 || spec.SemanticPress || spec.TapStyle != "" || spec.PreDelayMs != 0 || spec.PostDelayMs != 0 {
		return nil, false, nil
	}
	elements, ok := c.systemElements(ctx, cfg)
	if !ok {
		return nil, false, nil
	}
	selector := Selector{ID: spec.Selector.ID, Text: spec.Selector.Text, Value: spec.Selector.Value, Role: spec.ElementType}
	matches := matchSystemElements(elements, selector)
	if len(matches) == 0 {
		return nil, false, nil
	}
	if len(matches) > 1 {
		parts := make([]string, 0, len(matches))
		for _, m := range matches {
			parts = append(parts, normalizedRole(m.Role)+":"+m.Frame)
		}
		fields := map[string]string{
			"source":         "system",
			"system_matches": strconv.Itoa(len(matches)),
			"next":           "the selector names more than one element of the system UI (an alert, a sheet or a prompt drawn outside the app); add --element-type, or tap by coordinates (`mav ui tree --include-system` lists them with frames)",
		}
		if c.tapFallbackSink != nil {
			*c.tapFallbackSink = map[string]string{"next": fields["next"], "source": "system"}
		}
		return nil, true, Fail("selector_ambiguous", fields).Write(c.Stdout)
	}
	match := matches[0]
	x, y, w, h, frameOK := parseElementFrame(match.Frame)
	if !frameOK || w <= 0 || h <= 0 {
		return nil, false, nil
	}
	px, py := int(x+w/2), int(y+h/2)
	point := Automation{Command: "tap", Options: map[string]any{"X": px, "Y": py}}
	result, driver, tapErr := c.executeAutomation(ctx, cfg, "", point)
	if tapErr != nil {
		if c.tapFallbackSink != nil {
			*c.tapFallbackSink = map[string]string{"selector_via": "system", "source": "system", "selector_error": tapErr.Error()}
		}
		return nil, true, c.automationFailureWith(tapErr, map[string]string{"source": "system", "x": strconv.Itoa(px), "y": strconv.Itoa(py)})
	}
	if c.tapFallbackSink != nil {
		*c.tapFallbackSink = map[string]string{"selector_via": "system", "source": "system"}
	}
	fields := map[string]string{
		"driver":       driver,
		"source":       "system",
		"via":          "system",
		"x":            strconv.Itoa(px),
		"y":            strconv.Itoa(py),
		"matched_text": elementText(match),
		"role":         normalizedRole(match.Role),
	}
	if result.Receipt != nil {
		if b, err := json.Marshal(result.Receipt); err == nil {
			fields["receipt"] = string(b)
		}
	}
	return fields, true, nil
}
