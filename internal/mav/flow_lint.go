package mav

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bitomule/mav/internal/mav/codes"
)

type flowLintIssue struct {
	Severity string
	Step     int
	Code     string
	Message  string
}

func (c CLI) flow(ctx context.Context, opts GlobalOptions, args []string) error {
	_ = ctx
	if len(args) == 0 {
		return Fail("flow_command_missing", map[string]string{"usage": "mav flow lint flow.yaml"}).Write(c.Stdout)
	}
	switch args[0] {
	case "lint":
		return c.flowLint(opts, args[1:])
	default:
		return Fail("flow_unknown_command", map[string]string{"command": args[0], "usage": "mav flow lint flow.yaml"}).Write(c.Stdout)
	}
}

func (c CLI) flowLint(opts GlobalOptions, args []string) error {
	path := firstNonFlagArg(args)
	if path == "" {
		return Fail("flow_missing", map[string]string{"usage": "mav flow lint flow.yaml"}).Write(c.Stdout)
	}
	flow, err := LoadFlow(path)
	if err != nil {
		return FailCode(codes.FlowLintFailed, map[string]string{"file": path, "errors": "1", "warnings": "0", "error": err.Error()}).Write(c.Stdout)
	}
	cfg, _ := LoadConfig(c.Root)
	issues := lintFlow(flow, cfg)
	errors, warnings := countLintIssues(issues)
	if opts.Raw || hasFlag(args, "--raw") {
		for _, issue := range issues {
			fmt.Fprintf(c.Stdout, "%s step=%d code=%s message=%q\n", issue.Severity, issue.Step, issue.Code, issue.Message)
		}
	}
	fields := map[string]string{
		"file":     filepath.Clean(path),
		"errors":   strconv.Itoa(errors),
		"warnings": strconv.Itoa(warnings),
	}
	if errors > 0 {
		return FailCode(codes.FlowLintFailed, fields).Write(c.Stdout)
	}
	return c.OK("flow.lint", fields).Write(c.Stdout)
}

func lintFlow(flow Flow, cfg Config) []flowLintIssue {
	var issues []flowLintIssue
	var walk func([]FlowStep)
	stepIndex := 0
	walk = func(steps []FlowStep) {
		for _, step := range steps {
			stepIndex++
			issues = append(issues, lintFlowStep(stepIndex, step, cfg)...)
			if len(step.Do) > 0 {
				walk(step.Do)
			}
		}
	}
	walk(flow.Steps)
	issues = append(issues, lintNetworkMockFlow(flow)...)
	return issues
}

