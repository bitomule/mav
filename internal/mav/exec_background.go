package mav

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Background processes are the helpers a flow starts and keeps running across
// later steps: a mock backend, a proxy, a log tailer. A plain exec step cannot
// be one, on purpose: it reaps its whole process group when it ends (#121), so
// a `nohup ... &` inside it dies with the step. A background exec is the
// supported way instead, and MAV owns its whole lifetime:
//
//   - it starts in a process group of its own, so stopping it reaches every
//     child it forks, including ones a wrapper script backgrounded and left;
//   - it stays up until an `exec.stop` step names it, or the run ends --
//     passed, failed, or interrupted by SIGINT/SIGTERM -- whichever is first;
//   - if MAV itself dies without running any of that (SIGKILL), a watchdog
//     kills the group the moment MAV is gone, on the same death pipe exec
//     steps use (see watchParentShell).
//
// The registry is also the Go entry point for features that need a helper
// for the length of a run (a network mock server, for one): build a
// backgroundSpec and Start it on the run's registry, and the run-end cleanup
// covers it like any helper a flow declared.

const (
	backgroundReadyTimeout = 30 * time.Second
	backgroundStopGrace    = 5 * time.Second
	backgroundPollInterval = 50 * time.Millisecond
)

// backgroundSpec describes one helper. Command runs under `/bin/bash -lc`,
// like an exec step. ReadyContains and ReadyAddr, when set, are both waited
// for before Start returns: text in the helper's stdout or stderr, and a TCP
// address that accepts a connection.
type backgroundSpec struct {
	Name          string
	Command       string
	Dir           string
	Env           []string
	StdoutPath    string
	StderrPath    string
	ReadyContains string
	ReadyAddr     string
	// ReadyFile is a file the helper writes once it is ready, for helpers
	// whose own output reaches the disk too late to wait on (mitmdump
	// buffers what it prints to a file).
	ReadyFile    string
	ReadyTimeout time.Duration
}

type backgroundProcess struct {
	spec    backgroundSpec
	cmd     *exec.Cmd
	pgid    int
	started time.Time
	// done closes once the group leader has been reaped; waitErr is its
	// result. The leader exiting is not the helper ending: a wrapper script
	// that backgrounds the real server exits at once and leaves the server
	// running in the same group.
	done    chan struct{}
	waitErr error
	// watchdog is a process of its own, outside the helper's group, that
	// SIGKILLs the group when MAV's end of the death pipe closes -- which the
	// kernel does however MAV dies. It cannot live inside the group the way
	// an exec step's does: the group would then never empty, and a helper
	// that died on its own would look alive for the rest of the run.
	watchdog *exec.Cmd
	mavEnd   *os.File
	disarm   sync.Once
	stopped  bool
}

// backgroundStop is what stopping one helper did.
type backgroundStop struct {
	Name string
	PID  int
	// ExitedEarly is set when nothing in the helper's group was left to stop:
	// the helper ended on its own before anything asked it to.
	ExitedEarly bool
	// Killed is set when the helper ignored SIGTERM for the whole grace period
	// and had to be SIGKILLed.
	Killed   bool
	ExitCode int
	Elapsed  time.Duration
}

type backgroundProcesses struct {
	mu    sync.Mutex
	procs map[string]*backgroundProcess
	order []string
	// starting holds the names being launched right now, so two concurrent
	// Starts of one name cannot both launch and leave one helper untracked.
	starting map[string]bool
}

func newBackgroundProcesses() *backgroundProcesses {
	return &backgroundProcesses{procs: map[string]*backgroundProcess{}, starting: map[string]bool{}}
}

// backgroundError is a failure with the fields that explain it, so the flow
// step can print them on its fail line.
type backgroundError struct {
	code   string
	fields map[string]string
}

func (e *backgroundError) Error() string { return e.code }

func backgroundFail(code string, fields map[string]string) error {
	return &backgroundError{code: code, fields: fields}
}

