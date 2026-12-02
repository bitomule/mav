package mav

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bitomule/mav/internal/mav/codes"
	"github.com/bitomule/mav/internal/mav/drivers"
)

// A run claims the simulator it drives. The claim is the simulator lock file
// (simlock.go) plus a record in the run's own directory saying which
// simulator the run bound, and it obeys three rules:
//
//   - It is taken before the run touches the simulator. `mav open` used to
//     write the lock only after the launch recipe had built, installed and
//     relaunched the app, so for the whole length of a build another
//     project's run saw a free simulator, took it, and relaunched its own app
//     on it.
//   - It is taken atomically. Reading the lock, deciding, and writing it
//     happen under an flock on a guard file next to it, so two runs racing
//     for the same free simulator cannot both win.
//   - It is released by the run that took it, when it ends or fails. `mav
//     stop` used to release only the simulator pinned in .mav/config.yaml,
//     so a run whose simulator came from target_command or from the booted
//     fallback left its lock behind.

// targetSourceRun labels a target taken from the run's own claim when the
// claim did not record how it was first resolved.
const targetSourceRun = "run"

// simulatorHeldError is what acquireRunSimulator returns when another
// project's live run holds the simulator.
type simulatorHeldError struct {
	udid string
	lock simulatorLock
}

func (e *simulatorHeldError) Error() string {
	return fmt.Sprintf("sim_locked udid=%s run=%s project=%s", e.udid, e.lock.RunID, e.lock.Project)
}

func (e *simulatorHeldError) fields() map[string]string {
	return map[string]string{
		"udid":    e.udid,
		"run":     e.lock.RunID,
		"project": e.lock.Project,
		"next":    "select another simulator (mav sim select, --udid, MAV_TARGET_UDID or target_command) or rerun with --force",
	}
}

func simLockGuardPath(udid string) string {
	return strings.TrimSuffix(simLockPath(udid), ".json") + ".guard"
}