func lintFlowStep(index int, step FlowStep, cfg Config) []flowLintIssue {
	var issues []flowLintIssue
	add := func(severity, code, message string) {
		issues = append(issues, flowLintIssue{Severity: severity, Step: index, Code: code, Message: message})
	}
	lintNetworkMockStep(step, cfg, add)
	lintNetworkMockAssertStep(step, add)
	switch step.Action {
	case "delay", "sleep":
		if _, err := time.ParseDuration(step.Params["duration"]); err != nil {
			add("error", "duration_invalid", "delay/sleep requires a valid duration")
		}
	case "wait", "waitUntil", "whileNotVisible":
		if timeout := step.Params["timeout"]; timeout != "" {
			if _, err := time.ParseDuration(timeout); err != nil {
				add("error", "timeout_invalid", "timeout must be a valid duration")
			}
		}
	case "tap":
		if step.Params["text"] != "" && step.Params["id"] == "" {
			add("warning", "tap_text_fragile", "tap by text is localization/copy fragile; prefer accessibility id")
		}
	case "evidence.step":
		if strings.TrimSpace(step.Params["note"]) == "" {
			add("warning", "evidence_note_missing", "evidence.step should explain the assertion")
		}
	case "sim.appearance":
		// The step reaches simctl through `mav sim appearance`, which only
		// answers to light|dark. Linting it here means a screenshot flow
		// fails at lint time instead of halfway through a capture matrix.
		appearance := step.Params["appearance"]
		if !isFlowBinding(appearance) && appearance != "light" && appearance != "dark" {
			add("error", "appearance_invalid", fmt.Sprintf("sim.appearance requires appearance: light|dark, got %q", appearance))
		}
	case "sim.hinge":
		literal, bound := unboundParams(step.Params)
		if problem := hingeFlowProblem(literal, bound); problem != "" {
			add("error", "hinge_invalid", problem)
		}
	case "sim.language.set":
		// A bare subtag ("fr") is not rejected by simctl -- iOS takes it and
		// falls back to English -- so the only place it can be caught is
		// here, before a whole capture matrix runs in the wrong language.
		language := step.Params["language"]
		locale := step.Params["locale"]
		if !isFlowBinding(language) {
			if strings.TrimSpace(language) == "" {
				add("error", "sim_language_missing", "sim.language.set requires language, such as fr-FR")
			} else if !strings.Contains(language, "-") && !isFlowBinding(locale) && localeRegion(locale) == "" {
				add("error", "sim_language_region_missing", fmt.Sprintf("sim.language.set needs a region, in the language tag (%s-XX) or in locale (%s_XX); a bare subtag falls back to English silently", language, language))
			}
		}
	case "sim.statusbar.set":
		// Validated by the parser the executor itself uses, so the linter
		// cannot drift from what a run would accept.
		literal, bound := unboundParams(step.Params)
		if _, _, failure := statusBarSpecFromArgs(statusBarFlowArgs(literal)); failure != nil {
			// A step whose only field is a binding is not a step with no
			// fields; everything else is judged exactly as a run judges it.
			if !bound || failure.Code != "status_bar_fields_missing" {
				add("error", failure.Code, statusBarLintMessage(*failure))
			}
		}
	case "sim.statusbar.clear":
		if keys := statusBarParamsIn(step.Params); len(keys) > 0 {
			add("warning", "status_bar_clear_params_ignored", fmt.Sprintf("sim.statusbar.clear resets the whole status bar and ignores %s", strings.Join(keys, ", ")))
		}
	case "open":
		if raw := step.Params["permissions"]; raw != "" && !isFlowBinding(raw) {
			if _, err := parsePermissions(raw); err != nil {
				add("error", "permissions_invalid", err.Error())
			}
		}
	case "sim.media.add":
		files := splitFlowFiles(step.Params["files"])
		if len(files) == 0 {
			add("error", "media_files_missing", "sim.media.add requires files: [path, ...]")
		}
		for _, file := range files {
			if problem := lintFlowFile(file); problem != "" {
				add("error", "media_file_missing", problem)
			}
		}
	case "sim.push":
		payload := step.Params["payload"]
		if payload == "" {
			add("error", "push_payload_missing", "sim.push requires payload: path to a JSON file with an aps object")
		} else if problem := lintFlowFile(payload); problem != "" {
			add("error", "push_payload_missing", problem)
		}
	case "exec":
		if !cfg.AllowShell {
			add("error", "exec_requires_allow_shell", "exec steps require allow_shell: true in .mav/config.yaml")
		}
		if flowBoolParam(step.Params, "background") {
			if step.Params["name"] == "" {
				add("error", "exec_background_name_missing", "a background exec needs a name, so exec.stop can stop it")
			}
			if step.Params["out"] != "" {
				add("error", "exec_out_unsupported", "a background exec has no final stdout to bind; read ${exec.NAME.stdout} instead")
			}
		}
	case "exec.stop":
		if step.Params["name"] == "" {
			add("error", "exec_stop_name_missing", "exec.stop needs the name of the background exec to stop")
		}
	}
	// A check is not something `find` can do, and the run says so too --- but
	// a lint error is read before a flow has spent a simulator, and it is the
	// only place there is room to say what to write instead.
	switch step.Action {
	case "wait", "waitUntil", "assert", "assertCount", "when", "whileNotVisible":
		if step.Where.Find != "" {
			add("error", "find_unsupported_in_condition",
				step.Action+" is a check, and find answers with an element or an abstention, not with true or false; assert on what the element leaves on the screen (id, text, value) instead")
		}
	}
	if (step.Action == "wait" || step.Action == "when" || step.Action == "whileNotVisible") &&
		step.Params["id"] == "" && step.Params["text"] == "" && step.Params["value"] == "" && step.Where.IsZero() && len(step.Any) == 0 &&
		!(step.Action == "when" && len(step.Compare) > 0) {
		add("error", "wait_target_missing", "wait-like steps require id, text, value, or any (a when step may use equals or notEquals instead)")
	}
	return issues
}

