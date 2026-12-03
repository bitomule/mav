package mav

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePermissionsCanonicalForm(t *testing.T) {
	for _, tc := range []struct{ raw, spec string }{
		{"all", "all"},
		{"notifications=allow,location=always", "location=always,notifications=allow"},
		{" photos = add , contacts=limited ", "contacts=limited,photos=add"},
		{"camera=unset,microphone=unset", "camera=unset,microphone=unset"},
		{"location=inuse", "location=inuse"},
	} {
		plan, err := parsePermissions(tc.raw)
		if err != nil {
			t.Fatalf("%q: %v", tc.raw, err)
		}
		if plan.spec != tc.spec {
			t.Fatalf("%q: spec=%q want %q", tc.raw, plan.spec, tc.spec)
		}
	}
}

func TestParsePermissionsRefusesWhatNoDriverCanDo(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"bluetooth=allow", "unknown"},
		{"notifications=deny", "no tool can store a refusal"},
		{"location=sometimes", "location takes"},
		{"notifications", "not service=value"},
		{"camera=allow,camera=unset", "given twice"},
		{"all=allow", "whole set"},
		{"", "empty"},
	} {
		if _, err := parsePermissions(tc.raw); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%q: err=%v, want it to mention %q", tc.raw, err, tc.want)
		}
	}
}

func permissionsRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.BundleID = "com.example.app"
	cfg.SimulatorUDID = "SIM"
	cfg.Launch = LaunchConfig{Mode: "custom", Commands: LaunchCommands{
		AppPath: "make ios-app-path",
		Install: `xcrun simctl install "$MAV_UDID" "$MAV_APP_PATH"`,
		Launch:  `xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"`,
	}}
	cfg.Fixtures = map[string][]string{"seed": {"make seed-db"}}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	return root
}

func indexOfCommand(commands []string, fragment string) int {
	for i, command := range commands {
		if strings.Contains(command, fragment) {
			return i
		}
	}
	return -1
}

// Permissions land after the clearState reinstall (which would wipe them)
// and before the fixture and the launch (a running app is terminated by
// simctl privacy, and a prompt already shown is too late). Notifications and
// camera go to idb, the rest to simctl.
func TestOpenGrantsPermissionsBetweenInstallAndLaunch(t *testing.T) {
	root := permissionsRoot(t)
	runner := &launchRecipeRunner{
		tools:   map[string]bool{"xcrun": true, "axe": true, "idb": true},
		results: map[string]CommandResult{"make ios-app-path": {Stdout: "/tmp/App.app\n"}},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	args := []string{"open", "--clear-state", "--fixture", "seed", "--permissions", "notifications=allow,location=always,photos=allow,camera=allow"}
	if err := cli.Run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "ok cmd=open") || !strings.Contains(got, "permissions=camera=allow,location=always,notifications=allow,photos=allow") ||
		!strings.Contains(got, "permissions_drivers=camera:idb,location:simctl,notifications:idb,photos:simctl") {
		t.Fatalf("out=%q", got)
	}
	at := func(fragment string) int {
		i := indexOfCommand(runner.commands, fragment)
		if i < 0 {
			t.Fatalf("missing %q:\n%s", fragment, strings.Join(runner.commands, "\n"))
		}
		return i
	}
	uninstall, install, seed, launch := at("simctl uninstall"), at("simctl install"), at("make seed-db"), at("simctl launch")
	if !(uninstall < install && install < seed && seed < launch) {
		t.Fatalf("recipe order broken:\n%s", strings.Join(runner.commands, "\n"))
	}
	for _, grant := range []string{
		"xcrun simctl privacy SIM grant location-always com.example.app",
		"xcrun simctl privacy SIM grant photos com.example.app",
		"idb approve com.example.app camera notification --udid SIM",
	} {
		if i := at(grant); i < install || i > seed {
			t.Fatalf("%q is not between install and fixture:\n%s", grant, strings.Join(runner.commands, "\n"))
		}
	}
}

func TestOpenPermissionsAllGrantsEverySimctlServiceAndTheIDBOnes(t *testing.T) {
	root := permissionsRoot(t)
	runner := &launchRecipeRunner{
		tools:   map[string]bool{"xcrun": true, "axe": true, "idb": true},
		results: map[string]CommandResult{"make ios-app-path": {Stdout: "/tmp/App.app\n"}},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"open", "--permissions", "all"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"xcrun simctl privacy SIM grant all com.example.app", "idb approve com.example.app notification camera --udid SIM"} {
		if indexOfCommand(runner.commands, want) < 0 {
			t.Fatalf("missing %q:\n%s", want, strings.Join(runner.commands, "\n"))
		}
	}
}

