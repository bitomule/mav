package mav

import (
	"fmt"
	"strings"
)

// Shorthands that read like the flow authors' intent and compile down to
// steps the executor already runs.

// pressKeyCodes maps the `press:` key shorthands to USB HID usage codes.
var pressKeyCodes = map[string]int{
	"enter": 40, "return": 40,
	"escape": 41, "esc": 41,
	"backspace": 42, "delete": 42,
	"tab":   43,
	"space": 44,
}

// pressHardwareButtons are the buttons `press` already drove through its
// `button` parameter; the scalar form accepts them too.
var pressHardwareButtons = map[string]bool{
	"home": true, "lock": true, "volume_up": true, "volume_down": true,
}

// maxEraseCharacters bounds `erase: { characters: N }` so a typo cannot queue
// a key sequence of absurd length.
const maxEraseCharacters = 1000

// parsePressScalarStep turns `press: enter` into a key step and
// `press: home` into the hardware-button step.
func parsePressScalarStep(value string) (FlowStep, bool) {
	name := strings.ToLower(strings.TrimSpace(value))
	if code, ok := pressKeyCodes[name]; ok {
		req := Automation{Command: "key", Options: map[string]any{"code": code}}
		return FlowStep{Action: "automation", Automation: &req, Params: map[string]string{}}, true
	}
	if pressHardwareButtons[name] {
		return FlowStep{Action: "press", Params: map[string]string{"button": name}}, true
	}
	return FlowStep{}, false
}

// eraseCharactersStep deletes exactly n characters from whatever holds focus
// by sending n backspaces.
func eraseCharactersStep(raw string) (FlowStep, error) {
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &n); err != nil || n <= 0 || n > maxEraseCharacters {
		return FlowStep{}, fmt.Errorf("erase_characters_invalid: expected an integer from 1 to %d", maxEraseCharacters)
	}
	codes := make([]int, n)
	for i := range codes {
		codes[i] = pressKeyCodes["backspace"]
	}
	req := Automation{Command: "keySequence", Options: map[string]any{"codes": codes}}
	return FlowStep{Action: "automation", Automation: &req, Params: map[string]string{}}, nil
}

// overlayConditionShorthands folds the top-level text predicates of a
// wait-like step (`wait: { textRegex: ... }`) into its selector, so they do
// not need a `waitUntil: { any: [...] }` wrapper.
func overlayConditionShorthands(action string, where Selector, params map[string]string, textContains, textStartsWith, textRegex, valueContains string) Selector {
	switch action {
	case "wait", "assert", "assertCount", "scrollUntil":
	default:
		return where
	}
	if textContains == "" && textStartsWith == "" && textRegex == "" && valueContains == "" {
		return where
	}
	if where.IsZero() {
		where = selectorFromLegacy(params)
	}
	if textContains != "" {
		where.TextContains = textContains
	}
	if textStartsWith != "" {
		where.TextStartsWith = textStartsWith
	}
	if textRegex != "" {
		where.TextRegex = textRegex
	}
	if valueContains != "" {
		where.ValueContains = valueContains
	}
	return where
}