func countLintIssues(issues []flowLintIssue) (int, int) {
	errors, warnings := 0, 0
	for _, issue := range issues {
		if issue.Severity == "error" {
			errors++
		} else if issue.Severity == "warning" {
			warnings++
		}
	}
	return errors, warnings
}

func firstNonFlagArg(args []string) string {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			return arg
		}
	}
	return ""
}

// statusBarLintMessage turns a status bar parse failure into lint prose that
// names the YAML key, not the CLI flag the step was translated into.
func statusBarLintMessage(failure Output) string {
	key := statusBarParamForFlag(failure.Fields["flag"])
	switch failure.Code {
	case "status_bar_preset_invalid":
		return fmt.Sprintf("preset %q is not a known preset (allowed: %s)", failure.Fields["preset"], failure.Fields["allowed"])
	case "status_bar_value_invalid":
		return fmt.Sprintf("%s: %q is not allowed (allowed: %s)", key, failure.Fields["value"], failure.Fields["allowed"])
	case "status_bar_value_missing":
		return fmt.Sprintf("%s needs a value", key)
	case "status_bar_fields_missing":
		return "sim.statusbar.set needs preset or at least one status bar field"
	default:
		return failure.Code
	}
}

// isFlowBinding reports a value the run resolves for itself -- ${params.x},
// ${vars.x}, ${exec.x}. Its literal spelling says nothing about what the step
// will actually be handed, so lint has to let it through: a matrix
// parameterised on light/dark is the first thing anyone writes here, and
// rejecting it would make the lint unusable for the flows it exists for.
func isFlowBinding(value string) bool {
	return strings.Contains(value, "${")
}

// unboundParams keeps only the params the linter can judge. The bool reports
// whether any were dropped, because a step whose single field is a binding is
// not a step with no fields.
func unboundParams(params map[string]string) (map[string]string, bool) {
	kept := map[string]string{}
	bound := false
	for key, value := range params {
		if isFlowBinding(value) {
			bound = true
			continue
		}
		kept[key] = value
	}
	return kept, bound
}

func statusBarParamForFlag(flag string) string {
	pairs := statusBarFlowFlags()
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i] == flag {
			return pairs[i+1]
		}
	}
	return strings.TrimPrefix(flag, "--")
}

// statusBarParamsIn lists the status bar keys a step actually carries, sorted
// so the lint message is stable across runs.
func statusBarParamsIn(params map[string]string) []string {
	pairs := statusBarFlowFlags()
	var keys []string
	for i := 1; i < len(pairs); i += 2 {
		if params[pairs[i]] != "" {
			keys = append(keys, pairs[i])
		}
	}
	sort.Strings(keys)
	return keys
}

// lintFlowFile checks a file a step will hand to the simulator. Only a path
// the loader already made absolute (relative to the flow) is checked: a bound
// one is the run's to resolve, and a relative one was never resolved.
func lintFlowFile(path string) string {
	if isFlowBinding(path) || !filepath.IsAbs(path) {
		return ""
	}
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return path + " is not a file"
	}
	return ""
}
