// Package idb wraps Facebook's idb_companion. After the May 2026 plan revision
// (go-ios proved unviable as a drop-in: requires sudo for tunnel on iOS 17+,
// no gesture API, no HAR), idb is a *permanent* driver in MAV's portfolio:
// the only viable path for device coord taps, screenshots, logs, crashes, and
// install/launch without root.
package idb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bitomule/mav/internal/mav/drivers"
)

// ID is the registry key. Permanent.
const ID = "idb"

// Driver wraps the idb CLI.
type Driver struct {
	exec drivers.Executor
	path string
}

// New constructs a Driver.
func New(exec drivers.Executor) *Driver { return &Driver{exec: exec} }

func (d *Driver) ID() string { return ID }

// Provides covers the operations idb is currently responsible for in cli.go:
// device lifecycle, device logs/crashes, coordinate taps, fallback screenshot
// when AXe is missing.
func (d *Driver) Provides(target drivers.Target) drivers.CapabilitySet {
	// idb talks to iOS simulators and devices. Declaring capabilities on a
	// macOS target put it in the running for them: it tied on cost with
	// the macOS driver and the alphabetical order broke the tie, so a
	// `ui tree` against a Mac app ended up invoking idb with no udid.
	if target.Kind == drivers.KindMac {
		return drivers.NewSet()
	}
	set := drivers.NewSet(
		drivers.CapTreeAX,
		drivers.CapCoordTap,
		drivers.CapSwipe,
		drivers.CapScreenshot,
		drivers.CapLogStream,
		drivers.CapCrashFetch,
		drivers.CapInstall,
		drivers.CapLaunch,
		drivers.CapUninstall,
		drivers.CapAppList,
		drivers.CapTerminate,
		drivers.CapOpenURL,
		drivers.CapLocation,
	)
	if target.Kind == drivers.KindSim {
		for _, c := range simulatorDataCapabilities {
			set.Add(c)
		}
	}
	return set
}

func (d *Driver) ListApps(ctx context.Context, target drivers.Target) (string, error) {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "list-apps", "--json")...)
	if res.Err != nil {
		return "", errors.New(firstLine(res.Stderr))
	}
	return res.Stdout, nil
}

func (d *Driver) Terminate(ctx context.Context, target drivers.Target, bundleID string) error {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "terminate", bundleID)...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}

func (d *Driver) OpenURL(ctx context.Context, target drivers.Target, url string) error {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "open", url)...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}

func (d *Driver) SetLocation(ctx context.Context, target drivers.Target, latitude, longitude float64) error {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "set-location",
		strconv.FormatFloat(latitude, 'f', 6, 64),
		strconv.FormatFloat(longitude, 'f', 6, 64))...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}

func (d *Driver) ResetLocation(context.Context, drivers.Target) error {
	return errors.New("idb: resetting device location is unsupported")
}

func (d *Driver) ClipboardWrite(context.Context, drivers.Target, string) error {
	return errors.New("idb: clipboard write is unsupported")
}

func (d *Driver) ClipboardRead(context.Context, drivers.Target) (string, error) {
	return "", errors.New("idb: clipboard read is unsupported")
}

// Cost is canonical (0) for the device-only capabilities idb owns; medium (50)
// for sim capabilities where AXe/simctl are typically preferred.
func (d *Driver) Cost(c drivers.Capability, target drivers.Target) int {
	if target.IsDevice() {
		return 0
	}
	switch c {
	case drivers.CapTreeAX:
		// Behind AXe, which is the canonical tree on a simulator. idb is what
		// is left when AXe is not healthy, and on a physical device it is the
		// only one: AXe cannot reach one at all.
		return 60
	case drivers.CapCoordTap, drivers.CapSwipe:
		return 50
	default:
		return 80
	}
}

// Probe checks idb is on PATH.
func (d *Driver) Probe(_ context.Context, p drivers.Probe) drivers.HealthReport {
	path, err := p.LookPath("idb")
	if err != nil {
		return drivers.HealthReport{State: drivers.HealthMissing, Detail: "idb not on PATH", Next: "mav setup --install idb"}
	}
	d.path = path
	if got := companionVersion(p); got != "" && !drivers.VersionAtLeast(got, MinCompanionVersion) {
		return drivers.HealthReport{
			State: drivers.HealthBroken,
			Detail: fmt.Sprintf("idb_companion %s is installed and mav needs %s or newer: before 1.5.0 it "+
				"loads SimulatorKit from Developer/Library/PrivateFrameworks, which Xcode 27 moved to "+
				"SharedFrameworks, so every simulator tap fails with \"SimulatorKit is required for HID "+
				"interactions\"", got, MinCompanionVersion),
			Next:  "mav setup --install idb",
			Tools: map[string]string{"idb": path},
		}
	}
	return drivers.HealthReport{State: drivers.HealthOK, Tools: map[string]string{"idb": path}}
}

