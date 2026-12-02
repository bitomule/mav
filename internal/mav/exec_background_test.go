package mav

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// backgroundFlowCLI is a project with allow_shell and a fake runner, enough
// for flows made only of exec steps.
func backgroundFlowCLI(t *testing.T) (CLI, string, *bytes.Buffer) {
	t.Helper()
	root := mkShortRoot(t)
	cfg := DefaultConfig(root)
	cfg.AllowShell = true
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	return CLI{Runner: fakeRunner{}, Root: root, Stdout: &out, Stderr: &bytes.Buffer{}}, root, &out
}

func writeFlow(t *testing.T, root, body string) string {
	t.Helper()
	path := filepath.Join(root, "flow.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// helperPIDScript is a helper the way the issue wrote it: a wrapper that
// backgrounds the real process with nohup and exits at once. The real
// process records its own pid and then just stays up.
func helperPIDScript(pidFile string) string {
	return `nohup sh -c "echo \$\$ > ` + pidFile + `; exec sleep 120" >/dev/null 2>&1 &`
}

func waitPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pid, err := readPID(path); err == nil && pid > 0 {
			return pid
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("helper never wrote its pid to %s", path)
	return 0
}

func requireGone(t *testing.T, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("%s: helper pid %d is still running", what, pid)
}

// The issue's reproduction: a helper started by one step is still serving
// when later steps run, and the run stops it at the end even though the
// flow never asked. A plain exec step reaps its group (#121), so before this
// change the second step found no process at all.
func TestBackgroundExecOutlivesItsStepAndStopsAtRunEnd(t *testing.T) {
	cli, root, out := backgroundFlowCLI(t)
	pidFile := filepath.Join(root, "helper.pid")
	flow := "name: helper\nsteps:\n" +
		"  - exec: { cmd: '" + helperPIDScript(pidFile) + "', background: true, name: mock }\n" +
		"  - exec: { cmd: 'for i in $(seq 100); do [ -s \"" + pidFile + "\" ] && break; sleep 0.05; done; sleep 0.3; kill -0 $(cat \"" + pidFile + "\") && echo alive', contains: alive }\n" +
		"  - exec: { cmd: 'kill -0 $(cat \"" + pidFile + "\") && echo still-alive', contains: still-alive }\n"
	if err := cli.Run(context.Background(), []string{"run", writeFlow(t, root, flow)}); err != nil {
		t.Fatalf("err=%v out=%s", err, out.String())
	}
	if !strings.Contains(out.String(), "ok cmd=run") {
		t.Fatalf("the helper did not survive into later steps: %s", out.String())
	}
	requireGone(t, waitPID(t, pidFile), "run passed without exec.stop")
	run, err := LoadRun(root, "")
	if err != nil {
		t.Fatal(err)
	}
	trail, _ := os.ReadFile(run.Commands)
	if !strings.Contains(string(trail), "mav exec.stop mock (run end)") {
		t.Fatalf("run-end stop not recorded in the trail: %s", trail)
	}
}

func TestBackgroundExecStopStepStopsTheWholeGroupAndBindsItsPID(t *testing.T) {
	cli, root, out := backgroundFlowCLI(t)
	pidFile := filepath.Join(root, "helper.pid")
	seen := filepath.Join(root, "seen.pid")
	flow := "steps:\n" +
		"  - exec: { cmd: '" + helperPIDScript(pidFile) + " echo up; sleep 120', background: true, name: mock, contains: up }\n" +
		"  - exec: { cmd: 'echo ${exec.mock.pid} > \"" + seen + "\"; test -f ${exec.mock.stdout}' }\n" +
		"  - exec.stop: mock\n" +
		"  - exec: { cmd: 'for i in $(seq 100); do kill -0 $(cat \"" + pidFile + "\") 2>/dev/null || exit 0; sleep 0.05; done; exit 1' }\n"
	if err := cli.Run(context.Background(), []string{"run", writeFlow(t, root, flow)}); err != nil || !strings.Contains(out.String(), "ok cmd=run") {
		t.Fatalf("err=%v out=%s", err, out.String())
	}
	leader := waitPID(t, seen)
	if leader <= 0 || processAlive(leader) {
		t.Fatalf("bound pid %d is not a stopped helper", leader)
	}
	requireGone(t, waitPID(t, pidFile), "exec.stop")
}

// Cleanup on failure: a later step failing ends the run, and the helper must
// go with it rather than be left serving a run that is over.
func TestBackgroundExecIsStoppedWhenALaterStepFails(t *testing.T) {
	cli, root, out := backgroundFlowCLI(t)
	pidFile := filepath.Join(root, "helper.pid")
	flow := "steps:\n" +
		"  - exec: { cmd: 'echo $$ > \"" + pidFile + "\"; exec sleep 120', background: true, name: mock }\n" +
		"  - exec: { cmd: 'for i in $(seq 100); do [ -s \"" + pidFile + "\" ] && break; sleep 0.05; done; exit 3' }\n"
	_ = cli.Run(context.Background(), []string{"run", writeFlow(t, root, flow)})
	if !strings.Contains(out.String(), "fail code=exec_failed") {
		t.Fatalf("expected the second step to fail the run: %s", out.String())
	}
	requireGone(t, waitPID(t, pidFile), "run failed")
}

// Interrupted: SIGINT/SIGTERM cancel the run's context (cmd/mav/main.go), the
// running step fails, and the run's cleanup still stops the helper.
func TestBackgroundExecIsStoppedWhenTheRunIsInterrupted(t *testing.T) {
	cli, root, out := backgroundFlowCLI(t)
	pidFile := filepath.Join(root, "helper.pid")
	flow := "steps:\n" +
		"  - exec: { cmd: 'echo $$ > \"" + pidFile + "\"; exec sleep 120', background: true, name: mock }\n" +
		"  - exec: { cmd: 'sleep 60', timeout: 90s }\n"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = cli.Run(ctx, []string{"run", writeFlow(t, root, flow)})
		close(done)
	}()
	pid := waitPID(t, pidFile)
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("interrupted run did not return")
	}
	if !strings.Contains(out.String(), "fail code=") {
		t.Fatalf("interrupted run should fail: %s", out.String())
	}
	requireGone(t, pid, "run interrupted")
}

