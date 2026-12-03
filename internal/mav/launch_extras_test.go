package mav

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseOpenStepCarriesLaunchArgsAndEnv(t *testing.T) {
	flow, err := ParseFlow([]byte(`steps:
  - open:
      clearState: true
      args: ["-skipOnboarding", "-authToken", "${exec.session.token}", 42]
      env: { API_BASE_URL: "http://localhost:8080", RETRIES: 3, VERBOSE: true }
`))
	if err != nil {
		t.Fatal(err)
	}
	step := flow.Steps[0]
	if step.Action != "open" || step.Params["clearState"] != "true" {
		t.Fatalf("step=%+v", step)
	}
	if got := strings.Join(step.Launch.Args, "|"); got != "-skipOnboarding|-authToken|${exec.session.token}|42" {
		t.Fatalf("args=%q", got)
	}
	want := map[string]string{"API_BASE_URL": "http://localhost:8080", "RETRIES": "3", "VERBOSE": "true"}
	for name, value := range want {
		if step.Launch.Env[name] != value {
			t.Fatalf("env[%s]=%q want %q (all: %v)", name, step.Launch.Env[name], value, step.Launch.Env)
		}
	}
	// A value never lands in Params: that map is copied into step results.
	for key, value := range step.Params {
		if strings.Contains(value, "authToken") || strings.Contains(value, "localhost") {
			t.Fatalf("launch values leaked into Params[%s]=%q", key, value)
		}
	}
}

func TestParseRejectsLaunchArgsAndEnvOnOtherSteps(t *testing.T) {
	for _, body := range []string{
		"steps:\n  - tap: { id: Go, args: [x] }\n",
		"steps:\n  - exec: { cmd: echo hi, env: { A: b } }\n",
	} {
		_, err := ParseFlow([]byte(body))
		if err == nil || !strings.Contains(err.Error(), "step_field_unsupported") {
			t.Fatalf("body=%q err=%v", body, err)
		}
	}
}

func TestParseRejectsInvalidLaunchEnvName(t *testing.T) {
	for _, name := range []string{"1BAD", "HAS-DASH", "HAS SPACE", "A=B"} {
		_, err := ParseFlow([]byte("steps:\n  - open:\n      env: { \"" + name + "\": v }\n"))
		if err == nil || !strings.Contains(err.Error(), "open_env_name_invalid") {
			t.Fatalf("name=%q err=%v", name, err)
		}
	}
}

