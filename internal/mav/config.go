package mav

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/bitomule/mav/internal/mav/drivers"
)

const (
	MavDir        = ".mav"
	ConfigFile    = ".mav/config.yaml"
	AppMapFile    = ".mav/app-map.yaml"
	CurrentRunRef = ".mav/current-run"
)

type Config struct {
	InputContext *drivers.InputContext

	ProjectName      string
	Root             string
	TargetKind       string
	AppTarget        string
	DeviceTarget     string
	DeviceUDID       string
	DeviceName       string
	BundleID         string
	ProcessName      string
	SimulatorUDID    string
	SimulatorName    string
	SimulatorRuntime string
	Locale           string
	Language         string
	LogSubsystem     string
	LogCategory      string
	AllowShell       bool
	TargetCommand    string

	// DeprecatedKeys names keys the config file still carries that mav reads
	// and ignores, so doctor can say so instead of letting them look live.
	DeprecatedKeys []string

	// TargetCommandRequired says a configured target_command is the only
	// acceptable source of the simulator: if it fails, times out or prints
	// nothing, the command fails instead of quietly falling back to whatever
	// simulator happens to be booted. nil means unset, which resolves to
	// true (see targetCommandRequired) -- the config declared how the target
	// is chosen, so choosing differently in silence contradicts it. Setting
	// it to false is the explicit opt-out back to warn-and-fall-back.
	TargetCommandRequired *bool

	// TargetCommandTimeout bounds a single target_command invocation. Empty
	// means the default (see defaultTargetCommandTimeout). A Go duration
	// string: "90s", "3m".
	TargetCommandTimeout string

	Launch LaunchConfig
	Tools  map[string]bool

	// DefaultProfile and Profiles are kept raw so they can be rewritten
	// without being lost, and so `mav doctor` can list them. ActiveProfile
	// is the one resolved for this invocation ("" if none).
	DefaultProfile string
	Profiles       map[string]profileYAML
	ActiveProfile  string
	Fixtures       map[string][]string

	// VM says the target app runs inside a disposable macOS VM instead of
	// on this machine. Which tool provides that VM is mav's business, not
	// the config's: see internal/mav/vm.go.
	VM bool

	// AppPath is filled by the launch recipe at run time (app_path step);
	// it is neither read from nor written to the YAML. It is how the macOS
	// driver knows which bundle to run, its equivalent of the UDID.
	AppPath string

	// TargetSource records WHERE the resolved target came from, filled by
	// resolveConfigTarget and reported as `target_source=` on every ok
	// line. Neither read from nor written to the YAML. A UDID on its own
	// answers "which simulator" only for a reader willing to compare
	// identifiers by hand; with several agents leasing slots on one
	// machine, the question that actually matters is "is this the one I
	// asked for, or one mav picked for me", and that is not derivable from
	// the UDID. See targetSource* below for the vocabulary.
	TargetSource string
}

// The vocabulary of Config.TargetSource, in precedence order. Every ok line
// carries exactly one of these.
const (
	// targetSourceEnv: MAV_TARGET_KIND/MAV_TARGET_UDID in the environment,
	// which is what `mav run --matrix` sets on its children and what
	// `simpool with`/`acquire` export around a whole command.
	targetSourceEnv = "env"
	// targetSourceConfig: device_udid/simulator_udid pinned in
	// .mav/config.yaml (by hand or by `mav sim select`).
	targetSourceConfig = "config"
	// targetSourceTargetCommand: the UDID printed by target_command, the
	// pool-manager hook (`simpool lease ...` is the documented consumer).
	targetSourceTargetCommand = "target_command"
	// targetSourceBooted: nothing above named a target, and exactly one
	// simulator was booted. More than one is ambiguous and refused -- see
	// resolveBootedSimulator.
	targetSourceBooted = "booted"
	// targetSourceLocalhost: a macOS target. The machine is this one.
	targetSourceLocalhost = "localhost"
)

type LaunchConfig struct {
	Mode     string         `yaml:"mode"`
	Commands LaunchCommands `yaml:"commands"`
}

// LaunchCommands is the base config's launch recipe. The fields carry
// omitempty because in the base "empty" and "absent" mean the same thing:
// no command. The distinction does matter in a platform profile, which
// needs to be able to *override* an inherited command with nothing, which
// is why profiles use their own pointer-based type (see
// profileLaunchCommandsYAML) instead of reusing this one.
type LaunchCommands struct {
	Healthcheck string `yaml:"healthcheck,omitempty"`
	Build       string `yaml:"build,omitempty"`
	AppPath     string `yaml:"app_path,omitempty"`
	Install     string `yaml:"install,omitempty"`
	Launch      string `yaml:"launch,omitempty"`
	Cleanup     string `yaml:"cleanup,omitempty"`
}

func DefaultConfig(root string) Config {
	return Config{
		Root:        root,
		TargetKind:  "simulator",
		LogCategory: "probe",
		Tools:       map[string]bool{},
	}
}

// LoadConfig loads .mav/config.yaml applying whichever profile the
// documented precedence selects. Equivalent to
// LoadConfigWithProfile(root, "").
func LoadConfig(root string) (Config, error) {
	return LoadConfigWithProfile(root, "")
}

// LoadConfigRaw loads the config WITHOUT applying any profile. It is what
// the paths that later write (setup, sim select, device select) must use:
// only a config without an overlay can go back to disk without flattening
// the profile onto the base. See SaveConfig's guardrail.
func LoadConfigRaw(root string) (Config, error) {
	return loadConfig(root, "", true)
}

