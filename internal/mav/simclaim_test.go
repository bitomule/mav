package mav

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The simulator lock is a global file keyed by UDID, so every test here uses
// UDIDs of its own and cleans up the locks it leaves.
func claimTestUDID(t *testing.T, label string) string {
	t.Helper()
	udid := "CLAIM-" + label + "-" + filepath.Base(t.TempDir())
	t.Cleanup(func() {
		_ = os.Remove(simLockPath(udid))
		_ = os.Remove(simLockGuardPath(udid))
	})
	return udid
}

// holdForOtherProject writes the lock a live run of another project holds:
// this test process stands in for that run's process, so the lock is fresh.
func holdForOtherProject(t *testing.T, udid string) string {
	t.Helper()
	other := t.TempDir()
	run, err := NewProjectRunState(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSimulatorLock(udid, run, other, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	return other
}

func bootedListJSON(sims ...[2]string) string {
	var entries []string
	for _, sim := range sims {
		entries = append(entries, `{"udid":"`+sim[0]+`","name":"`+sim[1]+`","state":"Booted"}`)
	}
	return `{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-26-4":[` + strings.Join(entries, ",") + `]}}`
}

// observingRunner is fakeRunner plus a hook that sees every Run call first
// and may answer it.
type observingRunner struct {
	fakeRunner
	observe func(name string, args []string) (CommandResult, bool)
}

func (r observingRunner) Run(ctx context.Context, name string, args ...string) CommandResult {
	if r.observe != nil {
		if result, ok := r.observe(name, args); ok {
			return result
		}
	}
	return r.fakeRunner.Run(ctx, name, args...)
}

// With nothing named, the booted fallback used to take whichever simulator
// was booted, including one another project's run held. The simulator held
// by the other project is not a candidate, so the free one is picked instead
// of the two being reported as ambiguous.
func TestBootedFallbackSkipsSimulatorHeldByAnotherProject(t *testing.T) {
	held := claimTestUDID(t, "HELD")
	free := claimTestUDID(t, "FREE")
	holdForOtherProject(t, held)

	cfg := DefaultConfig(t.TempDir())
	root, runID := newTargetCommandRun(t, cfg)
	runner := fakeRunner{out: map[string]string{
		"xcrun simctl list devices booted -j": bootedListJSON([2]string{held, "Other project"}, [2]string{free, "Mine"}),
	}}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"logs", "--run", runID}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "udid="+free) {
		t.Fatalf("the booted fallback must pick the simulator no other run holds, got %q", out.String())
	}
}

// When the only booted simulator is another project's, there is nothing to
// take. Resolving to nothing would not be enough: an empty UDID dispatches to
// simctl's `booted`, the very simulator that was just refused. `mav open`
// refuses before booting or launching anything.
func TestOpenRefusesWhenEveryBootedSimulatorIsHeld(t *testing.T) {
	held := claimTestUDID(t, "ONLY")
	holdForOtherProject(t, held)

	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.BundleID = "com.example.app"
	cfg.Tools = map[string]bool{"xcrun": true, "axe": true}
	cfg.Launch = LaunchConfig{Mode: "already_installed", Commands: LaunchCommands{Launch: `xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"`}}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killRunProcesses(root) })
	touched := []string{}
	runner := observingRunner{
		fakeRunner: fakeRunner{tools: cfg.Tools, out: map[string]string{
			"xcrun simctl list devices booted -j": bootedListJSON([2]string{held, "Other project"}),
		}},
		observe: func(name string, args []string) (CommandResult, bool) {
			if name == "xcrun" && len(args) >= 2 && args[0] == "simctl" && (args[1] == "boot" || args[1] == "launch" || args[1] == "terminate") {
				touched = append(touched, strings.Join(args, " "))
			}
			return CommandResult{}, false
		},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"open"}))
	got := out.String()
	if !strings.Contains(got, "fail code=booted_simulator_held") || !strings.Contains(got, held) {
		t.Fatalf("want booted_simulator_held naming %s, got %q", held, got)
	}
	if len(touched) > 0 {
		t.Fatalf("open touched a simulator it refused: %v", touched)
	}
}