// MinCompanionVersion is the idb_companion mav drives. SimulatorKit's Xcode 27
// location arrived in 1.5.0; 1.6.4 is the release this floor was measured on.
const MinCompanionVersion = "1.6.4"

// resolveLink is filepath.EvalSymlinks, swappable in tests.
var resolveLink = filepath.EvalSymlinks

// companionVersion reads the version out of Homebrew's Cellar path, e.g.
// /opt/homebrew/Cellar/idb-companion/1.1.8/bin/idb_companion. It runs nothing:
// `idb_companion --version` prints only a build date and took 1.25s, and this
// probe runs on every coordinate tap. An install outside Homebrew reads as ""
// and is not refused; a version we cannot read is not one we can refuse on.
func companionVersion(p drivers.Probe) string {
	path, err := p.LookPath("idb_companion")
	if err != nil {
		return ""
	}
	real, err := resolveLink(path)
	if err != nil {
		return ""
	}
	const marker = "/idb-companion/"
	i := strings.LastIndex(real, marker)
	if i < 0 {
		return ""
	}
	rest := real[i+len(marker):]
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		rest = rest[:j]
	}
	if rest == "" || rest[0] < '0' || rest[0] > '9' {
		return ""
	}
	return rest
}

func (d *Driver) Warm(_ context.Context, _ drivers.Target) <-chan error {
	ch := make(chan error)
	close(ch)
	return ch
}

func (d *Driver) Tap(ctx context.Context, target drivers.Target, spec drivers.TapSpec) (drivers.TapResult, error) {
	if !spec.Selector.IsZero() {
		return drivers.TapResult{}, errors.New("idb: semantic tap unsupported")
	}
	args := targetArgs(target, "ui", "tap", strconv.Itoa(spec.X), strconv.Itoa(spec.Y))
	if spec.Duration > 0 {
		args = append(args, "--duration", floatSeconds(spec.Duration))
	}
	res := d.exec.Run(ctx, "idb", args...)
	if res.Err != nil {
		return drivers.TapResult{}, errors.New(firstLine(res.Stderr))
	}
	return drivers.TapResult{X: spec.X, Y: spec.Y}, nil
}
func (d *Driver) Screenshot(ctx context.Context, target drivers.Target, spec drivers.ScreenshotSpec) error {
	if spec.OutPath == "" {
		return errors.New("idb: screenshot output path missing")
	}
	res := d.exec.Run(ctx, "idb", targetArgs(target, "screenshot", spec.OutPath)...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}
func (d *Driver) Swipe(ctx context.Context, target drivers.Target, spec drivers.SwipeSpec) error {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "ui", "swipe", strconv.Itoa(spec.StartX), strconv.Itoa(spec.StartY), strconv.Itoa(spec.EndX), strconv.Itoa(spec.EndY))...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}
func (d *Driver) LogStreamStart(ctx context.Context, target drivers.Target, spec drivers.LogStreamSpec) (drivers.LogStreamResult, error) {
	if spec.OutPath == "" {
		return drivers.LogStreamResult{}, errors.New("idb: log output path missing")
	}
	args := targetArgs(target, "log")
	if spec.BundleID != "" {
		args = append(args, "--predicate", `subsystem == "`+spec.BundleID+`"`)
	}
	pid, err := d.exec.Start(ctx, spec.OutPath, "idb", args...)
	if err != nil {
		return drivers.LogStreamResult{}, err
	}
	return drivers.LogStreamResult{PID: pid, OutPath: spec.OutPath}, nil
}
func (d *Driver) LogStreamStop(_ context.Context, _ int) error { return nil }
func (d *Driver) CrashFetch(ctx context.Context, target drivers.Target, spec drivers.CrashSpec) ([]drivers.CrashEntry, error) {
	args := targetArgs(target, "crash", "list")
	if spec.BundleID != "" {
		args = append(args, "--bundle-id", spec.BundleID)
	}
	list := d.exec.Run(ctx, "idb", args...)
	if list.Err != nil {
		return nil, errors.New(firstLine(list.Stderr))
	}
	names := parseCrashNames(list.Stdout)
	entries := make([]drivers.CrashEntry, 0, len(names))
	if spec.OutDir != "" {
		_ = os.MkdirAll(spec.OutDir, 0o755)
	}
	for i, name := range names {
		body := d.exec.Run(ctx, "idb", targetArgs(target, "crash", "show", name)...)
		if body.Err != nil || body.Stdout == "" {
			continue
		}
		path := ""
		if spec.OutDir != "" {
			path = filepath.Join(spec.OutDir, fmt.Sprintf("%02d.ips", i+1))
			_ = os.WriteFile(path, []byte(body.Stdout), 0o644)
		}
		entries = append(entries, drivers.CrashEntry{Path: path, Body: []byte(body.Stdout)})
	}
	return entries, nil
}
func (d *Driver) Install(ctx context.Context, target drivers.Target, spec drivers.InstallSpec) error {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "install", spec.Path)...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}
func (d *Driver) Launch(ctx context.Context, target drivers.Target, spec drivers.LaunchSpec) (drivers.LaunchResult, error) {
	bundleID := spec.BundleID
	if bundleID == "" {
		bundleID = target.BundleID
	}
	// Everything after the bundle id goes to the app, so --udid has to come
	// before it here instead of at the end where targetArgs puts it.
	args := append(targetArgs(target, "launch"), "-f", bundleID)
	args = append(args, spec.Args...)
	name := "idb"
	// idb has no flag for the app's environment: it forwards its own IDB_*
	// variables to the app with the prefix stripped, which is the device
	// equivalent of SIMCTL_CHILD_*.
	if len(spec.Env) > 0 {
		if err := rejectReservedEnv(spec.Env); err != nil {
			return drivers.LaunchResult{}, err
		}
		args = append(drivers.EnvArgs("IDB_", spec.Env, name), args...)
		name = drivers.EnvPrefixPath
	}
	res := d.exec.Run(ctx, name, args...)
	if res.Err != nil {
		return drivers.LaunchResult{}, errors.New(firstLine(res.Stderr))
	}
	return drivers.LaunchResult{BundleID: bundleID}, nil
}
func (d *Driver) Uninstall(ctx context.Context, target drivers.Target, bundleID string) error {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "uninstall", bundleID)...)
	if res.Err != nil {
		return errors.New(firstLine(res.Stderr))
	}
	return nil
}
func (d *Driver) Boot(context.Context, drivers.Target) error { return nil }

