package mav

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Flow control beyond "is it on the screen": a counted `repeat` step and
// value comparisons (`equals` / `notEquals`) on `when`.
//
// Both exist so a flow can be written as it reads. Without `repeat` a
// "do this three times" block has to be unrolled by hand; without a
// comparison `when` could only branch on what the accessibility tree shows,
// never on a value an earlier `exec` or `extract` step bound.

// flowRepeatMaxTimes caps a counted repeat. A flow that needs more than this
// is a polling loop, which is what whileNotVisible is for; the cap turns a
// typo (times: 10000000) into a refusal instead of a run that never ends.
const flowRepeatMaxTimes = 1000

// Comparison operators a `when` step can apply to two strings.
const (
	flowCompareEquals    = "equals"
	flowCompareNotEquals = "notEquals"
)

// FlowComparison is one `equals` / `notEquals` condition of a `when` step. Both
// sides are plain strings; they are usually a ${...} binding and a literal and
// are resolved just before the step runs, so a value bound earlier in the same
// flow is visible.
type FlowComparison struct {
	Op    string
	Left  string
	Right string
}

type flowRepeatPayload struct {
	Times string `yaml:"times"`
}

// parseRepeatFlowStepNode parses `repeat: { times: N, do: [...] }`. As with
// whileNotVisible, `do` may sit next to `repeat:` instead of inside it.
func parseRepeatFlowStepNode(node yaml.Node, repeatNode *yaml.Node) (FlowStep, error) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if key != "repeat" && key != "do" {
			return FlowStep{}, fmt.Errorf("repeat_field_unknown field=%s", key)
		}
	}
	if repeatNode.Kind != yaml.MappingNode {
		return FlowStep{}, fmt.Errorf("repeat_times_missing")
	}
	for i := 0; i+1 < len(repeatNode.Content); i += 2 {
		key := repeatNode.Content[i].Value
		if key != "times" && key != "do" {
			return FlowStep{}, fmt.Errorf("repeat_field_unknown field=%s", key)
		}
	}
	var doNode *yaml.Node
	if nested, ok := mappingValue(*repeatNode, "do"); ok {
		doNode = nested
	} else if top, ok := mappingValue(node, "do"); ok {
		doNode = top
	}
	var payload flowRepeatPayload
	if err := repeatNode.Decode(&payload); err != nil {
		return FlowStep{}, err
	}
	times := strings.TrimSpace(payload.Times)
	if times == "" {
		return FlowStep{}, fmt.Errorf("repeat_times_missing")
	}
	// A binding (${params.n}) is only known at run time and is checked then.
	if !isFlowBinding(times) {
		if _, err := parseRepeatTimes(times, false); err != nil {
			return FlowStep{}, err
		}
	}
	if doNode == nil || doNode.Kind != yaml.SequenceNode || len(doNode.Content) == 0 {
		return FlowStep{}, fmt.Errorf("repeat_do_missing")
	}
	steps := make([]FlowStep, 0, len(doNode.Content))
	for _, child := range doNode.Content {
		step, err := parseFlowStepNode(*child)
		if err != nil {
			return FlowStep{}, err
		}
		if step.Action == "open" || step.Action == "exec" {
			return FlowStep{}, fmt.Errorf("repeat_child_unsupported action=%s", step.Action)
		}
		steps = append(steps, step)
	}
	return FlowStep{Action: "repeat", Params: map[string]string{"times": times}, Do: steps}, nil
}

// parseRepeatTimes validates a repeat count. A literal in the flow file must be
// at least 1 (zero is almost certainly a typo); a count that arrives through a
// binding may be 0, which is the natural "nothing to do" answer.
func parseRepeatTimes(raw string, allowZero bool) (int, error) {
	times, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("repeat_times_invalid")
	}
	if times < 0 || (times == 0 && !allowZero) || times > flowRepeatMaxTimes {
		return 0, fmt.Errorf("repeat_times_invalid")
	}
	return times, nil
}

// flowComparisonsFromPayload reads the `equals` / `notEquals` entries of a
// `when` condition. Each must be a list of exactly two strings.
func flowComparisonsFromPayload(equals, notEquals []string) ([]FlowComparison, error) {
	var out []FlowComparison
	for _, entry := range []struct {
		op     string
		values []string
	}{{flowCompareEquals, equals}, {flowCompareNotEquals, notEquals}} {
		if entry.values == nil {
			continue
		}
		if len(entry.values) != 2 {
			return nil, fmt.Errorf("when_%s_invalid: expected exactly two values", entry.op)
		}
		out = append(out, FlowComparison{Op: entry.op, Left: entry.values[0], Right: entry.values[1]})
	}
	return out, nil
}