// Without idb, a request that needs it is refused before anything is
// installed, granted or launched: never half-applied.
func TestOpenPermissionsWithoutIDBFailsBeforeTouchingTheSimulator(t *testing.T) {
	root := permissionsRoot(t)
	runner := &launchRecipeRunner{
		tools:   map[string]bool{"xcrun": true, "axe": true},
		results: map[string]CommandResult{"make ios-app-path": {Stdout: "/tmp/App.app\n"}},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"open", "--permissions", "location=always,notifications=allow"}))
	got := out.String()
	if !strings.Contains(got, "fail code=permissions_driver_missing") || !strings.Contains(got, "service=notifications") || !strings.Contains(got, `next="mav setup --install idb"`) {
		t.Fatalf("out=%q", got)
	}
	for _, never := range []string{"simctl privacy", "simctl install", "simctl launch"} {
		if at := indexOfCommand(runner.commands, never); at >= 0 {
			t.Fatalf("%q ran before the refusal:\n%s", never, strings.Join(runner.commands, "\n"))
		}
	}
}

func TestOpenPermissionsRefusals(t *testing.T) {
	root := permissionsRoot(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"open", "--permissions", "bluetooth=allow"}, "fail code=permissions_invalid"},
		{[]string{"open", "--no-relaunch", "--permissions", "all"}, "fail code=open_flags_invalid"},
	} {
		runner := &launchRecipeRunner{tools: map[string]bool{"xcrun": true, "axe": true, "idb": true}}
		var out bytes.Buffer
		cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
		allowFail(t, cli.Run(context.Background(), tc.args))
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("%v: out=%q", tc.args, out.String())
		}
	}
}

func TestOpenPermissionsOnADeviceIsRefused(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.BundleID = "com.example.app"
	cfg.TargetKind = "device"
	cfg.DeviceUDID = "DEVICE-1"
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cli := CLI{Runner: &launchRecipeRunner{tools: map[string]bool{"xcrun": true, "axe": true, "idb": true}}, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"open", "--permissions", "all"}))
	if !strings.Contains(out.String(), "fail code=permissions_unsupported_on_device") {
		t.Fatalf("out=%q", out.String())
	}
}

func TestFlowOpenPermissionsParsesScalarAndMapping(t *testing.T) {
	flow, err := ParseFlow([]byte(`name: perms
steps:
  - open: { clearState: true, permissions: { notifications: allow, location: always } }
  - open: { permissions: all }
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := flow.Steps[0].Params["permissions"]; got != "location=always,notifications=allow" {
		t.Fatalf("mapping=%q", got)
	}
	if got := flow.Steps[1].Params["permissions"]; got != "all" {
		t.Fatalf("scalar=%q", got)
	}
	if _, err := ParseFlow([]byte("name: x\nsteps:\n  - open: { permissions: [notifications] }\n")); err == nil {
		t.Fatal("a list is neither all nor a mapping")
	}
}

func TestFlowLintChecksPermissionsAndSimDataSteps(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	existing := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(existing, []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		step FlowStep
		code string
	}{
		{FlowStep{Action: "open", Params: map[string]string{"permissions": "notifications=deny"}}, "permissions_invalid"},
		{FlowStep{Action: "open", Params: map[string]string{"permissions": "${params.perms}"}}, ""},
		{FlowStep{Action: "open", Params: map[string]string{"permissions": "all"}}, ""},
		{FlowStep{Action: "sim.media.add", Params: map[string]string{}}, "media_files_missing"},
		{FlowStep{Action: "sim.media.add", Params: map[string]string{"files": "/nowhere/photo.jpg"}}, "media_file_missing"},
		{FlowStep{Action: "sim.media.add", Params: map[string]string{"files": existing}}, ""},
		{FlowStep{Action: "sim.push", Params: map[string]string{}}, "push_payload_missing"},
		{FlowStep{Action: "sim.keychain.clear", Params: map[string]string{}}, ""},
		{FlowStep{Action: "sim.memoryWarning", Params: map[string]string{}}, ""},
	} {
		issues := lintFlowStep(0, tc.step, cfg)
		got := ""
		for _, issue := range issues {
			if issue.Severity == "error" {
				got = issue.Code
			}
		}
		if got != tc.code {
			t.Errorf("%s %v: error=%q want %q (issues=%v)", tc.step.Action, tc.step.Params, got, tc.code, issues)
		}
	}
}

// A flow's open step hands its permissions to open: the YAML mapping arrives
// as the same grants the flag would make.
func TestFlowOpenStepGrantsItsPermissions(t *testing.T) {
	root := permissionsRoot(t)
	runner := &launchRecipeRunner{
		tools:   map[string]bool{"xcrun": true, "axe": true, "idb": true},
		results: map[string]CommandResult{"make ios-app-path": {Stdout: "/tmp/App.app\n"}},
	}
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte("name: perms\nsteps:\n  - open: { permissions: { notifications: allow, microphone: allow } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"run", flowPath}); err != nil {
		t.Fatalf("%v: %q", err, out.String())
	}
	for _, want := range []string{"xcrun simctl privacy SIM grant microphone com.example.app", "idb approve com.example.app notification --udid SIM"} {
		if indexOfCommand(runner.commands, want) < 0 {
			t.Fatalf("missing %q:\n%s\nout=%q", want, strings.Join(runner.commands, "\n"), out.String())
		}
	}
}
