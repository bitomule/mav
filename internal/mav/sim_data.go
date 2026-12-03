package mav

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/bitomule/mav/internal/mav/drivers"
	"gopkg.in/yaml.v3"
)

// Simulator data commands: the keychain, the media library, push payloads and
// memory warnings. Each is routed by capability, so simctl serves what it can
// and idb serves what only idb can (the memory warning) or what simctl could
// not (when Xcode's tools are missing). The result names the driver that did
// it, so a flow's evidence says which tool touched the simulator.

const simDataUsage = `Usage:
  mav sim keychain clear
  mav sim media add FILE [FILE...]
  mav sim push --payload FILE [--bundle BUNDLE_ID]
  mav sim memory-warning

keychain clear empties the simulator keychain, which survives an uninstall and so survives --clear-state.
media add imports photos, videos and (through simctl) vCard contacts into the simulator's libraries.
push delivers a JSON payload with an "aps" object to the app; --bundle defaults to bundle_id from .mav/config.yaml.
memory-warning posts the system memory warning (idb only: mav setup --install idb).
Simulator only; physical devices and macOS return *_unsupported_on_device|macos.
`

// simDataDriver resolves the simulator target and the driver for cap. A
// refusal has already been written when ok is false.
func (c CLI) simDataDriver(ctx context.Context, feature string, cap drivers.Capability, next string) (drivers.Driver, drivers.Target, bool, error) {
	target, err := c.simTarget(feature, feature+" is simulator-only; select a simulator with mav sim select")
	if err != nil {
		return nil, drivers.Target{}, false, err
	}
	driver, _, routeErr := c.router().Route(ctx, cap, target, "")
	if routeErr != nil {
		return nil, drivers.Target{}, false, Fail(feature+"_driver_missing", map[string]string{"error": routeErr.Error(), "next": next}).Write(c.Stdout)
	}
	return driver, target, true, nil
}

const xcrunNext = "install the Xcode command-line tools so xcrun simctl is available"

