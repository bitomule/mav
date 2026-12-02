package mav

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// A field that fetches suggestions on every keystroke can drop characters when
// the whole text arrives in one burst. `type` therefore accepts an opt-in pause
// between characters:
//
//	mav ui type "Kitchen table" --delay-per-char 100ms
//	- type: { text: "Kitchen table", delayPerChar: 100ms }
//
// Without it nothing changes: the text is handed to the driver in one call.
// With it each character is its own driver call, and the pause sits between two
// characters - never before the first one or after the last, so a one-character
// text costs no time at all.

const (
	typeDelayFlag = "--delay-per-char"
	// maxTypeDelayPerChar keeps a typo (`100s` for `100ms`) from turning a
	// short text into a stalled run.
	maxTypeDelayPerChar = 5 * time.Second
)

// parseTypeDelay reads `100ms`, `0.1s` or a bare number of milliseconds -
// the same spellings a flow accepts for a duration. Unlike parseFlowDuration,
// a value it cannot read is an error, not a silent fallback to "no delay":
// the caller asked for a pause and would otherwise never learn it was ignored.
func parseTypeDelay(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("a duration is required, like 100ms")
	}
	var delay time.Duration
	if d, err := time.ParseDuration(value); err == nil {
		delay = d
	} else if ms, err := strconv.ParseFloat(value, 64); err == nil && !math.IsNaN(ms) && !math.IsInf(ms, 0) {
		delay = time.Duration(ms * float64(time.Millisecond))
	} else {
		return 0, fmt.Errorf("%q is not a duration; use 100ms, 0.1s or a number of milliseconds", value)
	}
	if delay < 0 {
		return 0, fmt.Errorf("%q is negative", value)
	}
	if delay > maxTypeDelayPerChar {
		return 0, fmt.Errorf("%q is over the %s limit per character", value, maxTypeDelayPerChar)
	}
	return delay, nil
}

// splitTypeDelayFlag removes `--delay-per-char VALUE` (or `=VALUE`) from args
// and returns its value. present says whether the flag was there at all, so an
// empty value is reported rather than mistaken for absence.
func splitTypeDelayFlag(args []string) (rest []string, value string, present bool) {
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == typeDelayFlag:
			present = true
			value = ""
			if i+1 < len(args) {
				value = args[i+1]
				i++
			}
		case strings.HasPrefix(arg, typeDelayFlag+"="):
			present = true
			value = strings.TrimPrefix(arg, typeDelayFlag+"=")
		default:
			rest = append(rest, arg)
		}
	}
	return rest, value, present
}

// typeWithDelay types spec.Text one character at a time, pausing delay between
// characters. It returns how many bytes of the text were sent, which on error
// is how far it got. The selector only goes with the first character: it is
// what focuses the field, and the rest must land where the first one did.
// wait is a parameter so a test does not sleep.
func typeWithDelay(ctx context.Context, td drivers.TypeDriver, target drivers.Target, spec drivers.TextSpec, delay time.Duration, wait func(context.Context, time.Duration) error) (int, error) {
	sent := 0
	first := true
	for _, r := range spec.Text {
		if !first {
			if err := wait(ctx, delay); err != nil {
				return sent, err
			}
		}
		piece := spec
		piece.Text = string(r)
		if !first {
			piece.Selector = drivers.ElementSelector{}
		}
		if err := td.Type(ctx, target, piece); err != nil {
			return sent, err
		}
		sent += len(piece.Text)
		first = false
	}
	return sent, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// validateTypeDelayParam rejects a bad `delayPerChar` when the flow loads,
// rather than at the step, which could be minutes into a run.
func validateTypeDelayParam(index int, step FlowStep) error {
	value, ok := step.Params["delayPerChar"]
	if !ok {
		return nil
	}
	if step.Action != "type" {
		return fmt.Errorf("steps[%d].%s.delayPerChar: only belongs on a type step", index, step.Action)
	}
	if _, err := parseTypeDelay(value); err != nil {
		return fmt.Errorf("steps[%d].type.delayPerChar: %w", index, err)
	}
	return nil
}