// LoadConfigWithProfile loads the config and overlays a platform profile.
//
// Selection precedence, strongest to weakest:
//
//  1. profileOverride, whatever an explicit --profile brings
//  2. MAV_PROFILE in the environment
//  3. default_profile in the config itself
//  4. none: the base fields are used as is
//
// A requested profile that does not exist is an error, never a no-op:
// accepting the flag and carrying on with the base would be dead
// configuration of the same kind target_command_ignored exists to make
// visible.
func LoadConfigWithProfile(root, profileOverride string) (Config, error) {
	return loadConfig(root, profileOverride, false)
}

// knownProfileKeys is a profile's contract, written once.
var knownProfileKeys = map[string]bool{
	"target_kind": true, "app_target": true, "process_name": true,
	"target_command": true, "log_subsystem": true, "log_category": true,
	"launch": true, "vm": true,
}

// rejectUnknownProfileKeys turns a key that does not exist inside a
// profile into an error.
//
// yaml.Unmarshal silently ignores what it does not know, and in a profile
// that is especially expensive: you write `fixture: x`, nothing happens,
// and there is no way to tell it apart from the fixture applying and having
// no effect. It used to be scoped to profiles alone, on the grounds that
// they were new and nothing on disk could break; rejectUnknownConfigKeys
// now applies the same rule to the top level, which is where the misspelt
// key that caused an agent to drive somebody else's simulator lived. The
// two stay separate functions because the key sets differ: a profile
// overlays a subset of the base.
func rejectUnknownProfileKeys(data []byte) error {
	var doc struct {
		Profiles map[string]map[string]yaml.Node `yaml:"profiles"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		// The main decode already gave the real error; it is not duplicated
		// here.
		return nil
	}
	for name, fields := range doc.Profiles {
		for key := range fields {
			if !knownProfileKeys[key] {
				return configErr("profile_unknown_key", map[string]string{"profile": name, "key": key})
			}
		}
	}
	return nil
}

// ConfigError is a reason .mav/config.yaml could not be loaded, carrying
// the structured code and fields the CLI has to print rather than a
// sentence to be re-parsed.
//
// It exists because every caller used to flatten any load error into
// `fail code=config_not_found next="mav setup"`. That was already wrong for
// a bad profile or an invalid target_kind, and it became the whole defect
// once an unrecognised key started failing the load: a config that WAS
// there, and was one line from correct, reported as a config that was not
// there, with a remediation (`mav setup`) that rewrites the file rather
// than naming the key. The error had the answer in it; the caller threw it
// away, so `config_unknown_key` never reached a single line of output.
type ConfigError struct {
	Code   string
	Fields map[string]string
}

// Error renders "code key=value ..." so a ConfigError that escapes through
// a plain `error` still names its code first, matching this package's
// convention that an error's text begins with its code.
func (e *ConfigError) Error() string {
	keys := make([]string, 0, len(e.Fields))
	for key := range e.Fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)+1)
	parts = append(parts, e.Code)
	for _, key := range keys {
		parts = append(parts, key+"="+e.Fields[key])
	}
	return strings.Join(parts, " ")
}

func configErr(code string, fields map[string]string) error {
	return &ConfigError{Code: code, Fields: fields}
}

// knownConfigKeys is the set of top-level keys .mav/config.yaml accepts,
// read off configYAML's own yaml tags rather than written out by hand: a
// hand-maintained second list drifts the first time someone adds a field,
// and a drifted list rejects configuration that works.
func knownConfigKeys() map[string]bool {
	keys := map[string]bool{}
	t := reflect.TypeOf(configYAML{})
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("yaml")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" {
			keys[name] = true
		}
	}
	return keys
}

// rejectUnknownConfigKeys turns a top-level key that does not exist into an
// error, the same way rejectUnknownProfileKeys already does inside a
// profile.
//
// It is the top half of the bug this file's target resolution is about. A
// repo wrote `simulator: {udid: ...}` instead of `simulator_udid: ...`;
// yaml.Unmarshal ignored the key it did not know, mav resolved the target
// as if nothing had been configured, picked a booted simulator of its own
// and reported ok. The only trace was a UDID field nobody compares by
// hand. A config file that is ignored in silence is worse than no config
// file, because whoever wrote it believes it is in effect -- so this is an
// error and not a warning: warnings on the ok line are exactly what the
// silent path already produced.
func rejectUnknownConfigKeys(data []byte) error {
	var doc map[string]yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		// The main decode already gave the real error; it is not duplicated
		// here.
		return nil
	}
	known := knownConfigKeys()
	var unknown []string
	for key := range doc {
		if !known[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	valid := make([]string, 0, len(known))
	for key := range known {
		valid = append(valid, key)
	}
	sort.Strings(valid)
	return configErr("config_unknown_key", map[string]string{
		"key":   strings.Join(unknown, ","),
		"path":  ConfigFile,
		"known": strings.Join(valid, ","),
		"next":  "fix or remove the key in .mav/config.yaml; an unrecognised key is ignored, which looks exactly like configuration that had no effect",
	})
}

func loadConfig(root, profileOverride string, skipProfile bool) (Config, error) {
	path := filepath.Join(root, ConfigFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, configErr("config_not_found", map[string]string{"path": path, "next": "mav setup"})
	}
	cfg := DefaultConfig(root)
	var raw configYAML
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return Config{}, err
	}
	if err := rejectUnknownConfigKeys(data); err != nil {
		return Config{}, err
	}
	if err := rejectUnknownProfileKeys(data); err != nil {
		return Config{}, err
	}
	cfg.ProjectName = raw.ProjectName
	cfg.TargetKind = raw.TargetKind
	cfg.AppTarget = raw.AppTarget
	cfg.DeviceTarget = raw.DeviceTarget
	cfg.DeviceUDID = raw.DeviceUDID
	cfg.DeviceName = raw.DeviceName
	cfg.BundleID = firstNonEmpty(raw.App.BundleID, raw.BundleID)
	cfg.ProcessName = firstNonEmpty(raw.App.ProcessName, raw.ProcessName)
	cfg.SimulatorUDID = raw.SimulatorUDID
	cfg.SimulatorName = raw.SimulatorName
	cfg.SimulatorRuntime = raw.SimulatorRuntime
	cfg.Locale = raw.Locale
	cfg.Language = raw.Language
	cfg.LogSubsystem = raw.LogSubsystem
	cfg.LogCategory = raw.LogCategory
	if strings.TrimSpace(raw.PreferredUIDriver) != "" {
		cfg.DeprecatedKeys = append(cfg.DeprecatedKeys, "preferred_ui_driver")
	}
	cfg.AllowShell = raw.AllowShell
	cfg.TargetCommand = raw.TargetCommand
	cfg.TargetCommandRequired = raw.TargetCommandRequired
	cfg.TargetCommandTimeout = raw.TargetCommandTimeout
	cfg.VM = raw.VM
	cfg.Launch = raw.Launch
	cfg.DefaultProfile = raw.DefaultProfile
	cfg.Profiles = raw.Profiles
	cfg.Fixtures = raw.Fixtures
	if cfg.Launch.Mode == "" && hasLaunchCommands(cfg.Launch.Commands) {
		cfg.Launch.Mode = "custom"
	}
	if cfg.TargetKind == "" {
		cfg.TargetKind = "simulator"
	}
	// The profile applies BEFORE the MAV_TARGET_* variables: those are set
	// by `mav run --matrix` in its children to pin a specific device, and
	// pinning a device is a more specific decision than choosing a
	// platform.
	if !skipProfile {
		if err := applyProfile(&cfg, profileOverride); err != nil {
			return Config{}, err
		}
	}
	// MAV_TARGET_KIND, when set, REPLACES the target wholesale: the three
	// companion variables are assigned even when empty, so a matrix child
	// handed only a kind starts from a clean target instead of inheriting a
	// pin out of the config file. That is deliberate and stays.
	if kind := os.Getenv("MAV_TARGET_KIND"); kind != "" {
		cfg.TargetKind = kind
		cfg.SimulatorUDID = os.Getenv("MAV_TARGET_UDID")
		cfg.SimulatorName = os.Getenv("MAV_TARGET_NAME")
		cfg.SimulatorRuntime = os.Getenv("MAV_TARGET_RUNTIME")
		if kind == "device" {
			cfg.DeviceUDID = os.Getenv("MAV_TARGET_UDID")
			cfg.DeviceName = os.Getenv("MAV_TARGET_NAME")
		}
	} else {
		// Without a kind there is no "replace the target" intent to honour,
		// so each variable overlays on its own onto the kind the config
		// already resolved to, and an empty one changes nothing.
		//
		// Missing through v0.19.2: the whole overlay hung off
		// MAV_TARGET_KIND being non-empty, so MAV_TARGET_UDID on its own
		// did nothing, while SKILL.md documented these four as pinning the
		// target and beating both a config pin and target_command. Measured
		// in a repo with target_command configured, `MAV_TARGET_UDID=... mav
		// ui tree` drove the UDID target_command returned instead -- another
		// agent's simulator, with nothing on the ok line saying so.
		if udid := os.Getenv("MAV_TARGET_UDID"); udid != "" {
			if cfg.TargetKind == "device" {
				cfg.DeviceUDID = udid
			} else {
				cfg.SimulatorUDID = udid
			}
		}
		// The name and the runtime overlay but do not pin: neither resolves
		// to a UDID anywhere in mav, with or without a kind, so whatever
		// does resolve one (target_command, the booted fallback) overwrites
		// them rather than being skipped. See envNamesTarget in target.go.
		if name := os.Getenv("MAV_TARGET_NAME"); name != "" {
			if cfg.TargetKind == "device" {
				cfg.DeviceName = name
			} else {
				cfg.SimulatorName = name
			}
		}
		if runtime := os.Getenv("MAV_TARGET_RUNTIME"); runtime != "" {
			cfg.SimulatorRuntime = runtime
		}
	}
	// At the end on purpose: the target_kind can come from the file, from a
	// profile or from MAV_TARGET_KIND, and all three sources have to pass
	// through the same filter. Validating it before the overlay would let
	// through exactly the case that matters most, a profile declaring a
	// platform that does not exist yet.
	if err := validateTargetKind(cfg.TargetKind); err != nil {
		return Config{}, err
	}
	// After validateTargetKind for the same reason it runs last: `vm` and
	// `target_kind` can each arrive from the file, a profile or the
	// environment, and the pair is only coherent once both are settled.
	if err := validateVM(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// applyProfile resolves which profile applies and overlays its fields on
// cfg.
func applyProfile(cfg *Config, override string) error {
	name := strings.TrimSpace(override)
	if name == "" {
		name = strings.TrimSpace(os.Getenv("MAV_PROFILE"))
	}
	if name == "" {
		name = strings.TrimSpace(cfg.DefaultProfile)
	}
	if name == "" {
		return nil
	}
	profile, ok := cfg.Profiles[name]
	if !ok {
		return configErr("profile_not_found", map[string]string{"name": name, "available": strings.Join(profileNames(*cfg), ",")})
	}
	cfg.ActiveProfile = name
	overlayString(&cfg.TargetKind, profile.TargetKind)
	overlayString(&cfg.AppTarget, profile.AppTarget)
	overlayString(&cfg.ProcessName, profile.ProcessName)
	overlayString(&cfg.TargetCommand, profile.TargetCommand)
	overlayString(&cfg.LogSubsystem, profile.LogSubsystem)
	overlayString(&cfg.LogCategory, profile.LogCategory)
	overlayBool(&cfg.VM, profile.VM)
	if profile.Launch != nil {
		overlayString(&cfg.Launch.Mode, profile.Launch.Mode)
		if c := profile.Launch.Commands; c != nil {
			overlayString(&cfg.Launch.Commands.Healthcheck, c.Healthcheck)
			overlayString(&cfg.Launch.Commands.Build, c.Build)
			overlayString(&cfg.Launch.Commands.AppPath, c.AppPath)
			overlayString(&cfg.Launch.Commands.Install, c.Install)
			overlayString(&cfg.Launch.Commands.Launch, c.Launch)
			overlayString(&cfg.Launch.Commands.Cleanup, c.Cleanup)
		}
	}
	return nil
}

// overlayBool is overlayString for a bool field, with the same "nil means
// inherit" contract.
func overlayBool(base *bool, override *bool) {
	if override == nil {
		return
	}
	*base = *override
}

// overlayString applies a profile field over the base's. A nil pointer
// means "the profile says nothing, inherit"; a pointer to the empty string
// means "the profile explicitly says there is nothing here", which is NOT
// the same.
func overlayString(base *string, override *string) {
	if override == nil {
		return
	}
	*base = *override
}

func profileNames(cfg Config) []string {
	names := make([]string, 0, len(cfg.Profiles))
	for name := range cfg.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type configYAML struct {
	ProjectName      string        `yaml:"project_name"`
	TargetKind       string        `yaml:"target_kind"`
	AppTarget        string        `yaml:"app_target,omitempty"`
	DeviceTarget     string        `yaml:"device_target,omitempty"`
	DeviceUDID       string        `yaml:"device_udid,omitempty"`
	DeviceName       string        `yaml:"device_name,omitempty"`
	BundleID         string        `yaml:"bundle_id"`
	ProcessName      string        `yaml:"process_name"`
	App              configAppYAML `yaml:"app"`
	SimulatorUDID    string        `yaml:"simulator_udid"`
	SimulatorName    string        `yaml:"simulator_name"`
	SimulatorRuntime string        `yaml:"simulator_runtime"`
	Locale           string        `yaml:"locale"`
	Language         string        `yaml:"language"`
	LogSubsystem     string        `yaml:"log_subsystem"`
	LogCategory      string        `yaml:"log_category"`
	// PreferredUIDriver is read and never written. Nothing ever routed by it:
	// the router picks each capability by health and cost, and AXe 2 is the
	// tree, tap and typing driver on purpose (idb measured 20 labels where
	// AXe 2 read 27, and lost the ids a flow waits on). A config that still
	// carries it loads, doctor names it as obsolete, and the next setup
	// rewrites the file without it.
	PreferredUIDriver     string       `yaml:"preferred_ui_driver,omitempty"`
	AllowShell            bool         `yaml:"allow_shell,omitempty"`
	TargetCommand         string       `yaml:"target_command,omitempty"`
	TargetCommandRequired *bool        `yaml:"target_command_required,omitempty"`
	TargetCommandTimeout  string       `yaml:"target_command_timeout,omitempty"`
	VM                    bool         `yaml:"vm,omitempty"`
	Launch                LaunchConfig `yaml:"launch,omitempty"`

	DefaultProfile string                 `yaml:"default_profile,omitempty"`
	Profiles       map[string]profileYAML `yaml:"profiles,omitempty"`

	// Fixtures are named states: lists of commands that leave the app in a
	// known situation before launching it. They are not a data format, mav
	// does not know what a fixture is inside, it only runs them, because
	// how to seed is specific to each app and formalizing it here would
	// force everyone into the same format.
	Fixtures map[string][]string `yaml:"fixtures,omitempty"`
}

// profileYAML is a platform profile's overlay layer. All fields are
// pointers on purpose: yaml.Unmarshal onto a plain string does not
// distinguish "absent" from `""`, and that distinction is exactly what a
// profile needs. A nil field inherits from the base; a present field wins,
// even when it holds the empty string, which is how the macOS profile
// cancels the inherited `simctl install`.
//
// The field list is deliberately closed, not open: if configYAML gains a
// new field that should be overridable, it must be added here by hand.
// TestProfileOverridableFieldsAreExhaustive exists so that omission breaks
// the build instead of being silently ignored.
type profileYAML struct {
	TargetKind    *string            `yaml:"target_kind,omitempty"`
	AppTarget     *string            `yaml:"app_target,omitempty"`
	ProcessName   *string            `yaml:"process_name,omitempty"`
	TargetCommand *string            `yaml:"target_command,omitempty"`
	LogSubsystem  *string            `yaml:"log_subsystem,omitempty"`
	LogCategory   *string            `yaml:"log_category,omitempty"`
	Launch        *profileLaunchYAML `yaml:"launch,omitempty"`

	// VM overlays the base's `vm`. A pointer for the same reason as the
	// rest: a profile has to be able to turn it OFF for a profile that
	// inherits a base with `vm: true`, and `false` is indistinguishable
	// from absent on a plain bool.
	VM *bool `yaml:"vm,omitempty"`
}

type profileLaunchYAML struct {
	Mode     *string                    `yaml:"mode,omitempty"`
	Commands *profileLaunchCommandsYAML `yaml:"commands,omitempty"`
}

type profileLaunchCommandsYAML struct {
	Healthcheck *string `yaml:"healthcheck,omitempty"`
	Build       *string `yaml:"build,omitempty"`
	AppPath     *string `yaml:"app_path,omitempty"`
	Install     *string `yaml:"install,omitempty"`
	Launch      *string `yaml:"launch,omitempty"`
	Cleanup     *string `yaml:"cleanup,omitempty"`
}

type configAppYAML struct {
	BundleID    string `yaml:"bundle_id"`
	ProcessName string `yaml:"process_name"`
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// SaveConfig serializa cfg a .mav/config.yaml.
//
// It uses yaml.Marshal deliberately instead of the hand-written writer
// that lived here before: that one omitted empty values (writeCommandKV),
// which makes it impossible to express "this field is present and holds
// the empty string". That distinction did not matter while the config was
// flat, but it is exactly the one platform profiles need so a profile can
// *cancel* a command inherited from the base instead of inheriting it.
//
// Note on what does NOT change: this function rebuilds the whole file, so
// comments the user wrote by hand are lost. That already happened with the
// previous writer; SaveConfig has never read the prior file to preserve
// anything.
func SaveConfig(root string, cfg Config) error {
	// A cfg with a profile applied is NO longer the base: its fields are
	// the overlay's result. Writing it would flatten the profile onto the
	// base; a `mav sim select` in a repo with default_profile: macos would
	// leave the macOS app_target as the base app_target and the profile
	// would stop making sense, silently and with no way back. It is
	// rejected by construction instead of trusting no caller ever slips.
	if cfg.ActiveProfile != "" {
		return fmt.Errorf("config_save_with_active_profile profile=%s (next: reload the config without a profile before saving)", cfg.ActiveProfile)
	}
	if err := os.MkdirAll(filepath.Join(root, MavDir), 0o755); err != nil {
		return err
	}
	raw := configYAML{
		ProjectName:  cfg.ProjectName,
		TargetKind:   targetKindLabel(targetKind(cfg)),
		AppTarget:    cfg.AppTarget,
		DeviceTarget: cfg.DeviceTarget,
		DeviceUDID:   cfg.DeviceUDID,
		DeviceName:   cfg.DeviceName,
		// bundle_id and process_name are written in both places on purpose:
		// LoadConfig reads them with firstNonEmpty(raw.App.X, raw.X), so a
		// config written by mav has to remain readable through both paths.
		App: configAppYAML{
			BundleID:    cfg.BundleID,
			ProcessName: cfg.ProcessName,
		},
		BundleID:              cfg.BundleID,
		ProcessName:           cfg.ProcessName,
		SimulatorUDID:         cfg.SimulatorUDID,
		SimulatorName:         cfg.SimulatorName,
		SimulatorRuntime:      cfg.SimulatorRuntime,
		Locale:                cfg.Locale,
		Language:              cfg.Language,
		LogSubsystem:          probeLogSubsystem(cfg),
		LogCategory:           probeLogCategory(cfg),
		AllowShell:            cfg.AllowShell,
		TargetCommand:         strings.TrimSpace(cfg.TargetCommand),
		TargetCommandRequired: cfg.TargetCommandRequired,
		TargetCommandTimeout:  strings.TrimSpace(cfg.TargetCommandTimeout),
		VM:                    cfg.VM,
		DefaultProfile:        cfg.DefaultProfile,
		Profiles:              cfg.Profiles,
		Fixtures:              cfg.Fixtures,
	}
	if cfg.Launch.Mode != "" || hasLaunchCommands(cfg.Launch.Commands) {
		mode := cfg.Launch.Mode
		if mode == "" {
			mode = "custom"
		}
		raw.Launch = LaunchConfig{Mode: mode, Commands: cfg.Launch.Commands}
	}
	data, err := yaml.Marshal(raw)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, ConfigFile), data, 0o644)
}

func writeCommandKV(b *strings.Builder, key, value string) {
	if strings.TrimSpace(value) == "" {
		return
	}
	b.WriteString("    ")
	b.WriteString(key)
	b.WriteString(": ")
	b.WriteString(yamlQuote(value))
	b.WriteString("\n")
}

func setLaunchCommand(commands *LaunchCommands, key, value string) {
	switch key {
	case "healthcheck":
		commands.Healthcheck = value
	case "build":
		commands.Build = value
	case "app_path":
		commands.AppPath = value
	case "install":
		commands.Install = value
	case "launch":
		commands.Launch = value
	case "cleanup":
		commands.Cleanup = value
	}
}

func hasLaunchCommands(commands LaunchCommands) bool {
	return strings.TrimSpace(commands.Healthcheck) != "" ||
		strings.TrimSpace(commands.Build) != "" ||
		strings.TrimSpace(commands.AppPath) != "" ||
		strings.TrimSpace(commands.Install) != "" ||
		strings.TrimSpace(commands.Launch) != "" ||
		strings.TrimSpace(commands.Cleanup) != ""
}

func splitYAMLKV(line string) (string, string, bool) {
	parts := strings.SplitN(line, ":", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	key := strings.TrimSpace(parts[0])
	value := strings.TrimSpace(parts[1])
	if unquoted, err := strconv.Unquote(value); err == nil {
		value = unquoted
	} else if len(value) >= 2 {
		first := value[0]
		last := value[len(value)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			value = value[1 : len(value)-1]
		}
	}
	return key, value, true
}

func yamlQuote(value string) string {
	if value == "" {
		return `""`
	}
	if strings.ContainsAny(value, ":#{}[]&,*?|-<>=!%@\\\"' \t") {
		return fmt.Sprintf("%q", value)
	}
	return value
}

func SetupConfig(root string, runner Runner) (Config, error) {
	cfg := DefaultConfig(root)
	cfg.TargetKind = "simulator"
	cfg.ProjectName = filepath.Base(root)
	cfg.AppTarget = detectAppTarget(root, cfg.ProjectName)
	cfg.DeviceTarget = cfg.AppTarget
	cfg.BundleID = detectBundleID(root)
	cfg.LogSubsystem = probeLogSubsystem(cfg)
	cfg.LogCategory = probeLogCategory(cfg)
	cfg.ProcessName = detectScalar(root, "executable_name")
	if cfg.ProcessName == "" {
		cfg.ProcessName = processNameFromBundle(cfg.BundleID, cfg.ProjectName)
	}
	for _, tool := range knownTools() {
		_, err := runner.LookPath(tool)
		cfg.Tools[tool] = err == nil
	}
	if cfg.Tools["xcrun"] {
		udid, name, runtime := detectBootedSimulator(runner)
		cfg.SimulatorUDID = udid
		cfg.SimulatorName = name
		cfg.SimulatorRuntime = runtime
	}
	if candidate, ok := selectLaunchCandidate(root, cfg); ok {
		if candidate.AppTarget != "" {
			cfg.AppTarget = candidate.AppTarget
			cfg.DeviceTarget = candidate.AppTarget
		}
		if candidate.BundleID != "" {
			cfg.BundleID = candidate.BundleID
		}
		cfg.Launch = candidate.Launch
	} else {
		cfg.Launch = defaultLaunchConfig(cfg)
	}
	return cfg, nil
}

func defaultLaunchConfig(cfg Config) LaunchConfig {
	if cfg.BundleID != "" {
		return LaunchConfig{
			Mode: "already_installed",
			Commands: LaunchCommands{
				Launch: `xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"`,
			},
		}
	}
	return LaunchConfig{}
}

func mergeSetupConfig(existing, detected Config) Config {
	merged := detected
	if existing.ProjectName != "" {
		merged.ProjectName = existing.ProjectName
	}
	if existing.BundleID != "" {
		merged.BundleID = existing.BundleID
	}
	if existing.ProcessName != "" {
		merged.ProcessName = existing.ProcessName
	}
	if existing.SimulatorUDID != "" {
		merged.SimulatorUDID = existing.SimulatorUDID
		merged.SimulatorName = existing.SimulatorName
		merged.SimulatorRuntime = existing.SimulatorRuntime
	}
	if existing.TargetKind != "" {
		merged.TargetKind = targetKindLabel(targetKind(existing))
	}
	if existing.DeviceUDID != "" {
		merged.DeviceUDID = existing.DeviceUDID
	}
	if existing.DeviceName != "" {
		merged.DeviceName = existing.DeviceName
	}
	if existing.Locale != "" {
		merged.Locale = existing.Locale
	}
	if existing.Language != "" {
		merged.Language = existing.Language
	}
	if existing.LogSubsystem != "" {
		merged.LogSubsystem = existing.LogSubsystem
	}
	if existing.LogCategory != "" {
		merged.LogCategory = existing.LogCategory
	}
	if existing.AllowShell {
		merged.AllowShell = true
	}
	if existing.TargetCommand != "" {
		merged.TargetCommand = existing.TargetCommand
	}
	// Carried forward beside TargetCommand, not with it: these two are the
	// policy attached to it, and `mav setup` dropping them would silently
	// re-arm the hard failure on a project that had explicitly opted out,
	// and silently reset a slower pool manager's timeout to the default.
	// Silently substituting a different value for one the config states is
	// exactly the bug target_command_required exists to close.
	if existing.TargetCommandRequired != nil {
		merged.TargetCommandRequired = existing.TargetCommandRequired
	}
	if existing.TargetCommandTimeout != "" {
		merged.TargetCommandTimeout = existing.TargetCommandTimeout
	}
	if existing.AppTarget != "" {
		merged.AppTarget = existing.AppTarget
	}
	if existing.DeviceTarget != "" {
		merged.DeviceTarget = existing.DeviceTarget
	}
	if existing.Launch.Mode != "" || hasLaunchCommands(existing.Launch.Commands) {
		merged.Launch = existing.Launch
	}
	return merged
}

func probeLogSubsystem(cfg Config) string {
	if cfg.LogSubsystem != "" {
		return cfg.LogSubsystem
	}
	if cfg.BundleID != "" {
		return "mav." + cfg.BundleID
	}
	if cfg.ProjectName != "" {
		return "mav." + strings.ToLower(regexp.MustCompile(`[^a-zA-Z0-9_.-]+`).ReplaceAllString(cfg.ProjectName, "-"))
	}
	return "mav.probe"
}

func probeLogCategory(cfg Config) string {
	if cfg.LogCategory != "" {
		return cfg.LogCategory
	}
	return "probe"
}

// bootedSimulator is one entry of `xcrun simctl list devices booted`.
type bootedSimulator struct {
	UDID    string
	Name    string
	Runtime string
}

// detectBootedSimulators lists every booted simulator, sorted by UDID.
//
// The sort is not cosmetic. This used to be a single-result function that
// returned the first match of a `range` over simctl's runtime->devices MAP,
// and Go randomises map iteration: with two simulators booted, two
// consecutive mav commands could legitimately drive two different devices,
// and nothing in the output said which. Returning the whole list lets the
// caller refuse an ambiguous choice instead of making one; the sort makes
// the list itself reproducible so tests and error messages are stable.
func detectBootedSimulators(runner Runner) []bootedSimulator {
	result := runner.Run(context.Background(), "xcrun", "simctl", "list", "devices", "booted", "-j")
	if result.Err != nil {
		return nil
	}
	var parsed struct {
		Devices map[string][]struct {
			UDID  string `json:"udid"`
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"devices"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &parsed); err != nil {
		return nil
	}
	var booted []bootedSimulator
	for runtime, devices := range parsed.Devices {
		for _, device := range devices {
			if device.State == "Booted" && device.UDID != "" {
				booted = append(booted, bootedSimulator{UDID: device.UDID, Name: device.Name, Runtime: runtime})
			}
		}
	}
	sort.Slice(booted, func(i, j int) bool { return booted[i].UDID < booted[j].UDID })
	return booted
}

// detectBootedSimulator is `mav setup`'s view of the same list: setup is
// writing a config for a human to review, so proposing the first booted
// simulator is a suggestion, not a silent dispatch decision, and it stays
// a single answer. Deterministic now that the list is sorted.
func detectBootedSimulator(runner Runner) (string, string, string) {
	booted := detectBootedSimulators(runner)
	if len(booted) == 0 {
		return "", "", ""
	}
	return booted[0].UDID, booted[0].Name, booted[0].Runtime
}

func detectAppTarget(root, projectName string) string {
	var candidates []string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if shouldSkipDir(root, path) {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Base(path) != "BUILD.bazel" {
			return nil
		}
		if strings.Contains(path, "bazel-") || strings.Contains(path, "/.git/") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil || !strings.Contains(string(data), "ios_application(") {
			return nil
		}
		pkg := strings.TrimPrefix(filepath.Dir(path), root)
		pkg = strings.Trim(pkg, string(filepath.Separator))
		for _, name := range iosApplicationNames(string(data)) {
			if strings.Contains(strings.ToLower(name), "release") {
				continue
			}
			if strings.Contains(strings.ToLower(name), "extension") {
				continue
			}
			if pkg == "" {
				candidates = append(candidates, "//:"+name)
			} else {
				candidates = append(candidates, "//"+filepath.ToSlash(pkg)+":"+name)
			}
		}
		return nil
	})
	sort.Strings(candidates)
	if len(candidates) == 0 {
		return ""
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return targetScore(candidates[i], projectName) > targetScore(candidates[j], projectName)
	})
	return candidates[0]
}

func iosApplicationNames(data string) []string {
	var names []string
	nameRe := regexp.MustCompile(`(?m)\bname\s*=\s*"([^"]+)"`)
	for _, block := range ruleBlocks(data, "ios_application") {
		if match := nameRe.FindStringSubmatch(block); len(match) == 2 {
			names = append(names, match[1])
		}
	}
	return names
}

func ruleBlocks(data, rule string) []string {
	var blocks []string
	needle := rule + "("
	for offset := 0; ; {
		index := strings.Index(data[offset:], needle)
		if index < 0 {
			return blocks
		}
		start := offset + index
		pos := start + len(needle)
		depth := 1
		inString := false
		escaped := false
		for pos < len(data) {
			ch := data[pos]
			if inString {
				if escaped {
					escaped = false
				} else if ch == '\\' {
					escaped = true
				} else if ch == '"' {
					inString = false
				}
				pos++
				continue
			}
			switch ch {
			case '"':
				inString = true
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					blocks = append(blocks, data[start:pos+1])
					pos++
					goto next
				}
			}
			pos++
		}
	next:
		offset = pos
	}
}

func detectBundleID(root string) string {
	if value := detectBundleFromBzl(root, "bundle_id_debug"); value != "" {
		return value
	}
	if value := detectBundleFromBzl(root, "bundle_id"); value != "" {
		return value
	}
	if value := detectBundleFromPBXProj(root); value != "" {
		return value
	}
	if value := detectBundleFromInfoPlist(root); value != "" {
		return value
	}
	re := regexp.MustCompile(`bundle_id\s*=\s*"([^"]+)"`)
	var found string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if shouldSkipDir(root, path) {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Base(path) != "BUILD.bazel" || found != "" {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		if match := re.FindStringSubmatch(string(data)); len(match) == 2 {
			found = match[1]
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func detectBundleFromPBXProj(root string) string {
	re := regexp.MustCompile(`PRODUCT_BUNDLE_IDENTIFIER\s*=\s*([^;\n]+)`)
	var found string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if d.IsDir() {
			if shouldSkipDir(root, path) {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Base(path) != "project.pbxproj" {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		for _, match := range re.FindAllStringSubmatch(string(data), -1) {
			value := strings.Trim(strings.TrimSpace(match[1]), `"`)
			if value != "" && !strings.Contains(value, "$(") {
				found = value
				return filepath.SkipAll
			}
		}
		return nil
	})
	return found
}

func detectBundleFromInfoPlist(root string) string {
	re := regexp.MustCompile(`(?s)<key>CFBundleIdentifier</key>\s*<string>([^<]+)</string>`)
	var found string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if d.IsDir() {
			if shouldSkipDir(root, path) {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Base(path) != "Info.plist" {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		if match := re.FindStringSubmatch(string(data)); len(match) == 2 {
			value := strings.TrimSpace(match[1])
			if value != "" && !strings.Contains(value, "$(") {
				found = value
				return filepath.SkipAll
			}
		}
		return nil
	})
	return found
}

func detectBundleFromBzl(root, key string) string {
	return detectScalar(root, key)
}

func detectScalar(root, key string) string {
	re := regexp.MustCompile(key + `\s*=\s*"([^"]+)"`)
	var found string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if shouldSkipDir(root, path) {
				return filepath.SkipDir
			}
			return nil
		}
		if (filepath.Ext(path) != ".bzl" && filepath.Base(path) != "BUILD.bazel") || found != "" {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		if match := re.FindStringSubmatch(string(data)); len(match) == 2 {
			found = match[1]
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func shouldSkipDir(root, path string) bool {
	if path == root {
		return false
	}
	base := filepath.Base(path)
	if strings.HasPrefix(base, ".") {
		return true
	}
	if strings.HasPrefix(base, "bazel-") || base == "bazel-bin" || base == "bazel-out" || base == "bazel-testlogs" {
		return true
	}
	return false
}

func targetScore(target, projectName string) int {
	score := 0
	lower := strings.ToLower(target)
	project := strings.ToLower(projectName)
	if strings.Contains(lower, "//"+project+"/") || strings.Contains(lower, "//"+project+":") {
		score += 100
	}
	if strings.HasSuffix(lower, project+"app") || strings.HasSuffix(lower, ":app") {
		score += 50
	}
	if strings.Contains(lower, "test") {
		score -= 25
	}
	return score
}

func processNameFromBundle(bundleID, fallback string) string {
	if bundleID == "" {
		return fallback
	}
	parts := strings.Split(bundleID, ".")
	if len(parts) == 0 {
		return fallback
	}
	return parts[len(parts)-1]
}

// persistTargetSelection writes to disk ONLY the target selection (which
// simulator or device, plus locale/language) without dragging along the
// rest of the in-memory cfg, which may come with a profile already
// overlaid.
//
// It exists because `mav sim select`, `mav device select` and the explicit
// pin of `mav open --device/--ios/--udid` are the only three things that
// write config mid-session, and all three start from a resolved cfg.
// Saving it whole would flatten the profile onto the base (see SaveConfig's
// guardrail).
func persistTargetSelection(root string, cfg Config) error {
	base, err := LoadConfigRaw(root)
	if err != nil {
		return err
	}
	base.TargetKind = cfg.TargetKind
	base.SimulatorUDID = cfg.SimulatorUDID
	base.SimulatorName = cfg.SimulatorName
	base.SimulatorRuntime = cfg.SimulatorRuntime
	base.DeviceUDID = cfg.DeviceUDID
	base.DeviceName = cfg.DeviceName
	base.Locale = cfg.Locale
	base.Language = cfg.Language
	return SaveConfig(root, base)
}

// validateTargetKind rejects target_kind labels mav does not know.
//
// Without this the config fails OPEN, which in this specific case is
// dangerous: targetKind() returns KindDevice only for the literal "device"
// and sends everything else to KindSim, and targetKindLabel() normalizes
// it back to "simulator" on write. So a hand-written `target_kind: macos`
// gives no error; it behaves as a simulator from start to finish.
//
// The outcome is not theoretical: that run would resolve target_command
// (an iPhone `simpool lease`), lease and boot a simulator, and with
// --clear-state route CapUninstall against it using the bundle_id, which
// in a multiplatform app like Nokoru is the SAME on iOS and macOS. That
// is, it would uninstall the iOS app from the simulator during a "macOS"
// run. And the uninstall's result was not even checked until recently.
//
// When drivers.KindMac arrives, "macos" becomes a valid value and is added
// here. Until then, noise instead of silence.
func validateTargetKind(kind string) error {
	switch kind {
	case "simulator", "device", "macos":
		return nil
	default:
		return configErr("target_kind_invalid", map[string]string{"value": kind, "valid": "simulator,device,macos"})
	}
}

// validateVM rejects `vm: true` on a target mav cannot put in a VM. Only
// macOS can: a simulator or a physical device is reached from this machine,
// and a nested VM would either be a second simulator nobody asked for or an
// iPhone that is not plugged into it. Accepting the flag there and ignoring
// it would leave someone believing they are isolated when nothing changed.
func validateVM(cfg Config) error {
	if !cfg.VM {
		return nil
	}
	if targetKind(cfg) != drivers.KindMac {
		return configErr("vm_unsupported_target", map[string]string{"target_kind": targetKindLabel(targetKind(cfg)), "valid": "macos"})
	}
	return nil
}