func (c CLI) simKeychain(ctx context.Context, args []string) error {
	if len(args) != 1 || args[0] != "clear" {
		return Fail("keychain_command_invalid", map[string]string{"usage": "mav sim keychain clear"}).Write(c.Stdout)
	}
	driver, target, ok, err := c.simDataDriver(ctx, "keychain", drivers.CapKeychainReset, xcrunNext)
	if !ok {
		return err
	}
	resetter, isResetter := driver.(drivers.KeychainResetDriver)
	if !isResetter {
		return Fail("keychain_driver_missing", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	}
	if err := resetter.ResetKeychain(ctx, target); err != nil {
		return Fail("keychain_clear_failed", map[string]string{"driver": driver.ID(), "stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	return c.OK("sim.keychain.clear", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
}

func (c CLI) simMedia(ctx context.Context, args []string) error {
	if len(args) < 2 || args[0] != "add" {
		return Fail("media_command_invalid", map[string]string{"usage": "mav sim media add FILE [FILE...]"}).Write(c.Stdout)
	}
	paths, problem := absoluteExistingFiles(args[1:])
	if problem != nil {
		return Fail("media_file_missing", problem).Write(c.Stdout)
	}
	driver, target, ok, err := c.simDataDriver(ctx, "media", drivers.CapMediaAdd, xcrunNext)
	if !ok {
		return err
	}
	adder, isAdder := driver.(drivers.MediaAddDriver)
	if !isAdder {
		return Fail("media_driver_missing", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	}
	if err := adder.AddMedia(ctx, target, paths); err != nil {
		return Fail("media_add_failed", map[string]string{"driver": driver.ID(), "stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	return c.OK("sim.media.add", map[string]string{"driver": driver.ID(), "files": itoa(len(paths))}).Write(c.Stdout)
}

func (c CLI) simPush(ctx context.Context, args []string) error {
	payload := flagValue(args, "--payload")
	if payload == "" {
		return Fail("push_payload_missing", map[string]string{"usage": "mav sim push --payload FILE [--bundle BUNDLE_ID]"}).Write(c.Stdout)
	}
	paths, problem := absoluteExistingFiles([]string{payload})
	if problem != nil {
		return Fail("push_payload_missing", problem).Write(c.Stdout)
	}
	bundle := flagValue(args, "--bundle")
	if bundle == "" {
		if cfg, cfgErr := LoadConfig(c.Root); cfgErr == nil {
			bundle = cfg.BundleID
		}
	}
	if bundle == "" {
		return Fail("push_bundle_missing", map[string]string{"next": "pass --bundle or set bundle_id in .mav/config.yaml"}).Write(c.Stdout)
	}
	driver, target, ok, err := c.simDataDriver(ctx, "push", drivers.CapPush, xcrunNext)
	if !ok {
		return err
	}
	pusher, isPusher := driver.(drivers.PushDriver)
	if !isPusher {
		return Fail("push_driver_missing", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	}
	if err := pusher.Push(ctx, target, bundle, paths[0]); err != nil {
		return Fail("push_failed", map[string]string{"driver": driver.ID(), "stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	return c.OK("sim.push", map[string]string{"driver": driver.ID(), "bundle": bundle}).Write(c.Stdout)
}

func (c CLI) simMemoryWarning(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return Fail("memory_warning_command_invalid", map[string]string{"usage": "mav sim memory-warning"}).Write(c.Stdout)
	}
	driver, target, ok, err := c.simDataDriver(ctx, "memory_warning", drivers.CapMemoryWarning, "mav setup --install idb")
	if !ok {
		return err
	}
	warner, isWarner := driver.(drivers.MemoryWarningDriver)
	if !isWarner {
		return Fail("memory_warning_driver_missing", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	}
	if err := warner.SimulateMemoryWarning(ctx, target); err != nil {
		return Fail("memory_warning_failed", map[string]string{"driver": driver.ID(), "stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	return c.OK("sim.memoryWarning", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
}

// absoluteExistingFiles makes each path absolute and checks it is a file, so
// a typo fails here with the path instead of inside simctl.
func absoluteExistingFiles(paths []string) ([]string, map[string]string) {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, map[string]string{"file": path, "error": err.Error()}
		}
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			return nil, map[string]string{"file": abs, "error": "not a file"}
		}
		out = append(out, abs)
	}
	return out, nil
}

// Flow steps carry a list of files in one param, newline-separated: a path
// never holds a newline, and a comma (the usual separator) is legal in one.
func joinFlowFiles(files []string) string { return strings.Join(files, "\n") }

func splitFlowFiles(value string) []string {
	var out []string
	for _, file := range strings.Split(value, "\n") {
		if file = strings.TrimSpace(file); file != "" {
			out = append(out, file)
		}
	}
	return out
}

// resolveSimDataStepPaths makes the files a sim.media.add or sim.push step
// names relative to the flow that wrote them, not to wherever mav was run
// from, the way include resolves its file.
func resolveSimDataStepPaths(step *FlowStep, baseDir string) {
	resolve := func(path string) string {
		if path == "" || filepath.IsAbs(path) || isFlowBinding(path) {
			return path
		}
		return filepath.Join(baseDir, path)
	}
	switch step.Action {
	case "sim.media.add":
		files := splitFlowFiles(step.Params["files"])
		for i := range files {
			files[i] = resolve(files[i])
		}
		if len(files) > 0 {
			step.Params["files"] = joinFlowFiles(files)
		}
	case "sim.push":
		if payload := step.Params["payload"]; payload != "" {
			step.Params["payload"] = resolve(payload)
		}
	}
}

// executeSimDataFlowStep runs the four sim.* data steps through the same
// commands a person would type. handled is false for any other action.
func (c CLI) executeSimDataFlowStep(ctx context.Context, step FlowStep) (map[string]string, bool, error) {
	var args []string
	code := ""
	switch step.Action {
	case "sim.keychain.clear":
		args, code = []string{"keychain", "clear"}, "keychain_clear_failed"
	case "sim.media.add":
		args, code = append([]string{"media", "add"}, splitFlowFiles(step.Params["files"])...), "media_add_failed"
	case "sim.push":
		args = []string{"push", "--payload", step.Params["payload"]}
		if bundle := step.Params["bundle"]; bundle != "" {
			args = append(args, "--bundle", bundle)
		}
		code = "push_failed"
	case "sim.memoryWarning":
		args, code = []string{"memory-warning"}, "memory_warning_failed"
	default:
		return nil, false, nil
	}
	var out strings.Builder
	err := c.withStdout(&out).sim(ctx, GlobalOptions{}, args)
	fields := copyParams(step.Params)
	stepErr := commandOutputErr(err, out.String(), code)
	if stepErr != nil {
		if detail := firstLine(strings.TrimSpace(out.String())); detail != "" {
			fields["detail"] = detail
		}
	} else if driver := okField(out.String(), "driver"); driver != "" {
		fields["driver"] = driver
	}
	return fields, true, stepErr
}

// okField reads one key from a command's ok line.
func okField(output, key string) string {
	for _, token := range strings.Fields(firstLine(strings.TrimSpace(output))) {
		if value, found := strings.CutPrefix(token, key+"="); found {
			return strings.Trim(value, `"`)
		}
	}
	return ""
}

// flowPermissions is open's `permissions:`, written either as the scalar
// `all` or as a mapping of service to value. Spec holds the canonical
// `service=value,...` form open's --permissions takes, sorted by service.
type flowPermissions struct {
	Spec string
}

func (p *flowPermissions) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		p.Spec = strings.TrimSpace(node.Value)
		return nil
	case yaml.MappingNode:
		values := map[string]string{}
		if err := node.Decode(&values); err != nil {
			return err
		}
		keys := make([]string, 0, len(values))
		for key := range values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, key+"="+values[key])
		}
		p.Spec = strings.Join(parts, ",")
		return nil
	default:
		return fmt.Errorf("permissions must be all or a mapping such as { notifications: allow, location: always }")
	}
}

// simDataDoctorSurfaces are the simulator data surfaces doctor reports, each
// with the field it fills and the step that fixes a missing driver.
var simDataDoctorSurfaces = []struct {
	field string
	cap   drivers.Capability
	next  string
}{
	{"sim_permissions_driver", drivers.CapPermissions, xcrunNext},
	{"sim_notification_permission_driver", drivers.CapNotificationPermission, "mav setup --install idb"},
	{"sim_camera_permission_driver", drivers.CapCameraPermission, "mav setup --install idb"},
	{"sim_keychain_driver", drivers.CapKeychainReset, xcrunNext},
	{"sim_media_driver", drivers.CapMediaAdd, xcrunNext},
	{"sim_push_driver", drivers.CapPush, xcrunNext},
	{"sim_memory_warning_driver", drivers.CapMemoryWarning, "mav setup --install idb"},
}

// addSimDataDoctorFields says which driver serves each simulator data
// surface, through the same router the commands use, or `missing` and what
// to install. It is reported for the simulator whatever the configured
// target, like the rest of doctor's sim_* matrix.
func (c CLI) addSimDataDoctorFields(ctx context.Context, cfg Config, fields map[string]string) {
	if targetKind(cfg) == drivers.KindMac {
		return
	}
	target := targetFromConfig(cfg)
	target.Kind = drivers.KindSim
	router := c.router()
	var next []string
	for _, surface := range simDataDoctorSurfaces {
		driver, _, err := router.Route(ctx, surface.cap, target, "")
		if err != nil {
			fields[surface.field] = "missing"
			if !slices.Contains(next, surface.next) {
				next = append(next, surface.next)
			}
			continue
		}
		fields[surface.field] = driver.ID()
	}
	// One next for the group: the same two installs fix all seven.
	if len(next) > 0 {
		fields["sim_data_next"] = strings.Join(next, "; ")
	}
}