// A `mav open` claims its simulator before it boots it or runs the launch
// recipe. The lock used to be written only once the app had been rebuilt and
// relaunched, so for the whole build another project's run saw the
// simulator as free.
func TestOpenClaimsSimulatorBeforeBootingIt(t *testing.T) {
	udid := claimTestUDID(t, "OPEN")
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.BundleID = "com.example.app"
	cfg.SimulatorUDID = udid
	cfg.Tools = map[string]bool{"xcrun": true, "axe": true}
	cfg.Launch = LaunchConfig{Mode: "already_installed", Commands: LaunchCommands{Launch: `xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"`}}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killRunProcesses(root) })

	var lockAtBoot *simulatorLock
	runner := observingRunner{
		fakeRunner: fakeRunner{tools: cfg.Tools},
		observe: func(name string, args []string) (CommandResult, bool) {
			if name == "xcrun" && len(args) >= 3 && args[0] == "simctl" && args[1] == "boot" && args[2] == udid && lockAtBoot == nil {
				lock, ok := readSimulatorLock(udid)
				if ok {
					lockAtBoot = &lock
				} else {
					lockAtBoot = &simulatorLock{}
				}
			}
			return CommandResult{}, false
		},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"open"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ok cmd=open") {
		t.Fatalf("open failed: %q", out.String())
	}
	if lockAtBoot == nil {
		t.Fatalf("open never booted %s: %q", udid, out.String())
	}
	if lockAtBoot.RunID == "" || lockAtBoot.Project != root {
		t.Fatalf("the simulator was booted before this project's run claimed it: lock at boot=%+v", *lockAtBoot)
	}
}

// A standalone open that fails gives its claim back: nothing of it is left
// running to use the simulator.
func TestFailedOpenReleasesItsClaim(t *testing.T) {
	udid := claimTestUDID(t, "OPENFAIL")
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.BundleID = "com.example.app"
	cfg.SimulatorUDID = udid
	cfg.Tools = map[string]bool{"xcrun": true, "axe": true}
	cfg.Launch = LaunchConfig{Mode: "already_installed", Commands: LaunchCommands{Launch: `xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"`}}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killRunProcesses(root) })
	claimedAtBoot := false
	runner := observingRunner{
		fakeRunner: fakeRunner{tools: cfg.Tools},
		observe: func(name string, args []string) (CommandResult, bool) {
			if name == "xcrun" && len(args) >= 2 && args[0] == "simctl" && args[1] == "boot" {
				lock, ok := readSimulatorLock(udid)
				claimedAtBoot = ok && lock.Project == root
				return CommandResult{Stderr: "boom", Code: 1, Err: errors.New("boom")}, true
			}
			return CommandResult{}, false
		},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"open"}))
	if !strings.Contains(out.String(), "fail code=sim_boot_failed") {
		t.Fatalf("want sim_boot_failed, got %q", out.String())
	}
	if !claimedAtBoot {
		t.Fatal("open did not hold the simulator when it tried to boot it")
	}
	if lock, ok := readSimulatorLock(udid); ok {
		t.Fatalf("a failed open left its lock behind: %+v", lock)
	}
}

// `mav stop` releases the run's lock whichever way the simulator was chosen.
// It used to remove only the lock of the simulator pinned in config.yaml, so
// a run routed by target_command (or the booted fallback) stayed locked.
func TestStopReleasesLockOfTargetCommandSimulator(t *testing.T) {
	udid := claimTestUDID(t, "STOP")
	cfg := DefaultConfig(t.TempDir())
	cfg.TargetCommand = "print-target"
	root, runID := newTargetCommandRun(t, cfg)
	run, err := LoadRun(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSimulatorLock(udid, run, root, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cli := CLI{Runner: fakeRunner{}, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"stop", "--run", runID}); err != nil {
		t.Fatal(err)
	}
	if lock, ok := readSimulatorLock(udid); ok {
		t.Fatalf("stop left the run's lock on its target_command simulator: %+v", lock)
	}
}

// `mav run` claims the simulator its target_command named before the first
// step and releases it when the flow ends -- here, when it fails.
func TestFlowRunHoldsClaimDuringStepsAndReleasesItOnFailure(t *testing.T) {
	udid := claimTestUDID(t, "FLOW")
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.AllowShell = true
	cfg.TargetCommand = "print-target"
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killRunProcesses(root) })
	// The step is a real shell command: it copies the lock as it is while
	// the step runs, then fails the flow.
	seen := filepath.Join(t.TempDir(), "lock-during-step.json")
	flow := "steps:\n  - exec: { cmd: 'cp \"" + simLockPath(udid) + "\" \"" + seen + "\"; exit 1' }\n"
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte(flow), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := fakeRunner{out: map[string]string{targetCommandKey(root, "print-target"): udid + "\n"}}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"run", flowPath}))
	if !strings.Contains(out.String(), "fail code=exec_failed") {
		t.Fatalf("the flow was meant to fail on its exec step, got %q", out.String())
	}
	data, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the flow ran its step on %s without holding it (no lock during the step): %v", udid, err)
	}
	var during simulatorLock
	if err := json.Unmarshal(data, &during); err != nil || during.RunID == "" || during.Project != root {
		t.Fatalf("the lock during the step is not this project's run: %s", data)
	}
	if lock, ok := readSimulatorLock(udid); ok {
		t.Fatalf("the failed flow left its lock behind: %+v", lock)
	}
}

