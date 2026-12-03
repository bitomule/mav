package mav

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func simDataRoot(t *testing.T, tools ...string) (string, *sequenceRecordingRunner) {
	t.Helper()
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.SimulatorUDID = "SIM"
	cfg.BundleID = "com.example.app"
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, tool := range tools {
		set[tool] = true
	}
	return root, &sequenceRecordingRunner{tools: set}
}

func runSimData(t *testing.T, root string, runner *sequenceRecordingRunner, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), args))
	return out.String()
}

func writeFixture(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// simctl serves keychain, media and push, even with idb installed: it ships
// with Xcode and is canonical. idb is the only driver for the memory warning.
func TestSimDataCommandsRouteToSimctlFirstAndIDBForWhatOnlyItHas(t *testing.T) {
	root, runner := simDataRoot(t, "xcrun", "idb")
	photo := writeFixture(t, root, "fixtures/photo.jpg", "jpg")
	payload := writeFixture(t, root, "fixtures/push.json", `{"aps":{"alert":"hi"}}`)
	for _, tc := range []struct {
		args []string
		ok   string
		call string
	}{
		{[]string{"sim", "keychain", "clear"}, "ok cmd=sim.keychain.clear", "xcrun simctl keychain SIM reset"},
		{[]string{"sim", "media", "add", photo}, "ok cmd=sim.media.add", "xcrun simctl addmedia SIM " + photo},
		{[]string{"sim", "push", "--payload", payload}, "ok cmd=sim.push", "xcrun simctl push SIM com.example.app " + payload},
		{[]string{"sim", "memory-warning"}, "ok cmd=sim.memoryWarning", "idb simulate-memory-warning --udid SIM"},
	} {
		out := runSimData(t, root, runner, tc.args...)
		if !strings.Contains(out, tc.ok) || !containsCall(runner.commands, tc.call) {
			t.Fatalf("%v: out=%q commands=%v", tc.args, out, runner.commands)
		}
	}
	if out := runSimData(t, root, runner, "sim", "memory-warning"); !strings.Contains(out, "driver=idb") {
		t.Fatalf("out=%q", out)
	}
	if out := runSimData(t, root, runner, "sim", "keychain", "clear"); !strings.Contains(out, "driver=simctl") {
		t.Fatalf("out=%q", out)
	}
}

func TestSimMemoryWarningWithoutIDBSaysWhatToInstall(t *testing.T) {
	root, runner := simDataRoot(t, "xcrun")
	out := runSimData(t, root, runner, "sim", "memory-warning")
	if !strings.Contains(out, "fail code=memory_warning_driver_missing") || !strings.Contains(out, `next="mav setup --install idb"`) {
		t.Fatalf("out=%q", out)
	}
}

func TestSimDataCommandsRefuseBadInputBeforeRunningAnything(t *testing.T) {
	root, runner := simDataRoot(t, "xcrun", "idb")
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"sim", "media", "add", filepath.Join(root, "missing.jpg")}, "media_file_missing"},
		{[]string{"sim", "media", "add"}, "media_command_invalid"},
		{[]string{"sim", "push"}, "push_payload_missing"},
		{[]string{"sim", "keychain", "reset"}, "keychain_command_invalid"},
	} {
		before := len(runner.commands)
		out := runSimData(t, root, runner, tc.args...)
		if !strings.Contains(out, "fail code="+tc.code) {
			t.Fatalf("%v: out=%q", tc.args, out)
		}
		for _, call := range runner.commands[before:] {
			if strings.Contains(call, "simctl") || strings.HasPrefix(call, "idb ") {
				t.Fatalf("%v ran %q", tc.args, call)
			}
		}
	}
}

func TestSimDataCommandsAreSimulatorOnly(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.TargetKind = "device"
	cfg.DeviceUDID = "DEVICE-1"
	cfg.BundleID = "com.example.app"
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	runner := &sequenceRecordingRunner{tools: map[string]bool{"xcrun": true, "idb": true}}
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"sim", "keychain", "clear"}, "keychain_unsupported_on_device"},
		{[]string{"sim", "memory-warning"}, "memory_warning_unsupported_on_device"},
	} {
		if out := runSimData(t, root, runner, tc.args...); !strings.Contains(out, "fail code="+tc.code) {
			t.Fatalf("%v: out=%q", tc.args, out)
		}
	}
}

// The four sim.* steps run from a flow, with files relative to the flow file
// rather than to wherever mav was started.
func TestSimDataFlowStepsRunWithPathsRelativeToTheFlow(t *testing.T) {
	root, runner := simDataRoot(t, "xcrun", "idb")
	flowDir := filepath.Join(root, "flows")
	photo := writeFixture(t, flowDir, "fixtures/photo.jpg", "jpg")
	payload := writeFixture(t, flowDir, "fixtures/push.json", `{"aps":{"alert":"hi"}}`)
	flowPath := writeFixture(t, flowDir, "data.yaml", "name: data\nsteps:\n"+
		"  - sim.keychain.clear: {}\n"+
		"  - sim.media.add: { files: [fixtures/photo.jpg] }\n"+
		"  - sim.push: { payload: fixtures/push.json }\n"+
		"  - sim.memoryWarning: {}\n")
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"run", flowPath}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ok cmd=run") {
		t.Fatalf("output=%q", out.String())
	}
	for _, want := range []string{
		"xcrun simctl keychain SIM reset",
		"xcrun simctl addmedia SIM " + photo,
		"xcrun simctl push SIM com.example.app " + payload,
		"idb simulate-memory-warning --udid SIM",
	} {
		if !containsCall(runner.commands, want) {
			t.Fatalf("missing %q in %v", want, runner.commands)
		}
	}
	var lint bytes.Buffer
	lintCLI := CLI{Runner: runner, Root: root, Stdout: &lint, Stderr: &bytes.Buffer{}}
	if err := lintCLI.Run(context.Background(), []string{"flow", "lint", flowPath}); err != nil {
		t.Fatalf("lint: %v %q", err, lint.String())
	}
	if !strings.Contains(lint.String(), "errors=0") {
		t.Fatalf("lint=%q", lint.String())
	}
}