// MAV killed with SIGKILL runs none of its own cleanup. The helper must still
// go: the watchdog sees MAV's end of the pipe close and kills the group.
func TestBackgroundExecDoesNotSurviveMavBeingKilled(t *testing.T) {
	root := mkShortRoot(t)
	writeConcurrencyConfig(t, root)
	binDir := writeFakeXcrun(t)
	pidFile := filepath.Join(root, "helper.pid")
	flow := "name: killed\nsteps:\n" +
		"  - exec: { cmd: '" + helperPIDScript(pidFile) + "', background: true, name: mock }\n" +
		"  - exec: { cmd: 'sleep 60', timeout: 90s }\n"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, stdout, stderr := startChild(t, ctx, root, writeFlow(t, root, flow), binDir, t.TempDir())
	pid := 0
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && pid == 0 {
		if p, err := readPID(pidFile); err == nil && processAlive(p) {
			pid = p
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatalf("helper never started\nstdout=%s\nstderr=%s", stdout, stderr)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	requireGone(t, pid, "mav SIGKILLed")
}

func TestBackgroundExecWaitsForReadiness(t *testing.T) {
	t.Run("contains", func(t *testing.T) {
		cli, root, out := backgroundFlowCLI(t)
		marker := filepath.Join(root, "marker")
		flow := "steps:\n" +
			"  - exec: { cmd: 'sleep 0.4; echo listening; touch \"" + marker + "\"; exec sleep 120', background: true, name: mock, contains: listening, timeout: 10s }\n" +
			"  - exec: { cmd: 'test -f \"" + marker + "\"' }\n"
		if err := cli.Run(context.Background(), []string{"run", writeFlow(t, root, flow)}); err != nil || !strings.Contains(out.String(), "ok cmd=run") {
			t.Fatalf("next step ran before the helper was ready: err=%v out=%s", err, out.String())
		}
	})
	t.Run("port", func(t *testing.T) {
		cli, root, out := backgroundFlowCLI(t)
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := probe.Addr().(*net.TCPAddr).Port
		probe.Close()
		// The port opens a little after the helper starts; until then the
		// step must keep waiting rather than fail or pass.
		opened := make(chan net.Listener, 1)
		go func() {
			time.Sleep(400 * time.Millisecond)
			listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
			if err != nil {
				opened <- nil
				return
			}
			opened <- listener
		}()
		defer func() {
			if listener := <-opened; listener != nil {
				listener.Close()
			}
		}()
		flow := "steps:\n  - exec: { cmd: 'exec sleep 120', background: true, name: mock, port: '" + strconv.Itoa(port) + "', timeout: 10s }\n"
		if err := cli.Run(context.Background(), []string{"run", writeFlow(t, root, flow)}); err != nil || !strings.Contains(out.String(), "ok cmd=run") {
			t.Fatalf("err=%v out=%s", err, out.String())
		}
	})
}

func TestBackgroundExecStartFailuresLeaveNothingRunning(t *testing.T) {
	t.Run("exits before ready", func(t *testing.T) {
		cli, root, out := backgroundFlowCLI(t)
		flow := "steps:\n  - exec: { cmd: 'echo boom >&2; exit 7', background: true, name: mock, contains: never, timeout: 20s }\n"
		start := time.Now()
		_ = cli.Run(context.Background(), []string{"run", writeFlow(t, root, flow)})
		got := out.String()
		for _, want := range []string{"fail code=exec_background_exited", "exit_code=7", "stderr="} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %q", want, got)
			}
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("a helper that died at once should fail fast, took %s", time.Since(start))
		}
	})
	t.Run("never ready", func(t *testing.T) {
		cli, root, out := backgroundFlowCLI(t)
		pidFile := filepath.Join(root, "helper.pid")
		flow := "steps:\n  - exec: { cmd: 'echo $$ > \"" + pidFile + "\"; exec sleep 120', background: true, name: mock, contains: never, timeout: 500ms }\n"
		_ = cli.Run(context.Background(), []string{"run", writeFlow(t, root, flow)})
		if !strings.Contains(out.String(), "fail code=exec_background_not_ready") {
			t.Fatalf("got %q", out.String())
		}
		requireGone(t, waitPID(t, pidFile), "readiness timed out")
	})
}