// Start launches spec as a new helper and waits for its readiness checks.
// A helper that exits or never gets ready is stopped before Start returns,
// so a failed start never leaves anything behind.
func (b *backgroundProcesses) Start(ctx context.Context, spec backgroundSpec) (*backgroundProcess, error) {
	if !validExecBindingName(spec.Name) {
		return nil, backgroundFail("exec_background_name_invalid", map[string]string{"name": spec.Name})
	}
	if strings.TrimSpace(spec.Command) == "" {
		return nil, backgroundFail("exec_cmd_missing", nil)
	}
	b.mu.Lock()
	if existing, ok := b.procs[spec.Name]; (ok && !existing.stopped) || b.starting[spec.Name] {
		b.mu.Unlock()
		fields := map[string]string{"name": spec.Name, "next": "stop it first with exec.stop, or give this one another name"}
		if ok {
			fields["pid"] = strconv.Itoa(existing.pgid)
		}
		return nil, backgroundFail("exec_background_name_taken", fields)
	}
	b.starting[spec.Name] = true
	b.mu.Unlock()

	proc, err := launchBackground(spec)
	b.mu.Lock()
	delete(b.starting, spec.Name)
	if err != nil {
		b.mu.Unlock()
		return nil, backgroundFail("exec_background_start_failed", map[string]string{"name": spec.Name, "error": err.Error()})
	}
	if _, ok := b.procs[spec.Name]; !ok {
		b.order = append(b.order, spec.Name)
	}
	b.procs[spec.Name] = proc
	b.mu.Unlock()

	if err := proc.waitReady(ctx); err != nil {
		stop, _ := b.Stop(spec.Name, backgroundStopGrace)
		var failure *backgroundError
		if errors.As(err, &failure) {
			if stop.ExitedEarly || failure.code == "exec_background_exited" {
				failure.fields["exit_code"] = strconv.Itoa(stop.ExitCode)
			}
			return nil, failure
		}
		return nil, err
	}
	return proc, nil
}

