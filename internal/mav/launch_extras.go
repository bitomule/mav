package mav

import (
	"fmt"
	"strings"
)

// A flow's `open` step can carry its own launch arguments and environment:
//
//	- open:
//	    args: ["-authToken", "${exec.session.token}"]
//	    env: { API_BASE_URL: "http://localhost:8080" }
//
// They are the per-step counterpart of what the launch recipe writes after the
// bundle id and in front of the command. They are appended to the recipe's
// arguments and layered over the recipe's environment, and they only exist on
// the route where mav hands the launch to a driver: a shell command is the
// recipe author's own and mav has no place in it to put them.

// launchExtras is what one `open` step adds to the recipe's launch.
type launchExtras struct {
	Args []string
	Env  map[string]string
}

func (e launchExtras) empty() bool { return len(e.Args) == 0 && len(e.Env) == 0 }

// withLaunchExtras returns a copy of the CLI whose next launch carries the
// step's arguments and environment. It is a copy on purpose: the extras belong
// to one `open` step and must not leak into the next one.
func (c CLI) withLaunchExtras(extras launchExtras) CLI {
	c.launchExtras = extras
	return c
}

// validateLaunchEnvName applies the shell's name rule, the same one a recipe's
// `NAME=value` prefix is held to. A name that breaks it would reach the driver
// as a malformed SIMCTL_CHILD_ variable and be dropped without a word.
func validateLaunchEnvName(name string) error {
	if parsed, value, ok := splitAssignment(name + "="); !ok || parsed != name || value != "" {
		return fmt.Errorf("open_env_name_invalid name=%q: use letters, digits and underscores, not starting with a digit", name)
	}
	return nil
}

// validateLaunchExtras is the parse-time check: what can be known about the
// step without running anything.
func validateLaunchExtras(extras launchExtras) error {
	for name := range extras.Env {
		if err := validateLaunchEnvName(name); err != nil {
			return err
		}
	}
	return nil
}

// applyLaunchExtras layers the step's extras onto a driver-bound launch step.
// Arguments go after the recipe's; for a variable both set, the step wins,
// since it is the more specific of the two and may hold a value that only
// exists at this point of the flow.
func applyLaunchExtras(step *launchStep, extras launchExtras) {
	if len(extras.Args) > 0 {
		step.Args = append(append([]string(nil), step.Args...), extras.Args...)
	}
	if len(extras.Env) > 0 {
		merged := make(map[string]string, len(step.Env)+len(extras.Env))
		for name, value := range step.Env {
			merged[name] = value
		}
		for name, value := range extras.Env {
			merged[name] = value
		}
		step.Env = merged
	}
}

// launchExtrasNeedDriver is the failure for a step that asked for arguments or
// environment while the recipe launches through the shell. Delivering them is
// not possible there, and launching without them would start the app in a
// state the flow did not ask for, so the step fails instead.
func launchExtrasNeedDriver(extras launchExtras) CommandResult {
	what := []string{}
	if len(extras.Args) > 0 {
		what = append(what, "args")
	}
	if len(extras.Env) > 0 {
		what = append(what, "env")
	}
	err := fmt.Errorf("open_launch_extras_unsupported")
	return CommandResult{
		Stderr: "open_launch_extras_unsupported: this open step sets " + strings.Join(what, " and ") +
			", but launch.commands.launch runs in a shell that mav does not rewrite; next: leave launch.commands.launch empty or use xcrun simctl launch \"$MAV_UDID\" \"$MAV_BUNDLE_ID\" so mav launches through its driver, or move the arguments into the recipe",
		Code: 1,
		Err:  err,
	}
}

// mapLaunchExtras rewrites every argument and variable value with fn, which is
// how both `${env.X}` and `${exec.x.y}` reach them. Names are not rewritten: a
// binding that decided which variable is set would be a flow nobody can read.
func mapLaunchExtras(extras launchExtras, fn func(string) (string, error)) (launchExtras, error) {
	if extras.empty() {
		return extras, nil
	}
	out := launchExtras{}
	if extras.Args != nil {
		out.Args = make([]string, len(extras.Args))
		for i, arg := range extras.Args {
			value, err := fn(arg)
			if err != nil {
				return launchExtras{}, err
			}
			out.Args[i] = value
		}
	}
	if extras.Env != nil {
		out.Env = make(map[string]string, len(extras.Env))
		for name, raw := range extras.Env {
			value, err := fn(raw)
			if err != nil {
				return launchExtras{}, err
			}
			out.Env[name] = value
		}
	}
	return out, nil
}