func expandFlowComparisonsEnv(comparisons []FlowComparison, env map[string]string) ([]FlowComparison, error) {
	if len(comparisons) == 0 {
		return comparisons, nil
	}
	out := make([]FlowComparison, len(comparisons))
	for i, comparison := range comparisons {
		var err error
		comparison.Left, err = expandEnvString(comparison.Left, env)
		if err != nil {
			return nil, err
		}
		comparison.Right, err = expandEnvString(comparison.Right, env)
		if err != nil {
			return nil, err
		}
		out[i] = comparison
	}
	return out, nil
}

func substituteExecBindingsInComparisons(comparisons []FlowComparison, bindings flowExecBindings) ([]FlowComparison, error) {
	if len(comparisons) == 0 {
		return comparisons, nil
	}
	out := make([]FlowComparison, len(comparisons))
	for i, comparison := range comparisons {
		var err error
		comparison.Left, err = substituteExecBindings(comparison.Left, bindings)
		if err != nil {
			return nil, err
		}
		comparison.Right, err = substituteExecBindings(comparison.Right, bindings)
		if err != nil {
			return nil, err
		}
		out[i] = comparison
	}
	return out, nil
}

func flowComparisonsHold(comparisons []FlowComparison) bool {
	for _, comparison := range comparisons {
		same := comparison.Left == comparison.Right
		if comparison.Op == flowCompareNotEquals {
			same = !same
		}
		if !same {
			return false
		}
	}
	return true
}

// evaluateWhenCondition decides whether a `when` step runs its block. Value
// comparisons are checked first because they cost nothing; the screen is only
// read when the step also names something to look for, so a `when` that only
// compares values never touches the simulator.
func (c CLI) evaluateWhenCondition(ctx context.Context, step FlowStep, prefer string) (bool, error) {
	if !flowComparisonsHold(step.Compare) {
		return false, nil
	}
	if len(step.Compare) > 0 && !whenHasScreenCondition(step) {
		return true, nil
	}
	return c.evaluateConditionSet(ctx, step.Params, step.Any, step.All, step.Not, prefer)
}

func whenHasScreenCondition(step FlowStep) bool {
	return step.Params["text"] != "" || step.Params["id"] != "" || step.Params["value"] != "" ||
		step.Params["changedFrom"] != "" || len(step.Any) > 0 || len(step.All) > 0 || step.Not != nil
}

func (c CLI) executeRepeatFlowStepBoundWithOptions(ctx context.Context, opts GlobalOptions, run RunState, index int, step FlowStep, bindings flowExecBindings) (map[string]string, error) {
	if len(step.Do) == 0 {
		return nil, fmt.Errorf("repeat_do_missing")
	}
	fields := copyParams(step.Params)
	times, err := parseRepeatTimes(step.Params["times"], true)
	if err != nil {
		return fields, err
	}
	iterations := 0
	executed := 0
	skippedChildren := 0
	finish := func() {
		fields["iterations"] = strconv.Itoa(iterations)
		fields["executed"] = strconv.Itoa(executed)
		if skippedChildren > 0 {
			fields["skipped_children"] = strconv.Itoa(skippedChildren)
		}
	}
	for iteration := 1; iteration <= times; iteration++ {
		if err := ctx.Err(); err != nil {
			finish()
			return fields, err
		}
		iterations = iteration
		for childIndex, child := range step.Do {
			childStart := time.Now()
			var childFields map[string]string
			var err error
			// The bound executor wraps onFailure/optional-skip, retry and After
			// around the plain one, and substitutes bindings per run of the
			// child, so a value an earlier iteration bound is seen by the next.
			if bindings != nil {
				childFields, err = c.executeFlowStepBoundWithOptions(ctx, opts, run, childIndex+1, child, bindings)
			} else {
				childFields, err = c.executeFlowStepWithOptions(ctx, opts, run, childIndex+1, child)
			}
			elapsed := time.Since(childStart)
			if err != nil {
				finish()
				fields["iteration"] = strconv.Itoa(iteration)
				fields["child_step"] = strconv.Itoa(childIndex + 1)
				fields["child_action"] = child.Action
				fields["child_code"] = err.Error()
				for key, value := range childFields {
					fields["child_"+key] = value
				}
				return fields, err
			}
			childStatus := "ok"
			if childFields["skipped"] == "true" {
				childStatus = "skipped"
				skippedChildren++
			} else {
				executed++
			}
			recorded := copyParams(childFields)
			recorded["iteration"] = strconv.Itoa(iteration)
			appendFlowStep(run, index, "repeat."+child.Action, elapsed, childStatus, recorded)
		}
	}
	finish()
	return fields, nil
}
