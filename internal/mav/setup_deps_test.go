package mav

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupDepsRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := SaveConfig(root, DefaultConfig(root)); err != nil {
		t.Fatal(err)
	}
	return root
}

func depsTools() map[string]bool {
	return map[string]bool{"brew": true, "pipx": true, "python3.12": true, "axe": true, "baguette": true, "idb": true}
}

// `mav setup --install deps` installs every simulator driver mav routes to,
// AXe 2 first, and checks each against its floor with the driver's own probe.
func TestSetupDepsInstallsEverySimulatorDriver(t *testing.T) {
	root := setupDepsRoot(t)
	runner := &sequenceRecordingRunner{tools: depsTools()}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"setup", "--install", "deps"}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"brew trust --tap cameroncooke/axe",
		"brew install cameroncooke/axe/axe",
		"axe --version",
		"brew trust --tap tddworks/tap",
		"brew install tddworks/tap/baguette",
		"baguette --version",
		"pipx install --force --python python3.12 fb-idb",
		"brew trust --tap facebook/fb",
		"brew install facebook/fb/idb-companion",
	}
	if strings.Join(runner.commands, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s\nwant:\n%s", strings.Join(runner.commands, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(out.String(), "ok cmd=setup") || !strings.Contains(out.String(), "installed=axe,baguette,idb") {
		t.Fatalf("output=%q", out.String())
	}
	if strings.Contains(out.String(), "upgraded=") {
		t.Fatalf("nothing was below its floor: %q", out.String())
	}
}

// A tool that `brew install` left below mav's floor is upgraded explicitly,
// and setup says so. `brew install` alone skips the upgrade when
// HOMEBREW_NO_INSTALL_UPGRADE is set.
func TestSetupDepsUpgradesAToolBelowItsFloor(t *testing.T) {
	root := setupDepsRoot(t)
	runner := &sequenceRecordingRunner{
		tools: depsTools(),
		seq:   map[string][]string{"baguette --version": {"0.1.73\n", "0.2.12\n"}},
		calls: map[string]int{},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"setup", "--install", "baguette"}); err != nil {
		t.Fatal(err)
	}
	if !containsCall(runner.commands, "brew upgrade tddworks/tap/baguette") {
		t.Fatalf("no upgrade: %v", runner.commands)
	}
	if !strings.Contains(out.String(), "ok cmd=setup") || !strings.Contains(out.String(), "upgraded=baguette") {
		t.Fatalf("output=%q", out.String())
	}
}

// When the upgrade does not lift the tool over its floor, setup fails and
// says which version it needs instead of reporting ok.
func TestSetupDepsFailsWhenAToolStaysBelowItsFloor(t *testing.T) {
	root := setupDepsRoot(t)
	runner := &sequenceRecordingRunner{tools: depsTools(), out: map[string]string{"baguette --version": "0.1.73\n"}}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"setup", "--install", "deps"}))
	got := out.String()
	if !strings.Contains(got, "fail code=setup_failed") || !strings.Contains(got, "tool=baguette") || !strings.Contains(got, "floor=0.2.1") {
		t.Fatalf("output=%q", got)
	}
	if containsCall(runner.commands, "brew install facebook/fb/idb-companion") {
		t.Fatalf("setup went on past a failed floor: %v", runner.commands)
	}
}

// idbCellarRunner points idb_companion at a Homebrew Cellar path whose
// version the idb probe reads, and moves it to a newer one once setup runs
// the upgrade.
type idbCellarRunner struct {
	*sequenceRecordingRunner
	current string
	after   string
}

func (r *idbCellarRunner) LookPath(file string) (string, error) {
	if file == "idb_companion" {
		return r.current, nil
	}
	return r.sequenceRecordingRunner.LookPath(file)
}

func (r *idbCellarRunner) Run(ctx context.Context, name string, args ...string) CommandResult {
	result := r.sequenceRecordingRunner.Run(ctx, name, args...)
	if name == "brew" && strings.Join(args, " ") == "upgrade facebook/fb/idb-companion" && r.after != "" {
		r.current = r.after
	}
	return result
}