// A run's target_command naming a simulator another project's run holds is
// refused before any step runs.
func TestFlowRunRefusesSimulatorHeldByAnotherProject(t *testing.T) {
	udid := claimTestUDID(t, "FLOWHELD")
	other := holdForOtherProject(t, udid)
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.AllowShell = true
	cfg.TargetCommand = "print-target"
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte("steps:\n  - exec: { cmd: probe-claim }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stepRan := false
	runner := observingRunner{
		fakeRunner: fakeRunner{out: map[string]string{targetCommandKey(root, "print-target"): udid + "\n"}},
		observe: func(name string, args []string) (CommandResult, bool) {
			if strings.Contains(strings.Join(args, " "), "probe-claim") {
				stepRan = true
			}
			return CommandResult{}, false
		},
	}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	allowFail(t, cli.Run(context.Background(), []string{"run", flowPath}))
	if !strings.Contains(out.String(), "fail code=sim_locked") {
		t.Fatalf("want sim_locked, got %q", out.String())
	}
	if stepRan {
		t.Fatal("a step ran on a simulator another project holds")
	}
	if lock, ok := readSimulatorLock(udid); !ok || lock.Project != other {
		t.Fatalf("the other project's lock must be left as it was, got %+v ok=%v", lock, ok)
	}
}

// While a run holds its simulator, every command of that run targets it.
// target_command used to be re-run once its cache expired and could answer
// with another simulator: `mav ui tree` then read a different simulator than
// the run's and rewrote the run's target-command.json with it.
func TestCommandsTargetTheActiveRunsSimulator(t *testing.T) {
	mine := claimTestUDID(t, "MINE")
	other := claimTestUDID(t, "ELSEWHERE")
	cfg := DefaultConfig(t.TempDir())
	cfg.TargetCommand = "print-target"
	root, runID := newTargetCommandRun(t, cfg)
	run, err := LoadRun(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := acquireRunSimulator(mine, "Mine", targetSourceTargetCommand, run, root, os.Getpid(), false); err != nil {
		t.Fatal(err)
	}
	runner := fakeRunner{out: map[string]string{targetCommandKey(root, "print-target"): other + "\n"}}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"logs", "--run", runID}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "udid="+mine) {
		t.Fatalf("the run holds %s, but the command targeted something else: %q", mine, out.String())
	}
	if data, err := os.ReadFile(targetCommandCachePath(run)); err == nil && strings.Contains(string(data), other) {
		t.Fatalf("the run's target-command.json was rewritten with another simulator: %s", data)
	}
	// target_command is still asked, once per cache TTL, so a pool lease
	// behind it is renewed; its different answer is logged, not followed.
	if logs, _ := os.ReadFile(run.LogsPath); !strings.Contains(string(logs), "target_command now resolves to "+other) {
		t.Fatalf("target_command was not re-asked to renew its lease; logs=%q", logs)
	}

	// Once the run has let go of it, resolution goes back to the normal
	// precedence: target_command, once its cache has expired.
	releaseRunSimulatorLocks(run)
	invalidateTargetCommandCache(run)
	out.Reset()
	if err := cli.Run(context.Background(), []string{"logs", "--run", runID}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "udid="+other) {
		t.Fatalf("after release, target_command decides again; got %q", out.String())
	}
}