func launchBackground(spec backgroundSpec) (*backgroundProcess, error) {
	for _, path := range []string{spec.StdoutPath, spec.StderrPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	stdout, err := os.OpenFile(spec.StdoutPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	stderr, err := os.OpenFile(spec.StderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	defer stderr.Close()
	// Not CommandContext: the helper has to outlive the step that started
	// it. Its output goes straight to files rather than through pipes MAV
	// would have to drain, so a chatty helper never blocks on a full pipe
	// and nothing ties the helper's progress to MAV reading it.
	cmd := exec.Command("/bin/bash", "-lc", spec.Command)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	proc := &backgroundProcess{
		spec: spec, cmd: cmd, pgid: cmd.Process.Pid, started: time.Now(),
		done: make(chan struct{}),
	}
	go func() {
		proc.waitErr = cmd.Wait()
		close(proc.done)
	}()
	if err := proc.startWatchdog(); err != nil {
		// A helper nothing would stop if MAV died is the leak this file
		// exists to prevent: refuse it rather than run it unguarded.
		_ = syscall.Kill(-proc.pgid, syscall.SIGKILL)
		<-proc.done
		return nil, err
	}
	go proc.disarmWhenGone()
	return proc, nil
}

// disarmWhenGone retires the watchdog once the helper's group has emptied on
// its own. Its pgid is free for the kernel to reuse from then on, and a
// watchdog still armed with it would, if MAV died later, signal whatever
// group got that id next. The group cannot be empty while its leader runs,
// so polling starts only once the leader has been reaped.
func (p *backgroundProcess) disarmWhenGone() {
	<-p.done
	for p.groupAlive() {
		time.Sleep(250 * time.Millisecond)
	}
	p.disarmWatchdog()
}

// disarmWatchdog stops the watchdog without waking it. SIGKILL rather than
// closing the pipe: a watchdog woken now would signal a group that is gone,
// under a pgid the kernel may already have handed to someone else.
func (p *backgroundProcess) disarmWatchdog() {
	p.disarm.Do(func() {
		_ = p.watchdog.Process.Kill()
		_ = p.watchdog.Wait()
		_ = p.mavEnd.Close()
	})
}

// startWatchdog starts the process that kills the helper's group once MAV is
// gone. It reads its end of a pipe only MAV can write to; EOF there means
// every copy of MAV's end is closed, which, short of stop() below, only MAV
// dying does. Its own process group keeps a Ctrl-C to MAV's terminal from
// reaching it, and keeps it out of the helper group whose emptiness stop()
// waits for.
func (p *backgroundProcess) startWatchdog() error {
	shellEnd, mavEnd, err := os.Pipe()
	if err != nil {
		return err
	}
	defer shellEnd.Close()
	// TERM first, as stop() does, so a recording proxy still gets to write
	// what it holds when MAV is SIGKILLed; KILL for whatever ignores it. KILL
	// until the group is empty, not once: a group signal can skip a member
	// that is in the middle of fork() (see watchParentShell), and nothing
	// else is left to retry once MAV is gone. kill fails only when the group
	// has no member left, so the loop never reaches a reused pgid.
	watchdog := exec.Command("/bin/sh", "-c", fmt.Sprintf(
		"read -r _ <&3; kill -TERM -- -%[1]d 2>/dev/null || exit 0; sleep 2; "+
			"while kill -KILL -- -%[1]d 2>/dev/null; do sleep 0.1; done", p.pgid))
	watchdog.ExtraFiles = []*os.File{shellEnd}
	watchdog.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := watchdog.Start(); err != nil {
		mavEnd.Close()
		return err
	}
	p.watchdog = watchdog
	p.mavEnd = mavEnd
	return nil
}

// groupAlive reports whether anything is left in the helper's process group.
// The leader is reaped by the Wait goroutine, and members it orphaned are
// reaped by launchd, so a group whose processes all exited reads as gone.
// EPERM still means a member exists (one that changed its credentials).
func (p *backgroundProcess) groupAlive() bool {
	err := syscall.Kill(-p.pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (p *backgroundProcess) exitCode() int {
	select {
	case <-p.done:
	default:
		return -1
	}
	if p.waitErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(p.waitErr, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func (p *backgroundProcess) logFields() map[string]string {
	return map[string]string{
		"name":   p.spec.Name,
		"pid":    strconv.Itoa(p.pgid),
		"stdout": p.spec.StdoutPath,
		"stderr": p.spec.StderrPath,
	}
}

// backgroundStartSettle is how long a helper with no readiness check is
// watched before its step passes, so a command that cannot even start (a
// typo answering 127) fails the step instead of a green run without it.
const backgroundStartSettle = 200 * time.Millisecond

func (p *backgroundProcess) waitReady(ctx context.Context) error {
	if p.spec.ReadyContains == "" && p.spec.ReadyAddr == "" && p.spec.ReadyFile == "" {
		select {
		case <-p.done:
			// A leader that exits 0 may have backgrounded the real helper;
			// only a failed leader with nothing left behind is a failed start.
			if p.exitCode() != 0 && !p.groupAlive() {
				fields := p.logFields()
				fields["next"] = "the helper exited as soon as it started; read its stdout and stderr"
				return backgroundFail("exec_background_exited", fields)
			}
		case <-time.After(backgroundStartSettle):
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}
	timeout := p.spec.ReadyTimeout
	if timeout <= 0 {
		timeout = backgroundReadyTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		ready := true
		if p.spec.ReadyContains != "" && !p.outputContains(p.spec.ReadyContains) {
			ready = false
		}
		if ready && p.spec.ReadyAddr != "" && !addrAccepts(p.spec.ReadyAddr) {
			ready = false
		}
		if ready && p.spec.ReadyFile != "" && !fileExists(p.spec.ReadyFile) {
			ready = false
		}
		if ready {
			return nil
		}
		if !p.groupAlive() {
			fields := p.logFields()
			fields["next"] = "the helper exited before it was ready; read its stdout and stderr"
			return backgroundFail("exec_background_exited", fields)
		}
		if time.Now().After(deadline) {
			fields := p.logFields()
			fields["timeout"] = timeout.String()
			if p.spec.ReadyContains != "" {
				fields["contains"] = p.spec.ReadyContains
			}
			if p.spec.ReadyAddr != "" {
				fields["port"] = p.spec.ReadyAddr
			}
			return backgroundFail("exec_background_not_ready", fields)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backgroundPollInterval):
		}
	}
}

func (p *backgroundProcess) outputContains(text string) bool {
	for _, path := range []string{p.spec.StdoutPath, p.spec.StderrPath} {
		if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), text) {
			return true
		}
	}
	return false
}

func addrAccepts(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// backgroundReadyAddr turns a step's `port` into a dialable address: a bare
// port means this Mac's loopback, which is where a simulator reaches a helper.
func backgroundReadyAddr(port string) (string, error) {
	port = strings.TrimSpace(port)
	if port == "" {
		return "", nil
	}
	if _, err := strconv.Atoi(port); err == nil {
		return net.JoinHostPort("127.0.0.1", port), nil
	}
	if _, _, err := net.SplitHostPort(port); err != nil {
		return "", err
	}
	return port, nil
}

// Stop ends the named helper: SIGTERM to its whole group, then SIGKILL to
// whatever is still there after grace. Stopping a helper that already ended
// on its own reports ExitedEarly and sends nothing.
func (b *backgroundProcesses) Stop(name string, grace time.Duration) (backgroundStop, error) {
	b.mu.Lock()
	proc, ok := b.procs[name]
	if !ok || proc.stopped {
		b.mu.Unlock()
		return backgroundStop{Name: name}, backgroundFail("exec_background_unknown", map[string]string{
			"name": name, "running": strings.Join(b.runningLocked(), ","),
		})
	}
	proc.stopped = true
	b.mu.Unlock()
	return proc.stop(grace), nil
}

func (b *backgroundProcesses) runningLocked() []string {
	names := []string{}
	for _, name := range b.order {
		if proc := b.procs[name]; proc != nil && !proc.stopped {
			names = append(names, name)
		}
	}
	return names
}

// StopAll stops every helper still running, newest first, so a helper that
// depends on one started before it goes down before what it depends on.
func (b *backgroundProcesses) StopAll(grace time.Duration) []backgroundStop {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	running := b.runningLocked()
	b.mu.Unlock()
	stops := []backgroundStop{}
	for i := len(running) - 1; i >= 0; i-- {
		if stop, err := b.Stop(running[i], grace); err == nil {
			stops = append(stops, stop)
		}
	}
	return stops
}

func (p *backgroundProcess) stop(grace time.Duration) backgroundStop {
	start := time.Now()
	result := backgroundStop{Name: p.spec.Name, PID: p.pgid}
	if grace <= 0 {
		grace = backgroundStopGrace
	}
	if !p.groupAlive() {
		result.ExitedEarly = true
	} else {
		// TERM first: a recording proxy or a mock server writes what it
		// holds on the way out, and SIGKILL would lose it.
		_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
		if !waitGroupGone(p, grace) {
			result.Killed = true
			_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
			waitGroupGone(p, time.Second)
		}
	}
	// Only now, so a MAV that dies mid-stop still has the watchdog finish
	// the job.
	p.disarmWatchdog()
	select {
	case <-p.done:
	case <-time.After(time.Second):
	}
	result.ExitCode = p.exitCode()
	result.Elapsed = time.Since(start)
	return result
}

func waitGroupGone(p *backgroundProcess, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for p.groupAlive() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(backgroundPollInterval)
	}
	return true
}

// withBackgroundProcesses gives the run a registry of helpers and returns the
// cleanup that stops whatever is still running. runFlow defers it, so it runs
// on every way out of the run: passed, failed, or interrupted.
func (c CLI) withBackgroundProcesses(run RunState) (CLI, func()) {
	registry := newBackgroundProcesses()
	c.background = registry
	return c, func() {
		for _, stop := range registry.StopAll(backgroundStopGrace) {
			command := "mav exec.stop " + stop.Name + " (run end)"
			if stop.ExitedEarly {
				// The run is already decided by now. End the flow with
				// exec.stop to make a helper that died mid-run fail it.
				command += " (had already exited)"
			}
			appendCommand(run, command, CommandResult{Code: stop.ExitCode})
		}
	}
}

// startBackgroundExecStep runs `exec: {cmd, background: true, name}`.
func (c CLI) startBackgroundExecStep(ctx context.Context, run RunState, index int, params map[string]string, bindings flowExecBindings) (map[string]string, error) {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return nil, err
	}
	if !cfg.AllowShell {
		return map[string]string{"next": "set allow_shell: true in .mav/config.yaml for trusted project-local flows"}, fmt.Errorf("shell_not_allowed")
	}
	if c.background == nil {
		return map[string]string{"next": "background exec steps run inside mav run, which stops them when the run ends"}, fmt.Errorf("exec_background_unavailable")
	}
	name := params["name"]
	if name == "" {
		return map[string]string{"next": "give the background exec a name, so exec.stop can stop it"}, fmt.Errorf("exec_background_name_missing")
	}
	if params["out"] != "" {
		return map[string]string{"out": params["out"], "next": "a background exec has no final stdout to bind; read ${exec." + name + ".stdout} instead"}, fmt.Errorf("exec_out_unsupported")
	}
	addr, err := backgroundReadyAddr(params["port"])
	if err != nil {
		return map[string]string{"port": params["port"]}, fmt.Errorf("exec_background_port_invalid")
	}
	var timeout time.Duration
	if params["timeout"] != "" {
		timeout = parseFlowDuration(params["timeout"], backgroundReadyTimeout)
	}
	spec := backgroundSpec{
		Name:          name,
		Command:       params["cmd"],
		Dir:           c.Root,
		Env:           execStepEnv(c.Root, run),
		StdoutPath:    filepath.Join(run.Dir, fmt.Sprintf("exec_%02d_%s.out", index, name)),
		StderrPath:    filepath.Join(run.Dir, fmt.Sprintf("exec_%02d_%s.err", index, name)),
		ReadyContains: params["contains"],
		ReadyAddr:     addr,
		ReadyTimeout:  timeout,
	}
	started := time.Now()
	proc, err := c.background.Start(ctx, spec)
	if err != nil {
		var failure *backgroundError
		if errors.As(err, &failure) {
			appendCommand(run, "mav exec --background "+name+" "+spec.Command, CommandResult{Code: 1})
			fields := failure.fields
			if fields == nil {
				fields = map[string]string{}
			}
			fields["background"] = "true"
			return fields, fmt.Errorf("%s", failure.code)
		}
		return map[string]string{"name": name, "background": "true"}, err
	}
	appendCommand(run, "mav exec --background "+name+" "+spec.Command, CommandResult{})
	fields := proc.logFields()
	fields["background"] = "true"
	if spec.ReadyContains != "" || spec.ReadyAddr != "" {
		fields["ready"] = time.Since(started).Round(time.Millisecond).String()
	}
	if bindings != nil {
		data, _ := json.Marshal(map[string]any{"pid": proc.pgid, "stdout": spec.StdoutPath, "stderr": spec.StderrPath})
		bindings[name] = newFlowExecBinding(string(data))
	}
	return fields, nil
}

// stopBackgroundExecStep runs `exec.stop: {name}`. A helper that already
// ended on its own fails the step: whatever the flow did since it died ran
// without the helper it asked for.
func (c CLI) stopBackgroundExecStep(run RunState, params map[string]string) (map[string]string, error) {
	name := params["name"]
	if name == "" {
		return nil, fmt.Errorf("exec_stop_name_missing")
	}
	if c.background == nil {
		return map[string]string{"name": name}, fmt.Errorf("exec_background_unknown")
	}
	grace := backgroundStopGrace
	if params["timeout"] != "" {
		grace = parseFlowDuration(params["timeout"], backgroundStopGrace)
	}
	stop, err := c.background.Stop(name, grace)
	if err != nil {
		var failure *backgroundError
		if errors.As(err, &failure) {
			return failure.fields, fmt.Errorf("%s", failure.code)
		}
		return map[string]string{"name": name}, err
	}
	appendCommand(run, "mav exec.stop "+name, CommandResult{Code: stop.ExitCode})
	fields := map[string]string{
		"name":      name,
		"pid":       strconv.Itoa(stop.PID),
		"exit_code": strconv.Itoa(stop.ExitCode),
		"elapsed":   stop.Elapsed.Round(time.Millisecond).String(),
	}
	if stop.Killed {
		fields["killed"] = "true"
	}
	if stop.ExitedEarly {
		fields["next"] = "the helper had already exited; read its stdout and stderr in the run directory"
		return fields, fmt.Errorf("exec_background_exited")
	}
	return fields, nil
}

func execStepEnv(root string, run RunState) []string {
	return append(os.Environ(),
		"MAV_ROOT="+root,
		"MAV_RUN_ID="+run.ID,
		"MAV_RUN_DIR="+run.Dir,
		"MAV_LOGS="+run.LogsPath,
	)
}