func cellarCompanion(t *testing.T, version string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Cellar", "idb-companion", version, "bin", "idb_companion")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// The case from the field: an idb_companion from 2022 that `brew install`
// left in place. Setup upgrades it and only then reports ok.
func TestSetupIDBUpgradesACompanionBelowTheFloor(t *testing.T) {
	root := setupDepsRoot(t)
	runner := &idbCellarRunner{
		sequenceRecordingRunner: &sequenceRecordingRunner{tools: depsTools()},
		current:                 cellarCompanion(t, "1.1.8"),
		after:                   cellarCompanion(t, "1.7.8"),
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"setup", "--install", "idb"}); err != nil {
		t.Fatal(err)
	}
	if !containsCall(runner.commands, "brew upgrade facebook/fb/idb-companion") {
		t.Fatalf("no upgrade: %v", runner.commands)
	}
	if !strings.Contains(out.String(), "ok cmd=setup") || !strings.Contains(out.String(), "upgraded=idb") {
		t.Fatalf("output=%q", out.String())
	}
}

func TestSetupIDBFailsWhenTheCompanionStaysBelowTheFloor(t *testing.T) {
	root := setupDepsRoot(t)
	runner := &idbCellarRunner{
		sequenceRecordingRunner: &sequenceRecordingRunner{tools: depsTools()},
		current:                 cellarCompanion(t, "1.1.8"),
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"setup", "--install", "idb"}))
	if got := out.String(); !strings.Contains(got, "fail code=setup_failed") || !strings.Contains(got, "tool=idb") || !strings.Contains(got, "floor=1.6.4") {
		t.Fatalf("output=%q", got)
	}
}

// Without pipx the idb client cannot be installed. Setup used to install the
// companion alone and say ok, leaving no `idb` on PATH.
func TestSetupIDBWithoutPipxFailsInsteadOfSkippingTheClient(t *testing.T) {
	root := setupDepsRoot(t)
	runner := &sequenceRecordingRunner{tools: map[string]bool{"brew": true}}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"setup", "--install", "idb"}))
	got := out.String()
	if !strings.Contains(got, "fail code=setup_failed") || !strings.Contains(got, "tool=idb") || !strings.Contains(got, "brew install pipx") {
		t.Fatalf("output=%q", got)
	}
	if len(runner.commands) != 0 {
		t.Fatalf("nothing should run without a way to install the client: %v", runner.commands)
	}
}

// An idb client already on PATH is enough to go on without pipx: only the
// companion is installed.
func TestSetupIDBWithoutPipxKeepsAnInstalledClient(t *testing.T) {
	root := setupDepsRoot(t)
	runner := &sequenceRecordingRunner{tools: map[string]bool{"brew": true, "idb": true}}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"setup", "--install", "idb"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ok cmd=setup") || !containsCall(runner.commands, "brew install facebook/fb/idb-companion") {
		t.Fatalf("output=%q commands=%v", out.String(), runner.commands)
	}
}

// preferred_ui_driver never routed anything. A config that still carries it
// loads, doctor names it as obsolete, and saving the config drops it.
func TestPreferredUIDriverIsReadAsObsoleteAndNeverWritten(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".mav"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ConfigFile)
	if err := os.WriteFile(path, []byte("project_name: demo\nbundle_id: com.example.demo\npreferred_ui_driver: idb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatalf("a config with preferred_ui_driver must still load: %v", err)
	}
	if strings.Join(cfg.DeprecatedKeys, ",") != "preferred_ui_driver" {
		t.Fatalf("deprecated=%v", cfg.DeprecatedKeys)
	}
	var out bytes.Buffer
	cli := CLI{Runner: &sequenceRecordingRunner{tools: map[string]bool{"xcrun": true}}, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"doctor"}))
	if !strings.Contains(out.String(), "config_deprecated=preferred_ui_driver") {
		t.Fatalf("doctor=%q", out.String())
	}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "preferred_ui_driver") {
		t.Fatalf("saved config still carries the key:\n%s", data)
	}
}

func TestSetupNoLongerAsksForAPreferredUIDriver(t *testing.T) {
	root := t.TempDir()
	cfg, err := SetupConfig(root, fakeRunner{tools: map[string]bool{"xcrun": true, "axe": true, "idb": true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, ConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "preferred_ui_driver") {
		t.Fatalf("setup wrote preferred_ui_driver:\n%s", data)
	}
}