func TestBackgroundExecStepErrors(t *testing.T) {
	cases := []struct {
		name string
		flow string
		code string
	}{
		{"name missing", "  - exec: { cmd: 'sleep 1', background: true }\n", "exec_background_name_missing"},
		{"out with background", "  - exec: { cmd: 'sleep 1', background: true, name: mock, out: x }\n", "exec_out_unsupported"},
		{"stop unknown", "  - exec.stop: mock\n", "exec_background_unknown"},
		{"name taken", "  - exec: { cmd: 'exec sleep 120', background: true, name: mock }\n  - exec: { cmd: 'exec sleep 120', background: true, name: mock }\n", "exec_background_name_taken"},
		{"stop after it exited", "  - exec: { cmd: 'exit 0', background: true, name: mock }\n  - exec: { cmd: 'sleep 0.5' }\n  - exec.stop: mock\n", "exec_background_exited"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, root, out := backgroundFlowCLI(t)
			_ = cli.Run(context.Background(), []string{"run", writeFlow(t, root, "steps:\n"+tc.flow)})
			if !strings.Contains(out.String(), "fail code="+tc.code) {
				t.Fatalf("want %s, got %q", tc.code, out.String())
			}
		})
	}
}

func TestBackgroundExecRequiresAllowShell(t *testing.T) {
	cli, root, out := backgroundFlowCLI(t)
	cfg := DefaultConfig(root)
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	_ = cli.Run(context.Background(), []string{"run", writeFlow(t, root, "steps:\n  - exec: { cmd: 'sleep 1', background: true, name: mock }\n")})
	if !strings.Contains(out.String(), "fail code=shell_not_allowed") {
		t.Fatalf("got %q", out.String())
	}
}