// idbReservedEnv are the names idb reads for itself: IDB_UDID selects the
// target, IDB_COMPANION and IDB_COMPANION_TLS point at the companion. Passed
// as IDB_<NAME> they would retarget or reconfigure idb instead of reaching the
// app, so a recipe that asks for one is refused rather than obeyed halfway.
//
// The comparison is exact, not case-folded: idb filters its environment on the
// literal `IDB_` prefix, so `udid=x` becomes IDB_udid, which idb does not read
// and which therefore collides with nothing.
var idbReservedEnv = map[string]bool{
	"UDID":          true,
	"COMPANION":     true,
	"COMPANION_TLS": true,
}

func rejectReservedEnv(env map[string]string) error {
	names := make([]string, 0, len(env))
	for name := range env {
		if idbReservedEnv[name] {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return errors.New("idb: launch env " + strings.Join(names, ",") + " collides with idb's own IDB_* configuration and cannot be passed to the app on a physical device")
}

func targetArgs(target drivers.Target, args ...string) []string {
	out := append([]string{}, args...)
	if target.UDID != "" {
		out = append(out, "--udid", target.UDID)
	}
	return out
}

// floatSeconds converts a TapSpec duration, which MAV carries in
// milliseconds, into the seconds `idb ui tap --duration` expects. Passing the
// millisecond value straight through would ask for an 800-second press.
func floatSeconds(ms int) string {
	if ms <= 0 {
		return "0"
	}
	return strconv.FormatFloat(float64(ms)/1000.0, 'f', 3, 64)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "command failed"
	}
	return s
}

func parseCrashNames(stdout string) []string {
	var out []string
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "-"))
		line = strings.TrimSuffix(line, ".ips")
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// Tree returns the accessibility tree as idb reports it.
//
// The shape is not AXe's, and that is on purpose: the element extractor already
// reads both, and translating one into the other here would add a lossy step to
// the only path a physical device has.
func (d *Driver) Tree(ctx context.Context, target drivers.Target, _ drivers.TreeSpec) (drivers.TreeResult, error) {
	res := d.exec.Run(ctx, "idb", targetArgs(target, "ui", "describe-all", "--json", "--nested")...)
	if res.Err != nil {
		return drivers.TreeResult{}, errors.New(firstLine(res.Stderr))
	}
	return drivers.TreeResult{JSON: []byte(res.Stdout)}, nil
}