// A command that asks for another device is a new routing decision, not a
// continuation of the run: the run's claim does not answer it.
func TestDeviceRequestBypassesTheRunsClaim(t *testing.T) {
	mine := claimTestUDID(t, "BOUND")
	routed := claimTestUDID(t, "ROUTED")
	cfg := DefaultConfig(t.TempDir())
	cfg.TargetCommand = "print-target"
	root, runID := newTargetCommandRun(t, cfg)
	run, err := LoadRun(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := acquireRunSimulator(mine, "Mine", targetSourceTargetCommand, run, root, os.Getpid(), false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAV_DEVICE", "iPhone Duo")
	request := deviceRequest{Device: "iPhone Duo"}
	key := "/bin/bash -lc " + shellEnvPrefix(map[string]string{"MAV_DEVICE": "iPhone Duo", "MAV_ROOT": root}) + " print-target"
	runner := fakeRunner{out: map[string]string{key: routed + "\n"}}
	cli := CLI{Runner: runner, Root: root, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	resolved := cfg
	if _, err := cli.resolveConfigTarget(&resolved); err != nil {
		t.Fatal(err)
	}
	if resolved.SimulatorUDID != routed {
		t.Fatalf("a request for %+v must route through target_command, got %s", request, resolved.SimulatorUDID)
	}
}

// Two runs of different projects racing for one free simulator: exactly one
// gets it.
func TestConcurrentClaimsOnOneSimulatorHaveOneWinner(t *testing.T) {
	udid := claimTestUDID(t, "RACE")
	const racers = 16
	var wg sync.WaitGroup
	results := make([]error, racers)
	for i := 0; i < racers; i++ {
		root := t.TempDir()
		run, err := NewProjectRunState(root)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(i int, root string, run RunState) {
			defer wg.Done()
			results[i] = acquireRunSimulator(udid, "", "", run, root, os.Getpid(), false)
		}(i, root, run)
	}
	wg.Wait()
	winners := 0
	for _, err := range results {
		if err == nil {
			winners++
			continue
		}
		if _, ok := isSimulatorHeldError(err); !ok {
			t.Fatalf("unexpected claim error: %v", err)
		}
	}
	if winners != 1 {
		t.Fatalf("winners=%d, want exactly 1", winners)
	}
}

// Within one project, a live holder (a matrix parent reserving simulators
// for its children) keeps its lock: another run of the project may use the
// simulator, but neither overwrites nor releases the holder's lock.
func TestClaimLeavesSameProjectHolderInPlace(t *testing.T) {
	udid := claimTestUDID(t, "SAME")
	root := t.TempDir()
	parent, err := NewProjectRunState(root)
	if err != nil {
		t.Fatal(err)
	}
	child, err := NewProjectRunState(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSimulatorLock(udid, parent, root, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if err := acquireRunSimulator(udid, "", "", child, root, os.Getpid(), false); err != nil {
		t.Fatalf("a run of the same project must not be refused: %v", err)
	}
	releaseRunSimulatorLocks(child)
	lock, ok := readSimulatorLock(udid)
	if !ok || lock.RunID != parent.ID {
		t.Fatalf("the holder's lock must be left in place, got %+v ok=%v", lock, ok)
	}
}

// A stale lock (its process is gone) never blocks a claim.
func TestClaimTakesOverStaleLock(t *testing.T) {
	udid := claimTestUDID(t, "STALE")
	other := t.TempDir()
	dead, err := NewProjectRunState(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSimulatorLockFile(udid, simulatorLock{RunID: dead.ID, PID: 1 << 30, Project: other}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	run, err := NewProjectRunState(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := acquireRunSimulator(udid, "", "", run, root, os.Getpid(), false); err != nil {
		t.Fatalf("a stale lock must not block: %v", err)
	}
	if lock, ok := readSimulatorLock(udid); !ok || lock.RunID != run.ID {
		t.Fatalf("want the lock taken over by %s, got %+v", run.ID, lock)
	}
}

// The stale-simulator retry keeps the run's claim when it finds nothing
// better, and moves it only once the new simulator is secured.
func TestStaleRetryMovesTheClaimOnlyWhenItSecuresAnotherSimulator(t *testing.T) {
	gone := claimTestUDID(t, "GONE")
	next := claimTestUDID(t, "NEXT")
	cfg := DefaultConfig(t.TempDir())
	cfg.TargetCommand = "print-target"
	root, runID := newTargetCommandRun(t, cfg)
	run, err := LoadRun(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := acquireRunSimulator(gone, "Gone", targetSourceTargetCommand, run, root, os.Getpid(), false); err != nil {
		t.Fatal(err)
	}
	bound := cfg
	bound.SimulatorUDID = gone

	// target_command answers the same simulator: nothing to retry on, and
	// the run must still hold it.
	same := CLI{Runner: fakeRunner{out: map[string]string{targetCommandKey(root, "print-target"): gone + "\n"}}, Root: root, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if _, _, ok := same.staleSimulatorTargetRetry(bound); ok {
		t.Fatal("no other simulator was available, the retry must not report one")
	}
	if binding, ok := activeRunSimulator(run); !ok || binding.UDID != gone {
		t.Fatalf("a failed retry must leave the run's claim on %s, got %+v ok=%v", gone, binding, ok)
	}

	// target_command answers another simulator: the run claims it, then
	// lets go of the old one.
	moved := CLI{Runner: fakeRunner{out: map[string]string{targetCommandKey(root, "print-target"): next + "\n"}}, Root: root, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	fresh, previous, ok := moved.staleSimulatorTargetRetry(bound)
	if !ok || fresh.SimulatorUDID != next || previous != gone {
		t.Fatalf("want a retry onto %s, got ok=%v udid=%s previous=%s", next, ok, fresh.SimulatorUDID, previous)
	}
	if lock, ok := readSimulatorLock(next); !ok || lock.RunID != run.ID {
		t.Fatalf("the run must hold %s after the retry, got %+v ok=%v", next, lock, ok)
	}
	if lock, ok := readSimulatorLock(gone); ok {
		t.Fatalf("the run must have released %s, got %+v", gone, lock)
	}
}

// `mav run --run <id>` over a session `mav open` started: the flow takes the
// session's claim over and holds it with its own process for every step,
// including after its own open step restarts the session's streams.
func TestFlowOverExistingRunHoldsTheClaimThroughItsSteps(t *testing.T) {
	udid := claimTestUDID(t, "RUNREUSE")
	root := t.TempDir()
	cfg := DefaultConfig(root)
	cfg.BundleID = "com.example.app"
	cfg.AllowShell = true
	cfg.SimulatorUDID = udid
	cfg.Tools = map[string]bool{"xcrun": true, "axe": true}
	cfg.Launch = LaunchConfig{Mode: "already_installed", Commands: LaunchCommands{Launch: `xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"`}}
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killRunProcesses(root) })
	runner := fakeRunner{tools: cfg.Tools}
	var out bytes.Buffer
	cli := CLI{Runner: runner, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := cli.Run(context.Background(), []string{"open"}); err != nil {
		t.Fatal(err)
	}
	session, err := LoadRun(root, "")
	if err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(t.TempDir(), "lock-after-open.json")
	flow := "steps:\n  - open: {}\n  - exec: { cmd: 'cp \"" + simLockPath(udid) + "\" \"" + seen + "\"' }\n"
	flowPath := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(flowPath, []byte(flow), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cli.Run(context.Background(), []string{"run", flowPath, "--run", session.ID}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ok cmd=run") {
		t.Fatalf("flow failed: %q", out.String())
	}
	data, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("no lock while the flow's steps ran: %v", err)
	}
	var during simulatorLock
	if err := json.Unmarshal(data, &during); err != nil {
		t.Fatal(err)
	}
	if during.RunID != session.ID || during.PID != os.Getpid() || !simulatorLockFresh(during) {
		t.Fatalf("after its open step the flow must hold the claim with its own live process, got %+v (flow pid %d)", during, os.Getpid())
	}
	if lock, ok := readSimulatorLock(udid); ok {
		t.Fatalf("the flow left its lock behind: %+v", lock)
	}
}

// `mav open --no-relaunch` re-entering a live session restarts the probe
// stream that used to hold the lock. The claim must come out of it held by a
// live process of the session, not by the stream it just killed.
func TestNoRelaunchOpenKeepsTheSessionClaimAlive(t *testing.T) {
	root := mkShortRoot(t)
	udid := claimTestUDID(t, "NORELAUNCH")
	t.Cleanup(func() { killRunProcesses(root) })
	writeConcurrencyConfig(t, root)
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SimulatorUDID = udid
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", writeFakeXcrun(t)+":"+os.Getenv("PATH"))
	for _, args := range [][]string{{"open"}, {"open", "--no-relaunch"}} {
		var out bytes.Buffer
		cli := CLI{Runner: ExecRunner{}, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}
		if err := cli.Run(context.Background(), args); err != nil || !strings.Contains(out.String(), "ok cmd=open") {
			t.Fatalf("%v: %v %q", args, err, out.String())
		}
		lock, ok := readSimulatorLock(udid)
		if !ok || lock.Project != root || lock.PID == os.Getpid() || !simulatorLockFresh(lock) {
			t.Fatalf("after %v the session must hold %s with a live process of its own, got %+v ok=%v", args, udid, lock, ok)
		}
	}
}