// withSimulatorLockGuard runs fn while holding an exclusive flock on udid's
// guard file. The lock file itself is never flocked: readers that only look
// (doctor, sim list) keep reading it without waiting.
func withSimulatorLockGuard(udid string, fn func() error) error {
	path := simLockGuardPath(udid)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	guard, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer guard.Close()
	if err := syscall.Flock(int(guard.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(guard.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// writeSimulatorLockFile writes the lock through a temporary file and a
// rename, so a reader never sees a half-written lock and mistakes it for
// none.
func writeSimulatorLockFile(udid string, lock simulatorLock) error {
	data, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return err
	}
	path := simLockPath(udid)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// claimSimulatorLock takes udid's lock for run, held alive by pid.
//
//   - Free, stale, or already this run's: the lock is (re)written for run,
//     with pid as the process that keeps it alive. Re-claiming a lock the run
//     already holds moves it to pid on purpose: the caller is about to drive
//     the simulator, and the previous holder may be a stream it is about to
//     restart (`mav open --no-relaunch`) or a session process a flow now
//     takes over (`mav run --run <id>`).
//   - Held by a live run of another project: *simulatorHeldError, unless
//     force, in which case the lock is taken over.
//   - Held by a live run of this same project (a matrix parent that
//     reserved it for its children, or a manual `mav open` session the run
//     drives alongside): left as it is, owned=false, not an error. The
//     simulator stays reserved for the project, and the run that wrote the
//     lock is the one that releases it.
func claimSimulatorLock(udid string, run RunState, root string, pid int, force bool) (bool, error) {
	if strings.TrimSpace(udid) == "" || run.ID == "" {
		return false, nil
	}
	if pid <= 0 {
		pid = os.Getpid()
	}
	owned := false
	err := withSimulatorLockGuard(udid, func() error {
		if lock, ok := readSimulatorLock(udid); ok && simulatorLockFresh(lock) && lock.RunID != run.ID {
			if lock.Project == "" || root == "" || lock.Project == root {
				return nil
			}
			if !force {
				return &simulatorHeldError{udid: udid, lock: lock}
			}
		}
		owned = true
		return writeSimulatorLockFile(udid, simulatorLock{
			RunID:     run.ID,
			PID:       pid,
			StartedAt: time.Now().UTC().Format(time.RFC3339),
			Project:   root,
			AgentHint: "codex",
		})
	})
	return owned, err
}

// acquireRunSimulator is claimSimulatorLock for a run that will drive the
// simulator: when the run owns the lock it also records which simulator it
// bound (see bindRunSimulator), so later commands of the same run target it.
func acquireRunSimulator(udid, name, source string, run RunState, root string, pid int, force bool) error {
	owned, err := claimSimulatorLock(udid, run, root, pid, force)
	if err != nil {
		return err
	}
	if owned {
		bindRunSimulator(run, udid, name, source)
	}
	return nil
}

// runHolderPID is the process that keeps a standalone session's claim alive
// once the command that made it exits: the run's watchdog worker, which
// lives exactly as long as the session (it exits on `mav stop` and on lease
// expiry) and always runs on this machine. Without a live worker it is
// fallback when that is alive (the probe-logs stream, what held the lock
// before claims existed), else 0.
func runHolderPID(run RunState, fallback int) int {
	records := loadProcessRecords(run)
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == "worker" && records[i].PID > 0 && records[i].PID != os.Getpid() && processAlive(records[i].PID) {
			return records[i].PID
		}
	}
	if fallback > 0 && processAlive(fallback) {
		return fallback
	}
	return 0
}

// refreshRunSimulatorHolder makes pid the process that keeps run's lock on
// udid alive, if run still holds it. `mav open` claims with its own process
// and hands the claim to the session's worker when it exits.
func refreshRunSimulatorHolder(udid string, run RunState, pid int) error {
	if strings.TrimSpace(udid) == "" || run.ID == "" || pid <= 0 {
		return nil
	}
	return withSimulatorLockGuard(udid, func() error {
		lock, ok := readSimulatorLock(udid)
		if !ok || lock.RunID != run.ID {
			return nil
		}
		lock.PID = pid
		return writeSimulatorLockFile(udid, lock)
	})
}

// releaseRunSimulatorLocks removes every simulator lock run holds, whichever
// way its simulator was chosen. It never removes a lock another run wrote,
// even one of the same project.
func releaseRunSimulatorLocks(run RunState) {
	if run.ID == "" {
		return
	}
	dir := filepath.Dir(simLockPath("probe"))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var lock simulatorLock
		if json.Unmarshal(data, &lock) != nil || lock.RunID != run.ID {
			continue
		}
		releaseRunSimulatorLock(strings.TrimSuffix(name, ".json"), run)
	}
}

// releaseRunSimulatorLock removes run's lock on udid, if it is run's.
func releaseRunSimulatorLock(udid string, run RunState) {
	_ = withSimulatorLockGuard(udid, func() error {
		if current, ok := readSimulatorLock(udid); ok && current.RunID == run.ID {
			_ = os.Remove(simLockPath(udid))
		}
		return nil
	})
}

// claimOpenSimulator claims the simulator `mav open` is about to boot and
// relaunch the app on, before it does either. It returns the flag open sets
// once it succeeds, the release open runs when it does not, and the failure
// to write when the claim is refused.
//
// A bound run (a flow's) is released by the flow when it ends or fails, so
// the release here is only for a standalone open. A claim the run already
// held before this open (`--no-relaunch` re-entering a live session) is not
// this open's to give up.
func (c CLI) claimOpenSimulator(cfg Config, run RunState, hasBoundRun bool, args []string) (*bool, func(), *Output) {
	opened := new(bool)
	noop := func() {}
	udid := cfg.SimulatorUDID
	if targetKind(cfg) != drivers.KindSim || udid == "" {
		return opened, noop, nil
	}
	preexisting := false
	if lock, ok := readSimulatorLock(udid); ok && lock.RunID == run.ID && simulatorLockFresh(lock) {
		preexisting = true
	}
	if err := acquireRunSimulator(udid, cfg.SimulatorName, cfg.TargetSource, run, c.Root, os.Getpid(), hasFlag(args, "--force")); err != nil {
		var failure Output
		if held, ok := isSimulatorHeldError(err); ok {
			failure = Fail("sim_locked", held.fields())
		} else {
			failure = Fail("sim_lock_failed", map[string]string{"udid": udid, "error": err.Error()})
		}
		return opened, noop, &failure
	}
	if hasBoundRun {
		return opened, noop, nil
	}
	if preexisting {
		// The session keeps its claim; only the holder open moved to
		// itself goes back to the session's worker.
		return opened, func() {
			if holder := runHolderPID(run, 0); holder > 0 {
				_ = refreshRunSimulatorHolder(udid, run, holder)
			}
		}, nil
	}
	return opened, func() { releaseRunSimulatorLock(udid, run) }, nil
}

// finishOpenSimulatorClaim hands a successful open's claim to the process
// that outlives it. Until here the claim is held by open's own process,
// which closes the window in which the session's previous holder (a probe
// stream open restarts) was already dead and the simulator looked free. A
// standalone open exits right after this, so its claim moves to the
// session's worker (see runHolderPID); with nothing left alive to hold it,
// it is released rather than left pointing at a dead process. A flow's
// claim stays with the flow. It reports the lock path when run holds it.
func (c CLI) finishOpenSimulatorClaim(cfg Config, run RunState, hasBoundRun bool, probeLogPID int) (string, bool) {
	udid := cfg.SimulatorUDID
	if targetKind(cfg) != drivers.KindSim || udid == "" {
		return "", false
	}
	if lock, ok := readSimulatorLock(udid); !ok || lock.RunID != run.ID {
		return "", false
	}
	if hasBoundRun {
		return simLockPath(udid), true
	}
	holder := runHolderPID(run, probeLogPID)
	if holder <= 0 {
		releaseRunSimulatorLock(udid, run)
		return "", false
	}
	if err := refreshRunSimulatorHolder(udid, run, holder); err != nil {
		return "", false
	}
	return simLockPath(udid), true
}

// runSimulatorBinding is the simulator a run claimed, recorded in the run's
// directory. It stays after the run ends as the record of what it drove;
// it only steers targeting while the run still holds the lock.
type runSimulatorBinding struct {
	UDID   string `json:"udid"`
	Name   string `json:"name,omitempty"`
	Source string `json:"source,omitempty"`
}

func runSimulatorPath(run RunState) string {
	return filepath.Join(run.Dir, "simulator.json")
}

func bindRunSimulator(run RunState, udid, name, source string) {
	if run.Dir == "" {
		return
	}
	if existing, ok := readRunSimulatorBinding(run); ok && existing.UDID == udid {
		if name == "" {
			name = existing.Name
		}
		if source == "" {
			source = existing.Source
		}
	}
	data, err := json.Marshal(runSimulatorBinding{UDID: udid, Name: name, Source: source})
	if err != nil {
		return
	}
	_ = os.WriteFile(runSimulatorPath(run), data, 0o644)
}

func readRunSimulatorBinding(run RunState) (runSimulatorBinding, bool) {
	data, err := os.ReadFile(runSimulatorPath(run))
	if err != nil {
		return runSimulatorBinding{}, false
	}
	var binding runSimulatorBinding
	if json.Unmarshal(data, &binding) != nil || binding.UDID == "" {
		return runSimulatorBinding{}, false
	}
	return binding, true
}

// activeRunSimulator is the simulator run is driving right now: the one it
// bound, provided the run still holds its lock. A run that ended (or whose
// lock went stale) has no active simulator, and resolution falls back to
// the normal precedence.
func activeRunSimulator(run RunState) (runSimulatorBinding, bool) {
	binding, ok := readRunSimulatorBinding(run)
	if !ok {
		return runSimulatorBinding{}, false
	}
	lock, ok := readSimulatorLock(binding.UDID)
	if !ok || lock.RunID != run.ID || !simulatorLockFresh(lock) {
		return runSimulatorBinding{}, false
	}
	return binding, true
}

// simulatorHeldByOtherRun answers, for the booted-simulator fallback, whether
// udid belongs to somebody else. Nothing named a simulator, so "booted" is
// all mav knows; a live lock is the one other fact it has, and it means the
// simulator is in use. The resolving run and the project's current run
// (the manual session a new `mav open` supersedes, or that a flow drives
// alongside) are not "somebody else".
func simulatorHeldByOtherRun(udid, root string, allowed ...string) (simulatorLock, bool) {
	lock, ok := readSimulatorLock(udid)
	if !ok || !simulatorLockFresh(lock) {
		return simulatorLock{}, false
	}
	if lock.Project != "" && root != "" && lock.Project != root {
		return lock, true
	}
	for _, id := range allowed {
		if id != "" && lock.RunID == id {
			return simulatorLock{}, false
		}
	}
	return lock, lock.RunID != ""
}

// bootedSimulatorHeldError is "simulators are booted, but every one of them
// is held by another run". Answering with none would be worse than wrong:
// an empty UDID dispatches to simctl's `booted`, which is exactly the
// simulator mav just decided not to take.
type bootedSimulatorHeldError struct {
	held []string
}

func (e *bootedSimulatorHeldError) Error() string { return codes.BootedSimulatorHeld.ID }

func (e *bootedSimulatorHeldError) message() string {
	return fmt.Sprintf("%s: every booted simulator is held by another run (%s)", codes.BootedSimulatorHeld.ID, strings.Join(e.held, ", "))
}

func (e *bootedSimulatorHeldError) fields() map[string]string {
	f := codes.BootedSimulatorHeld.Fields()
	f["held"] = strings.Join(e.held, ", ")
	f["fallback"] = "none"
	return f
}

// filterHeldBootedSimulators drops booted simulators another run holds. When
// that leaves none of a non-empty list, it says so with
// *bootedSimulatorHeldError instead of returning nothing.
func filterHeldBootedSimulators(booted []bootedSimulator, root string, allowed ...string) ([]bootedSimulator, error) {
	if len(booted) == 0 {
		return booted, nil
	}
	free := make([]bootedSimulator, 0, len(booted))
	var held []string
	for _, b := range booted {
		if lock, ok := simulatorHeldByOtherRun(b.UDID, root, allowed...); ok {
			project := filepath.Base(lock.Project)
			held = append(held, fmt.Sprintf("%s (%s, run=%s project=%s)", b.UDID, b.Name, lock.RunID, project))
			continue
		}
		free = append(free, b)
	}
	if len(free) == 0 {
		return nil, &bootedSimulatorHeldError{held: held}
	}
	return free, nil
}

func isSimulatorHeldError(err error) (*simulatorHeldError, bool) {
	var held *simulatorHeldError
	if errors.As(err, &held) {
		return held, true
	}
	return nil, false
}

// claimFlowSimulator claims the simulator a `mav run` resolved, as soon as it
// is resolved and before any step runs, and holds it with the flow's own
// process: the flow is what drives it, and a flow that dies must not leave a
// claim that looks alive. runFlow releases it on every way out.
func (c CLI) claimFlowSimulator(cfg Config, run RunState, force bool) error {
	if targetKind(cfg) != drivers.KindSim || cfg.SimulatorUDID == "" {
		return nil
	}
	return acquireRunSimulator(cfg.SimulatorUDID, cfg.SimulatorName, cfg.TargetSource, run, c.Root, os.Getpid(), force)
}

// failFlowSimulatorClaim leaves the same evidence a flow that failed on
// target_command does (commands.jsonl, run.json, report) and writes the
// refusal.
func (c CLI) failFlowSimulatorClaim(ctx context.Context, run RunState, flowName string, cause error, start time.Time) error {
	code, fields := "sim_lock_failed", map[string]string{"error": cause.Error()}
	if held, ok := isSimulatorHeldError(cause); ok {
		code, fields = "sim_locked", held.fields()
	}
	fields["run"] = run.ID
	appendCommand(run, "mav simulator claim", CommandResult{Code: 1, Err: cause})
	runData, _ := json.MarshalIndent(map[string]any{
		"id": run.ID, "name": flowName, "status": "failed", "step": 0,
		"action": "simulator_claim", "code": code,
		"elapsed": time.Since(start).String(),
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(run.Dir, "run.json"), runData, 0o644)
	_, _ = GenerateReport(run)
	c.publishCurrentRunIfSafe(run)
	return Fail(code, fields).Write(c.Stdout)
}