func TestExpandFlowEnvReachesLaunchArgsAndEnv(t *testing.T) {
	steps, err := expandFlowSteps([]FlowStep{{
		Action: "open",
		Params: map[string]string{},
		Launch: launchExtras{Args: []string{"-host", "${env.HOST}"}, Env: map[string]string{"URL": "${env.HOST}/api"}},
	}}, t.TempDir(), map[string]string{"HOST": "example.test"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	launch := steps[0].Launch
	if launch.Args[1] != "example.test" || launch.Env["URL"] != "example.test/api" {
		t.Fatalf("launch=%+v", launch)
	}
}

func launchExtrasProject(t *testing.T, launchCommand string) (string, *launchRecipeRunner) {
	t.Helper()
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.BundleID = "com.example.app"
	cfg.SimulatorUDID = "SIM"
	cfg.Launch = LaunchConfig{Mode: "custom", Commands: LaunchCommands{
		AppPath: "make ios-app-path",
		Install: `xcrun simctl install "$MAV_UDID" "$MAV_APP_PATH"`,
		Launch:  launchCommand,
	}}
	cfg.AllowShell = true // the flow below uses an exec step
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	return root, &launchRecipeRunner{
		tools:   map[string]bool{"xcrun": true, "axe": true},
		results: map[string]CommandResult{"make ios-app-path": {Stdout: "/tmp/App.app\n"}},
	}
}

func lastLaunch(runner *launchRecipeRunner) string {
	launch := ""
	for _, command := range runner.commands {
		if strings.Contains(command, "simctl launch") {
			launch = command
		}
	}
	return launch
}

// The use case of the issue, end to end: a token produced by an earlier step
// reaches the app on launch, after the recipe's own arguments and over the
// recipe's own environment, and the evidence names it without writing it.
func TestFlowOpenStepPassesPerStepArgsAndEnvToTheApp(t *testing.T) {
	root, runner := launchExtrasProject(t, `FOO=recipe BAR=kept xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID" -RecipeFlag`)
	flowPath := filepath.Join(root, "flow.yaml")
	flow := `steps:
  - exec: { cmd: "printf '{\"token\":\"%s-token\"}' s3cr3t", out: session }
  - open:
      args: ["-skipOnboarding", "-authToken", "${exec.session.token}"]
      env: { FOO: stepvalue, API_BASE_URL: "http://localhost:8080" }
`
	if err := os.WriteFile(flowPath, []byte(flow), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"run", flowPath}); err != nil {
		t.Fatalf("err=%v out=%s", err, out.String())
	}
	launch := lastLaunch(runner)
	if launch == "" {
		t.Fatalf("no launch ran: %v", runner.commands)
	}
	if !strings.HasSuffix(launch, "com.example.app -RecipeFlag -skipOnboarding -authToken s3cr3t-token") {
		t.Fatalf("step args must follow the recipe's: %q", launch)
	}
	for _, want := range []string{"SIMCTL_CHILD_FOO=stepvalue", "SIMCTL_CHILD_BAR=kept", "SIMCTL_CHILD_API_BASE_URL=http://localhost:8080"} {
		if !strings.Contains(launch, want) {
			t.Fatalf("launch=%q missing %q", launch, want)
		}
	}
	if strings.Contains(launch, "SIMCTL_CHILD_FOO=recipe") {
		t.Fatalf("the step must override the recipe's variable: %q", launch)
	}
	trail := readCommandsTrail(t, root)
	if !strings.Contains(trail, "launch.launch driver=simctl env=API_BASE_URL,BAR,FOO args=4") {
		t.Fatalf("the trail must name variables and count arguments:\n%s", trail)
	}
	for _, secret := range []string{"s3cr3t-token", "localhost:8080", "stepvalue"} {
		if strings.Contains(trail, secret) || strings.Contains(out.String(), "s3cr3t-token") {
			t.Fatalf("values must not reach the evidence (%q):\n%s\n%s", secret, trail, out.String())
		}
	}
}

// With no recipe launch command mav launches through its driver by itself, and
// the step's extras are all the app gets.
func TestFlowOpenStepArgsWithDriverOnlyRecipe(t *testing.T) {
	root, runner := launchExtrasProject(t, "")
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte("steps:\n  - open: { args: [\"-flag\", \"a b\"], env: { X: y } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"run", flowPath}); err != nil {
		t.Fatalf("err=%v out=%s", err, out.String())
	}
	launch := lastLaunch(runner)
	if !strings.HasSuffix(launch, "com.example.app -flag a b") || !strings.Contains(launch, "SIMCTL_CHILD_X=y") {
		t.Fatalf("launch=%q (all: %v)", launch, runner.commands)
	}
}

// Extras belong to the step that wrote them: the next open launches clean.
func TestFlowOpenStepExtrasDoNotLeakIntoTheNextOpen(t *testing.T) {
	root, runner := launchExtrasProject(t, `xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"`)
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte("steps:\n  - open: { args: [\"-first\"], env: { ONLY_FIRST: 1 } }\n  - open: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"run", flowPath}); err != nil {
		t.Fatalf("err=%v out=%s", err, out.String())
	}
	launch := lastLaunch(runner)
	if strings.Contains(launch, "-first") || strings.Contains(launch, "ONLY_FIRST") {
		t.Fatalf("second open inherited the first's extras: %q", launch)
	}
}

// A recipe that launches through its own shell script cannot be handed
// arguments: failing says so, launching without them would hide it.
func TestFlowOpenStepExtrasFailWhenTheRecipeLaunchesThroughAShell(t *testing.T) {
	root, runner := launchExtrasProject(t, `./launch-wrapper.sh`)
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte("steps:\n  - open: { args: [\"-x\"] }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"run", flowPath}))
	if got := out.String(); !strings.Contains(got, "open_launch_extras_unsupported") {
		t.Fatalf("got %q", got)
	}
	for _, command := range runner.commands {
		if strings.Contains(command, "launch-wrapper.sh") || strings.Contains(command, "make ios-app-path") {
			t.Fatalf("nothing may run before the refusal: %q", command)
		}
	}
}

func TestFlowOpenStepMissingBindingFailsBeforeLaunching(t *testing.T) {
	root, runner := launchExtrasProject(t, "")
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte("steps:\n  - open: { args: [\"${exec.nothing.token}\"] }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"run", flowPath}))
	if lastLaunch(runner) != "" {
		t.Fatalf("launched despite an unresolved binding: %v", runner.commands)
	}
	if !strings.Contains(out.String(), "exec_binding_missing") {
		t.Fatalf("got %q", out.String())
	}
}