// A helper that ignores SIGTERM is SIGKILLed once the grace period ends, so a
// stuck helper can delay the end of a run by the grace and no longer.
func TestBackgroundStopEscalatesToKill(t *testing.T) {
	dir := t.TempDir()
	registry := newBackgroundProcesses()
	proc, err := registry.Start(context.Background(), backgroundSpec{
		Name: "stubborn", Command: "trap '' TERM; while :; do sleep 0.05; done",
		Dir: dir, Env: os.Environ(),
		StdoutPath: filepath.Join(dir, "out"), StderrPath: filepath.Join(dir, "err"),
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	stop, err := registry.Stop("stubborn", 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if !stop.Killed || stop.ExitedEarly {
		t.Fatalf("expected an escalation to SIGKILL, got %+v", stop)
	}
	if proc.groupAlive() {
		t.Fatal("stubborn helper's group is still alive")
	}
}

// The safety net underneath everything else: the watchdog end closing (what
// the kernel does when MAV dies) kills the group with no help from MAV.
func TestBackgroundWatchdogKillsTheGroupWhenMavsEndCloses(t *testing.T) {
	dir := t.TempDir()
	registry := newBackgroundProcesses()
	proc, err := registry.Start(context.Background(), backgroundSpec{
		Name: "orphan", Command: "exec sleep 120", Dir: dir, Env: os.Environ(),
		StdoutPath: filepath.Join(dir, "out"), StderrPath: filepath.Join(dir, "err"),
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	_ = proc.mavEnd.Close()
	if !waitGroupGone(proc, 10*time.Second) {
		_ = syscall.Kill(-proc.pgid, syscall.SIGKILL)
		t.Fatal("group survived its watchdog pipe closing")
	}
}

func TestParseExecStopScalarAndBackgroundFlag(t *testing.T) {
	root := t.TempDir()
	flow, err := LoadFlow(writeFlow(t, root, "steps:\n  - exec: { cmd: 'x', background: true, name: mock }\n  - exec.stop: mock\n  - exec.stop: { name: mock, timeout: 2s }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := flow.Steps[0].Params["background"]; got != "true" {
		t.Fatalf("background param = %q", got)
	}
	if flow.Steps[1].Action != "exec.stop" || flow.Steps[1].Params["name"] != "mock" {
		t.Fatalf("scalar exec.stop parsed as %+v", flow.Steps[1])
	}
	if flow.Steps[2].Params["timeout"] != "2s" {
		t.Fatalf("exec.stop timeout parsed as %+v", flow.Steps[2])
	}
}

func TestLintCatchesBackgroundExecMistakes(t *testing.T) {
	flow, err := ParseFlow([]byte("name: f\nsteps:\n" +
		"  - exec: { cmd: 'sleep 1', background: true }\n" +
		"  - exec: { cmd: 'sleep 1', background: true, name: mock, out: x }\n" +
		"  - exec.stop: { timeout: 1s }\n" +
		"  - exec: { cmd: 'sleep 1', background: true, name: ok }\n" +
		"  - exec.stop: ok\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(t.TempDir())
	cfg.AllowShell = true
	got := map[string]int{}
	for _, issue := range lintFlow(flow, cfg) {
		if issue.Severity == "error" {
			got[issue.Code] = issue.Step
		}
	}
	want := map[string]int{"exec_background_name_missing": 1, "exec_out_unsupported": 2, "exec_stop_name_missing": 3}
	if len(got) != len(want) {
		t.Fatalf("lint errors = %v, want %v", got, want)
	}
	for code, step := range want {
		if got[code] != step {
			t.Fatalf("lint errors = %v, want %v", got, want)
		}
	}
}

func TestBackgroundExecWithoutReadinessFailsACommandThatCannotStart(t *testing.T) {
	cli, root, out := backgroundFlowCLI(t)
	_ = cli.Run(context.Background(), []string{"run", writeFlow(t, root, "steps:\n  - exec: { cmd: 'definitely-not-a-command-mav', background: true, name: mock }\n")})
	if got := out.String(); !strings.Contains(got, "fail code=exec_background_exited") || !strings.Contains(got, "exit_code=127") {
		t.Fatalf("got %q", got)
	}
}

// Once a helper's group has emptied on its own, its pgid can be reused, so
// the watchdog holding it must be retired rather than left armed.
func TestBackgroundWatchdogIsDisarmedWhenTheHelperExitsOnItsOwn(t *testing.T) {
	dir := t.TempDir()
	registry := newBackgroundProcesses()
	proc, err := registry.Start(context.Background(), backgroundSpec{
		Name: "brief", Command: "sleep 0.3", Dir: dir, Env: os.Environ(),
		StdoutPath: filepath.Join(dir, "out"), StderrPath: filepath.Join(dir, "err"),
	})
	if err != nil {
		t.Fatal(err)
	}
	watchdog := proc.watchdog.Process.Pid
	deadline := time.Now().Add(10 * time.Second)
	for processAlive(watchdog) {
		if time.Now().After(deadline) {
			t.Fatalf("watchdog %d still armed after its helper exited", watchdog)
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop, err := registry.Stop("brief", time.Second)
	if err != nil || !stop.ExitedEarly {
		t.Fatalf("stop=%+v err=%v", stop, err)
	}
}
