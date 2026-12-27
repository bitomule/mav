package mav

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bitomule/mav/internal/mav/drivers"
)

type CLI struct {
	Runner Runner
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Root   string
	run    *RunState // nil = fall back to reading .mav/current-run from disk

	// host and vm are set only while an invocation is attached to a leased
	// machine (see withVM). host keeps the local Runner reachable for the
	// half of the launch recipe that has to stay here -- the build -- and
	// vm carries the file transfer that brings evidence back.
	host  Runner
	vmRun *vmRunner

	// keepVM survives a `stop` without handing the machine back. It exists
	// for exactly one caller: `open` tearing down the run it supersedes,
	// which is about that run's processes and not about the machine the new
	// run is one line away from using.
	keepVM bool

	// permissions are granted by the launch recipe between install and
	// launch (see applyPermissions). Like skipBuild they ride on the CLI so
	// the recipe needs no new parameter.
	permissions *permissionPlan

	// skipBuild reuses the artifact the launch recipe's build step would
	// have produced. It lives on the CLI, not on open's args, because `mav
	// run --skip-build` has to reach every `open` step the flow dispatches,
	// and those go through this same value.
	skipBuild bool
	// recordMocks overrides every network.mock step in `mav run` (all,
	// missing, or none), set by --record-mocks or MAV_RECORD_MOCKS.
	recordMocks string
	// launchExtras is the arguments and environment one flow `open` step adds
	// to the recipe's launch. Set per step on a copy of the CLI.
	launchExtras launchExtras

	// tapFallback carries the reason a selector tap ended up going through
	// the tree and coordinates. uiTap dispatches that fallback by calling
	// itself with --x/--y, and without this the result line would read as a
	// plain coordinate tap: the agent would never learn that the selector
	// path is broken on this machine.
	tapFallback map[string]string

	// tapFallbackSink, when set, receives the tree-fallback context the
	// moment tapSelectorViaTree dispatches. The flow "tap" step runs uiTap
	// into a private buffer and discards its ok line on success, so without
	// this the fallback diagnosis (selector_via/selector_error/next) would
	// never reach the step record inside `mav run`.
	tapFallbackSink *map[string]string

	// systemMatchSink, when set, is raised by a condition that missed in the
	// app tree and matched in the system tree (system_fallback.go), so a wait
	// can say source=system on its ok line.
	systemMatchSink *bool

	// background holds the helpers a flow started with a background exec
	// step (exec_background.go). runFlow stops whatever is left when the run
	// ends, however it ends.
	background *backgroundProcesses

	// trees is this run's screen: the last tree read, a dirty bit, and the
	// element a find chose and has not acted on yet. A pointer so the copies
	// withStdout and friends make all share one, and nil - the default - is a
	// cache that never hits, so a command that was never given one reads the
	// screen exactly as often as it always did.
	trees         *treeCache
	driverSession *driverSession

	// skipTargetResolution is set once per invocation, before dispatch, for
	// a command that never sends anything to a simulator or device (see
	// commandNeedsTarget). Without it, c.OK's withResolvedTarget resolves
	// the target -- including running target_command -- purely to decorate
	// an ok line, so `mav flow lint` (a static check of a YAML file) leased
	// a simpool slot and started a cold simulator just to report a udid
	// nobody asked for.
	skipTargetResolution bool

	// rawOutput mirrors --raw for the paths that print a native AXe envelope
	// but are not handed GlobalOptions, such as automationFailure.
	rawOutput bool
}

func (c CLI) withSkipBuild(skip bool) CLI {
	c.skipBuild = c.skipBuild || skip
	return c
}

func (c CLI) withRecordMocks(mode string) CLI {
	c.recordMocks = mode
	return c
}

func (c CLI) withTapFallback(fields map[string]string) CLI {
	c.tapFallback = fields
	return c
}

// withFallbackFields copies c.tapFallback into fields, letting fields' own
// keys win. Every exit of a coordinate tap -- success or failure -- must
// carry this, or a tap that only reached coordinates because the selector
// path failed loses that context (selector_via/selector_error/next) the
// moment the coordinate tap itself also fails.
func (c CLI) withFallbackFields(fields map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range c.tapFallback {
		out[key] = value
	}
	for key, value := range fields {
		out[key] = value
	}
	return out
}

type GlobalOptions struct {
	Verbose      bool
	Raw          bool
	Help         bool
	Version      bool
	PreferDriver string
	Profile      string
}

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	cli := CLI{Runner: ExecRunner{}, Stdin: os.Stdin, Stdout: stdout, Stderr: stderr, Root: root}
	return cli.Run(ctx, args)
}

func (c CLI) Run(ctx context.Context, args []string) error {
	c.driverSession = &driverSession{}
	opts, rest := parseGlobal(args)
	c.rawOutput = opts.Raw
	// --profile propagates through the environment instead of being threaded
	// through the ~50 LoadConfig call sites. Two reasons: the documented
	// precedence (--profile beats MAV_PROFILE) still holds because the flag
	// overwrites the variable, and the children, flows, matrix children, and
	// the launch recipe's own commands, inherit the profile without anyone
	// having to remember to forward it everywhere.
	if opts.Profile != "" {
		if err := os.Setenv("MAV_PROFILE", opts.Profile); err != nil {
			return err
		}
	}
	// Before the empty-args check: `mav --version` carries no command, and
	// falling through to help would answer a different question than the
	// one asked.
	if opts.Version {
		return c.version()
	}
	if len(rest) == 0 {
		return c.help(opts, "")
	}
	if rest[0] == "help" {
		topic := ""
		if len(rest) > 1 {
			topic = rest[1]
		}
		if len(rest) > 2 {
			topic = strings.Join(rest[1:], " ")
		}
		return c.help(opts, topic)
	}
	if rest[0] == "goto" {
		return c.removedGoto(opts, rest[1:])
	}
	if opts.Help {
		return c.help(opts, strings.Join(rest, " "))
	}
	// `--target` belongs to `mav run` and nothing else reads it. Through
	// v0.19.2 every other command accepted it and ignored it without a
	// word, so `mav ui tree --target udid=...` inspected whatever simulator
	// the config resolved to and reported a clean ok line -- the wrong
	// answer wearing the shape of the right one, which is worse than no
	// answer. Rejected here rather than per command so a command added
	// tomorrow inherits it, and the failure names the spelling that does
	// work everywhere.
	if rest[0] != "run" && rest[0] != "__worker" && hasTargetFlag(rest[1:]) {
		return Fail("flag_unsupported", map[string]string{
			"flag":    "--target",
			"command": rest[0],
			"next":    "--target picks matrix targets and only `mav run` reads it; pin this command with MAV_TARGET_UDID=<udid>, or with simulator_udid in .mav/config.yaml",
		}).Write(c.Stdout)
	}
	// Flow syntax, including retired commands, is checked before VM setup or
	// matrix target preparation. It must be diagnosable without device tools.
	if rest[0] == "run" && len(rest) > 1 && !isSuiteInvocation(rest[1:]) {
		if _, err := LoadFlow(rest[1]); err != nil {
			return Fail("flow_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
		}
	}
	stopLeaseHeartbeat := c.keepRunLeaseAlive(rest[0])
	defer stopLeaseHeartbeat()
	// Attaching happens before dispatch, not inside each command, so the
	// list of commands that work against a VM is exactly the list of
	// commands that work at all. A command added tomorrow inherits it.
	c, detachVM, err := c.withVM(ctx, rest[0])
	if err != nil {
		return Fail("vm_unavailable", vmFailureFields(err)).Write(c.Stdout)
	}
	defer detachVM()
	c.skipTargetResolution = !commandNeedsTarget(rest[0])
	switch rest[0] {
	case "__worker":
		return c.runInternalWorker(ctx, rest[1:])
	case "doctor":
		return c.doctor(ctx, opts)
	case "setup":
		return c.setup(ctx, opts, rest[1:])
	case "version":
		return c.version()
	case "install-skills":
		return c.installSkills(ctx)
	case "sim":
		return c.sim(ctx, opts, rest[1:])
	case "device":
		return c.device(ctx, opts, rest[1:])
	case "open":
		return c.open(ctx, opts, rest[1:])
	case "ui":
		return c.ui(ctx, opts, rest[1:])
	case "jev":
		return c.jev(ctx, opts, rest[1:])
	case "goal":
		return c.goalCommand(ctx, opts, rest[1:])
	case "capture":
		return c.capture(ctx, opts, rest[1:])
	case "app":
		return c.app(ctx, opts, rest[1:])
	case "openURL":
		return c.openURL(ctx, opts, rest[1:])
	case "video":
		return c.videoCommand(ctx, opts, rest[1:])
	case "settings":
		return c.automationCommand(ctx, opts, "settings", rest[1:])
	case "location":
		return c.location(ctx, opts, rest[1:])
	case "clipboard":
		return c.clipboard(ctx, opts, rest[1:])
	case "time":
		return c.timeControl(ctx, opts, rest[1:])
	case "debug":
		return c.debug(ctx, opts, rest[1:])
	case "run":
		return c.runFlow(ctx, opts, rest[1:])
	case "flow":
		return c.flow(ctx, opts, rest[1:])
	case "logs":
		return c.logs(opts, rest[1:])
	case "stop":
		return c.stop(ctx, opts, rest[1:])
	case "crashes":
		return c.crashes(ctx, opts, rest[1:])
	case "network":
		return c.network(ctx, opts, rest[1:])
	case "evidence":
		return c.evidence(opts, rest[1:])
	default:
		return Fail("unknown_command", map[string]string{"command": rest[0]}).Write(c.Stdout)
	}
}

func parseGlobal(args []string) (GlobalOptions, []string) {
	opts := GlobalOptions{}
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "--verbose":
			opts.Verbose = true
		case "--raw":
			opts.Raw = true
		case "--help", "-h":
			opts.Help = true
		case "--version":
			opts.Version = true
		case "--prefer-driver":
			if i+1 < len(args) {
				opts.PreferDriver = args[i+1]
				i++
			} else {
				rest = append(rest, arg)
			}
		case "--profile":
			if i+1 < len(args) {
				opts.Profile = args[i+1]
				i++
			} else {
				rest = append(rest, arg)
			}
		default:
			if strings.HasPrefix(arg, "--prefer-driver=") {
				opts.PreferDriver = strings.TrimPrefix(arg, "--prefer-driver=")
			} else if strings.HasPrefix(arg, "--profile=") {
				opts.Profile = strings.TrimPrefix(arg, "--profile=")
			} else {
				rest = append(rest, arg)
			}
		}
	}
	return opts, rest
}

// preferDriverAuto is the sentinel meaning "you decide, by cost".
const preferDriverAuto = "auto"

// normalizePreferDriver validates --prefer-driver against the driver
// registry instead of a frozen list, so a freshly registered driver is
// selectable without touching the parser. Returns "auto" or the driver's
// id.
func (c CLI) normalizePreferDriver(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return preferDriverAuto, nil
	}
	if value == preferDriverAuto {
		return value, nil
	}
	if c.driverRegistry().Lookup(value) == nil {
		return "", fmt.Errorf("prefer_driver_invalid")
	}
	return value, nil
}

// preferDriverUsage enumerates the actually registered ids, so the error
// does not lie when the driver portfolio changes. Registry.All() already
// comes sorted by ID, so the output is deterministic.
func (c CLI) preferDriverUsage() string {
	ids := []string{preferDriverAuto}
	for _, d := range c.driverRegistry().All() {
		ids = append(ids, d.ID())
	}
	return "--prefer-driver " + strings.Join(ids, "|")
}

// routerPrefer translates the normalized value into the hint Router.Route
// expects: "auto" is the absence of a hint.
func routerPrefer(prefer string) string {
	if prefer == preferDriverAuto {
		return ""
	}
	return prefer
}

func (c CLI) help(opts GlobalOptions, topic string) error {
	help := helpText(topic)
	_, err := fmt.Fprint(c.Stdout, help)
	return err
}

func helpText(topic string) string {
	topic = normalizeHelpTopic(topic)
	switch topic {
	case "settings":
		return "Usage: mav settings [--appearance light|dark] [--text-size SIZE] [--reduce-motion true|false] [--spec JSON|@FILE]\n\nReads settings without options. Xcode 27+ is required for simulator settings.\n"
	case "video":
		return "Usage: mav video record --out PATH [--fps N --quality N --scale N --follow-active-display] | stream --format mjpeg|raw|ffmpeg|bgra|h264\n\nStop foreground capture with Ctrl-C. Streaming stdout contains media only. h264 is native physical-device streaming.\n"
	case "ui key", "ui keySequence", "ui keyCombo", "ui touch", "ui draw", "ui slider", "ui gesture", "ui batch", "ui turn", "ui settings", "ui statusbar", "ui displays", "ui readiness", "ui shutdown":
		return "Usage: mav " + topic + " [--spec JSON|@FILE] [--selected --screen-id N --screen-uuid UUID]\n\nSee docs/axe2.md for portable typed options and YAML flow examples.\n"

	case "", "mav":
		return `mav - Mobile Agent Verifier for iOS apps

Usage:
  mav <command> [flags]
  mav help [command]

Commands:
  doctor      Check required tools.
  setup       Configure the project or install helper tools.
  version     Print the version of this mav.
  install-skills
              Install the MAV agent skill globally for all supported agents.
  sim         List, select, boot, or restyle simulators.
  device      List or select physical iOS devices.
  open        Build, install, launch, and start run logs.
  ui          Inspect and control the current UI.
  capture     Capture the current screen.
  settings    Read or change iOS appearance and accessibility settings.
  video       Record MP4 or stream screen frames.
  app         List or terminate apps.
  openURL     Open a URL on the target.
  location    Set or reset simulated location.
  clipboard   Copy or read target clipboard.
  time        Control app wall-clock time (simulator only).
  debug       Attach and control LLDB (simulator only).
  run         Execute a native MAV YAML flow.
  flow        Lint native MAV YAML flows.
  logs        Read captured run logs.
  stop        Stop a run immediately (normally automatic).
  crashes     List crashes for the configured app.
  evidence    Start/step/stop/report evidence.
  network     Start/stop a HAR network capture (sim only).

Global flags:
  --raw       Emit raw underlying tool output where supported.
  --verbose   Print extra debug details where supported.
  --prefer-driver auto|<driver-id>
              Prefer a registered driver. Use mav doctor to list them.
  --profile NAME
              Select a platform profile from .mav/config.yaml.
  --version   Print the version of this mav.
  --help,-h   Show help.

Config topics:
  target_command
              How mav picks the simulator, and what happens when it can't.
`
	case "target_command":
		return `Routing to a specific simulator, in .mav/config.yaml:

  target_command: simpool lease --device "iPhone 17 Pro" --os 26.3
  target_command_timeout: 3m      # Go duration; default 3m
  target_command_required: true   # default when target_command is set

mav runs target_command from the project root (MAV_ROOT exported) and reads
one UDID off stdout. It is cached per run, so a hot navigation of dozens of
commands runs it once.

Precedence, most to least specific: --target / MAV_TARGET_* env, then
simulator_udid pinned in .mav/config.yaml, then target_command, then
whatever simulator is booted -- that last step only when no target_command
is configured, or target_command_required is false.

A pinned simulator_udid still wins outright and is reported as
target_command_ignored on the ok line, not as a failure.

When target_command is what should answer and cannot, the command FAILS --
mav does not quietly drive whatever simulator happens to be booted:

  target_command_failed           exited non-zero (the pool said no)
  target_command_timeout          no UDID within target_command_timeout
  target_command_empty            exited 0 without printing a UDID
  target_command_timeout_invalid  target_command_timeout is not a duration

All carry fallback=none and exit non-zero. Set target_command_required:
false to opt out and get the old warn-and-fall-back behaviour instead.

mav doctor is the exception: it reports the failure as
target_command_warn and still produces its diagnosis, because it is the
command you run when the target is broken.
`
	case "setup":
		return `Usage:
  mav setup [--non-interactive]
  mav setup --install deps|axe idb baguette simtime lldb-dap cua-driver axcli mitmproxy vm

  deps  AXe 2, baguette and idb: every simulator driver. Each is checked
        against mav's floor after install and upgraded when it is below.

Without --install it configures the project, interactively unless --non-interactive.
With --install it installs tools and configures nothing.

  vm    the tooling a project with vm: true needs to lease a disposable macOS
        machine. Build the image once with scripts/build-mav-vm-image.sh.
`
	case "version":
		return "Usage: mav version\n\nPrints the version of this mav. Same as mav --version.\n"
	case "install-skills":
		return "Usage: mav install-skills\n"

	case "sim":
		return `Usage:
  mav sim list
  mav sim select --device "iPhone 17 Pro Max" --ios 26 [--locale es_ES] [--language es] [--force]
  mav sim select --udid <simulator-udid> [--force]
  mav sim boot
  mav sim appearance light|dark
  mav sim statusbar set [--preset appstore] [--time 9:41] [--battery-state charged] [--battery-level 100] [--cellular-bars 4] [--wifi-bars 3]
  mav sim statusbar clear
  mav sim language set --language fr-FR [--locale fr_FR]
  mav sim language get
  mav sim hinge [closed|open|flat] [--angle DEG] [--duration S]
  mav sim heal [--force]
  mav sim keychain clear
  mav sim media add FILE [FILE...]
  mav sim push --payload FILE [--bundle BUNDLE_ID]
  mav sim memory-warning
`
	case "sim keychain", "sim media", "sim push", "sim memory-warning":
		return simDataUsage
	case "sim hinge":
		return simHingeUsage + "\n"
	case "sim heal":
		return simHealUsage + "\n"
	case "sim list":
		return "Usage: mav sim list\n\nLists available iOS simulators.\n"
	case "sim select":
		return `Usage:
  mav sim select --device "iPhone 17 Pro Max" --ios 26 [--locale es_ES] [--language es] [--force]
  mav sim select --udid <simulator-udid> [--force]

Selects the active simulator in .mav/config.yaml. --force ignores a fresh MAV simulator lock when you know the run is yours.
`
	case "sim boot":
		return "Usage: mav sim boot\n\nBoots the selected simulator.\n"
	case "sim appearance":
		return "Usage: mav sim appearance light|dark\n\nSets the simulator-wide light/dark user interface style, for App Store screenshots in both appearances. Physical devices return appearance_unsupported_on_device.\n"
	case "sim language":
		return simLanguageUsage
	case "sim statusbar":
		return `Usage:
  mav sim statusbar set [--preset appstore] [--time 9:41] [--battery-state charging|charged|discharging] [--battery-level 0-100]
                        [--cellular-mode notSupported|searching|failed|active] [--cellular-bars 0-4]
                        [--wifi-mode searching|failed|active] [--wifi-bars 0-3]
                        [--data-network hide|wifi|3g|4g|lte|lte-a|lte+|5g|5g+|5g-uwb|5g-uc] [--operator-name NAME]
  mav sim statusbar clear

Overrides the simulator status bar so App Store screenshots show a clean one instead of the real clock. --preset appstore is 9:41, full battery, full signal; any explicit flag overrides the preset. Physical devices return status_bar_unsupported_on_device.
`
	case "device":
		return `Usage:
  mav device list
  mav device select --udid <device-udid>
  mav device select --name <device-name>
`
	case "device list":
		return "Usage: mav device list\n\nLists connected physical iOS devices.\n"
	case "device select":
		return `Usage:
  mav device select --udid <device-udid>
  mav device select --name <device-name>

Selects a physical iOS device and switches target_kind to device.
`
	case "open":
		return `Usage:
  mav open [--device NAME] [--ios VERSION] [--udid UDID] [--locale LOCALE] [--language LANG] [--clear-state] [--fixture NAME] [--permissions SPEC] [--time-control] [--skip-build] [--no-relaunch] [--force]

--permissions grants app permissions after install and before launch, so the app never shows their prompts. SPEC is all, or service=value pairs separated by commas: notifications=allow,location=always,photos=allow,camera=allow. Services: calendar, camera, contacts, location, media-library, microphone, motion, notifications, photos, reminders, siri. Values: allow, deny, unset; location also always|inuse, contacts limited, photos add. notifications and camera go through idb (allow|unset only: idb revoke brings the prompt back, nothing stores a refusal); the rest through simctl privacy. Simulator only.

--skip-build reuses the app the launch recipe's build step already produced. app_path, install and launch still run; only the build is skipped. If no built app is there, it fails with build_skipped_app_missing instead of your build system's own error.
--no-relaunch reuses the app already running on the selected target. It starts or reuses a MAV run without executing the launch recipe.
--force ignores a fresh MAV simulator lock when you know the run is yours.
`
	case "ui":
		return `Usage:
  mav ui tree [--prefer-driver auto|axe] [--include-system]
  mav ui find "<what you want to tap>" [--include-system]
  mav ui web
  mav ui orientation portrait|landscape-left|landscape-right|portrait-upside-down
  mav ui tap --id ID [--verify] [--prefer-driver auto|<driver-id>]
  mav ui tap --x X --y Y
  mav ui tap --text TEXT [--prefer-driver auto|axe]
  mav ui tap --value VALUE
  mav ui type TEXT [--delay-per-char 100ms] [--prefer-driver auto|axe]
  mav ui erase [--id ID | --text TEXT | --value VALUE | --find "..." | --focused true]
  mav ui hideKeyboard
  mav ui swipe [--direction up|down|left|right]
  mav ui longPress (--x X --y Y | --id ID | --find "...") [--duration 800ms]
  mav ui pinch --x X --y Y --scale SCALE [--pan-x DX] [--pan-y DY] [--distance D] [--angle DEG] [--duration 800ms]
  mav ui rotate --x X --y Y --degrees DEG [--distance D] [--duration 800ms]
  mav ui twoFingerPan --x X --y Y --pan-x DX --pan-y DY [--distance D] [--angle DEG] [--duration 800ms]
  mav ui actions --file actions.json
  mav ui wait --id ID [--timeout 5s]
  mav ui wait --text TEXT [--timeout 5s]
  mav ui wait --value VALUE [--timeout 5s]
  mav ui scrollUntil --id ID [--direction up] [--max-swipes 5]
`
	case "goal":
		return goalHelp
	case "goto":
		return "goto was removed in MAV 0.35.0. Use mav goal with --mode navigation; replace --arrived-when with --succeeded-when.\n\n" + goalHelp
	case "capture":
		return "Usage: mav capture [--name NAME] [--run RUN_ID]\n"
	case "ui tree":
		return "Usage: mav ui tree [--prefer-driver auto|axe] [--include-system] [--agent] [--with-frame] [--point X,Y]\n\nPrints compact screen metadata followed by one line per node with id, label, role, value, enabled, subrole, title, pid, focused, and frame when available. --include-system asks the system/SpringBoard tree via baguette when a system service, permission prompt, or cross-app view is in front. Simulator only. Without it the tree stays app-only, but you rarely need it to act: on a simulator, ui tap --text/--id, ui wait and the flow tap, wait, when: visible and whileNotVisible fall back to the system tree when the app has no match (alerts such as a sign-in prompt, the keyboard tip), and say source=system when they used it.\n\n--agent emits a ranked 40-element view that puts focused + actionable elements first and drops frame to save tokens. Combine with --with-frame to keep coordinates.\n\n--point X,Y prints only the element under that point. It reaches into web pages and sign-in sheets, which the full tree shows only as a host view; mav ui web lists their controls.\n"
	case "ui web":
		return webHelp
	case "ui find":
		return `Usage: mav ui find "<what you want to tap>" [--include-system]

Resolves one element on the current screen from a description in your own words. Replaces ` + "`mav ui tree | grep`" + `, not your judgement.

It reads the same elements ` + "`mav ui tree`" + ` prints, without ` + "`--agent`" + `'s 40-element ranking.

Prints an ok line then a single JSON document. resolved_by is the first field and says what to do next:
  literal  the goal is that element's own text. No model, no key, no network needed.
  model    jev chose it and every veto let it through.
  none     find is not answering with an element. reason says whether it could not ask
           (no_key, no_network, ci_refused) or asked and is not sure (abstained,
           veto_destructive, veto_not_a_candidate). Fall back to ` + "`mav ui tree`" + `.

find never returns an element it is unsure of, and never returns one that destroys
something unless your own words asked for that. The exit code is 0 whenever find could
answer at all, resolved_by=none included; it carries no answers.

The key comes from MAV_JEV_API_KEY, then the system keychain (service mav-jev), then
~/.config/bitomule/mav/config.json. Set one with ` + "`mav jev set-key < key.txt`" + `.
Refuses to consult a model when CI is set.
`
	case "ui tap":
		return `Usage:
  mav ui tap --id ID [--verify] [--prefer-driver auto|<driver-id>]
  mav ui tap --x X --y Y
  mav ui tap --text TEXT [--prefer-driver auto|axe]
  mav ui tap --value VALUE

Prefer accessibility ids. Use coordinates only when the tree is insufficient and a screenshot makes the target unambiguous.

--text also reaches the controls of web content the tree cannot see (web views, Safari, sign-in sheets) when the tree has no match; see mav help ui web.

On a simulator, --text and --id fall back to system UI (alerts and prompts drawn outside the app, such as a sign-in prompt or the keyboard tip) when neither the app tree nor web content has a match: the element is read from the system tree (the one mav ui tree --include-system prints) and tapped at its centre. The ok line says source=system. A match in the app always wins; an exact label wins over other text, and a button over static text.
`
	case "ui type":
		return "Usage: mav ui type TEXT [--delay-per-char 100ms] | --stdin | --file PATH [--prefer-driver auto|axe]\n"
	case "ui erase":
		return "Usage: mav ui erase [--id ID | --text TEXT | --value VALUE | --find \"...\" | --focused true]\n\nUses AXe 2 on simulators and physical devices and verifies the field emptied by reading the tree.\n"
	case "ui hideKeyboard":
		return "Usage: mav ui hideKeyboard\n\nSimulator-backed through baguette. Physical devices return hide_keyboard_unsupported_on_device.\n"
	case "ui swipe":
		return "Usage: mav ui swipe [--direction up|down|left|right] [--start-x X --start-y Y --end-x X --end-y Y]\n"
	case "ui pinch":
		return "Usage: mav ui pinch --x X --y Y --scale SCALE [--pan-x DX] [--pan-y DY] [--distance D] [--angle DEG] [--duration 800ms]\n"
	case "ui rotate":
		return "Usage: mav ui rotate --x X --y Y --degrees DEG [--distance D] [--duration 800ms]\n"
	case "ui twoFingerPan":
		return "Usage: mav ui twoFingerPan --x X --y Y --pan-x DX --pan-y DY [--distance D] [--angle DEG] [--duration 800ms]\n"
	case "ui longPress":
		return "Usage: " + longPressUsage + "\n"
	case "ui actions":
		return "Usage: mav ui actions --file actions.json\n"
	case "ui wait":
		return `Usage:
  mav ui wait --id ID [--timeout 5s]
  mav ui wait --text TEXT [--timeout 5s]
  mav ui wait --value VALUE [--timeout 5s]

On a simulator a target the app tree does not have is also looked for in system UI (alerts and prompts drawn outside the app); the ok line then says source=system.
`
	case "ui scrollUntil":
		return "Usage: mav ui scrollUntil --id ID [--direction up] [--max-swipes 5]\n"
	case "run":
		return "Usage:\n  mav run flow.yaml [--param name=value]\n  mav run flows/ [more.yaml ...] [--include-tags a,b] [--exclude-tags c] [--continue-on-failure] [--junit report.xml]\n  mav run flow.yaml --run RUN_ID\n  mav run flow.yaml --skip-build\n  mav run flow.yaml --record-mocks[=all|missing|none]\n  mav run flow.yaml --target UDID --target \"Exact Name\" [--jobs N]\n\n--skip-build applies to every open step in the flow: the launch recipe's build is skipped, app_path/install/launch still run. Build once, then run the whole matrix (one invocation per language) without rebuilding.\n\n--record-mocks overrides every network.mock step in the flow or suite (default: all when bare; missing records only where the HAR does not exist; none forces replay). Also configurable via MAV_RECORD_MOCKS=all|missing|none.\n"
	case "time":
		return "Usage:\n  mav time freeze --at 2032-01-15T10:00:00Z\n  mav time travel --by +8d\n  mav time scale --factor 60\n  mav time status\n  mav time reset\n"
	case "debug":
		return "Usage:\n  mav debug attach [--breakpoint File.swift:42]\n  mav debug wait [--timeout 10s]\n  mav debug state [--stack --locals --threads] [--raw]\n  mav debug break add File.swift:42\n  mav debug eval 'po store'\n  mav debug pause\n  mav debug step in|over|out|continue\n  mav debug detach [--kill]\n"
	case "flow":
		return "Usage:\n  mav flow lint flow.yaml [--raw]\n"
	case "flow lint":
		return "Usage: mav flow lint flow.yaml [--raw]\n\nParses and validates a native MAV YAML flow without running it.\n"
	case "logs":
		return "Usage: mav logs [--run RUN_ID] [--key KEY] [--contains TEXT] [--level LEVEL] [--raw]\n"
	case "stop":
		return "Usage: mav stop [--run RUN_ID]\n"
	case "crashes":
		return "Usage: mav crashes [--raw]\n"
	case "evidence":
		return `Usage:
  mav evidence start [--run RUN_ID]
  mav evidence start --network [--port PORT] [--run RUN_ID]
  mav evidence step --name NAME [--note NOTE] [--run RUN_ID]
  mav evidence stop [--note NOTE] [--no-capture] [--run RUN_ID]
  mav evidence report [--run RUN_ID]
`
	case "evidence start":
		return "Usage: mav evidence start [--network] [--port PORT] [--run RUN_ID]\n"
	case "evidence step":
		return "Usage: mav evidence step --name NAME [--note NOTE] [--run RUN_ID]\n"
	case "evidence stop":
		return "Usage: mav evidence stop [--note NOTE] [--no-capture] [--run RUN_ID]\n"
	case "evidence report":
		return "Usage: mav evidence report [--run RUN_ID]\n\nWrites the verified evidence manifest for the run.\n"
	case "network":
		return `Usage:
  mav network start [--har PATH] [--port PORT] [--run RUN_ID]
  mav network stop  [--run RUN_ID]
  mav network status [--har PATH] [--run RUN_ID] [--raw]

Starts a HAR network capture via mitmproxy on the current simulator.
The HAR file lands at <runDir>/network.har by default. The PID of the
mitmdump process is recorded in processes.jsonl so other commands
(mav stop, the evidence report) can find it.

Simulator only. On physical devices, point the device at an externally-
running proxy manually; mav does not bundle that flow.
`
	case "network start":
		return "Usage: mav network start [--har PATH] [--port PORT] [--run RUN_ID]\n\nStarts a simulator HAR capture through mitmproxy.\n"
	case "network mock":
		return "Usage: mav network mock --file FILE [--record[=true|false|missing]] | --record FILE | --replay FILE [--unmatched N] [--strict] [--match-body] [--ignore-params a,b] [--hosts a,b] [--ignore-hosts a,b] [--run RUN_ID]\n\nRecords the simulator app's traffic against its real backend into a HAR file,\nor answers it from one with no backend: an unrecorded request gets N (404)\nwithout going to the network. Stop it with mav network stop.\n"
	case "network stop":
		return "Usage: mav network stop [--run RUN_ID]\n\nStops the current HAR capture or network mock and summarizes it.\n"
	case "network status":
		return "Usage: mav network status [--har PATH] [--run RUN_ID] [--raw]\n"
	default:
		return "Unknown help topic. Run: mav help\n"
	}
}

func normalizeHelpTopic(topic string) string {
	topic = strings.Join(strings.Fields(topic), " ")
	aliases := map[string]string{
		"tree":         "ui tree",
		"tap":          "ui tap",
		"type":         "ui type",
		"erase":        "ui erase",
		"hideKeyboard": "ui hideKeyboard",
		"swipe":        "ui swipe",
		"longPress":    "ui longPress",
		"pinch":        "ui pinch",
		"rotate":       "ui rotate",
		"twoFingerPan": "ui twoFingerPan",
		"wait":         "ui wait",
		"scrollUntil":  "ui scrollUntil",
		"actions":      "ui actions",
		"screenshot":   "capture",
		"target":       "target_command",
	}
	if alias, ok := aliases[topic]; ok {
		return alias
	}
	return topic
}

func (c CLI) doctor(ctx context.Context, opts GlobalOptions) error {
	_ = opts
	// The config error is kept, not discarded. doctor still produces the
	// whole diagnosis on a config it could not load -- that is what it is
	// for -- but it stops calling it `ok`. Discarding the error here was
	// how a config with an unrecognised key produced `ok cmd=doctor ...
	// launch_recipe=missing` and no udid: every field said the project was
	// unconfigured, the status line said everything was fine, and the one
	// line that explained the contradiction had been thrown away. See
	// doctorConfigFail below for how it comes out.
	cfg, cfgErr := LoadConfig(c.Root)
	if cfg.Root == "" {
		cfg = DefaultConfig(c.Root)
	}
	c.resolveConfigTools(&cfg)
	// doctor reports a broken target_command instead of refusing to run on
	// one. It is the command you reach for BECAUSE the target is broken, so
	// failing here would withhold the driver matrix, the tool list and the
	// profile state at exactly the moment they are wanted -- and would take
	// the full target_command timeout to say less than nothing. Every
	// command that actually dispatches against the simulator still fails.
	targetWarn := ""
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		targetWarn = targetCommandWarnText(err)
	}
	caps := c.resolveCapabilities(ctx, cfg)
	// doctor is the one command whose whole job is diagnosis, so it pays for
	// the idb probe that every other command used to pay for and almost never
	// read. 116ms here is the point of running doctor; 116ms on a tap was not.
	if caps.Tools["idb"] {
		caps.IDBIssue, caps.IDBNext = c.ResolveIDBIssue(ctx)
	}
	tools := caps.Tools
	fields := caps.fields()
	c.addSimDataDoctorFields(ctx, cfg, fields)
	if len(cfg.DeprecatedKeys) > 0 {
		fields["config_deprecated"] = strings.Join(cfg.DeprecatedKeys, ",")
		fields["config_deprecated_next"] = "remove it from .mav/config.yaml, or rerun mav setup to rewrite the file without it"
	}
	if tools["axe"] {
		if issue, next := c.ResolveAXeIssue(ctx); issue != "" {
			if targetKind(cfg) != drivers.KindMac {
				fields["accessibility"] = "broken"
				fields["semantic_actions"] = "broken"
			}
			fields["axe_issue"] = issue
			fields["axe_next"] = next
		}
	}
	// Which target this diagnosis is ABOUT, resolved through the same
	// profile overlay every other command sees. Without it, a doctor run
	// with --profile mac reads exactly like one about the simulator.
	fields["target_kind"] = targetKindLabel(targetKind(cfg))
	if targetWarn != "" {
		fields["target_command_warn"] = targetWarn
	}
	if cfg.ActiveProfile != "" {
		fields["profile"] = cfg.ActiveProfile
	}
	commands := effectiveLaunchCommands(cfg)
	if hasLaunchCommands(commands) {
		fields["launch_recipe"] = "ok"
		if cfg.Launch.Mode != "" {
			fields["launch_mode"] = cfg.Launch.Mode
		}
	} else {
		fields["launch_recipe"] = "missing"
		fields["launch_next"] = "mav setup, or add launch.commands build/app_path/install/launch to .mav/config.yaml"
	}
	// An empty launch command is only a hole when no driver can take over.
	// On macOS with a bundle id it is the CORRECT recipe: mav launches the
	// bundle's binary itself because `open` does not propagate environment,
	// and doctor flagging that as incomplete taught people to add a launch
	// command that breaks env injection.
	if hasLaunchCommands(commands) && strings.TrimSpace(commands.Launch) == "" && !shouldUseDriverLaunch(cfg, commands) {
		fields["launch_recipe"] = "incomplete"
		fields["launch_missing"] = "launch"
		fields["launch_next"] = "add launch.commands.launch to .mav/config.yaml"
	}
	missing := []string{}
	if targetKind(cfg) == drivers.KindMac {
		if !tools["cua-driver"] {
			missing = append(missing, "cua-driver")
		}
	} else {
		for _, tool := range []string{"axe"} {
			if !tools[tool] {
				missing = append(missing, tool)
			}
		}
	}
	if len(missing) > 0 {
		fields["next"] = "mav setup --install " + strings.Join(missing, " ")
	}
	fields["mav_version"] = Version
	if targetKind(cfg) == drivers.KindMac {
		addDoctorMatrixFields(fields, caps)
	} else {
		c.routedDoctorMatrix(ctx, cfg, fields)
	}
	if targetKind(cfg) != drivers.KindMac {
		if broken := c.reportUnhealthyDrivers(ctx, cfg, caps, fields); len(broken) > 0 {
			missing = append(missing, broken...)
			fields["next"] = "mav setup --install " + strings.Join(missing, " ")
		}
	}
	c.vmDoctorFields(ctx, cfg, fields)
	if targetKind(cfg) == drivers.KindSim && cfg.SimulatorUDID != "" {
		if lock, locked := simulatorLockedByOther(cfg.SimulatorUDID, c.Root); locked {
			fields["sim_contention"] = "locked"
			fields["sim_lock_run"] = lock.RunID
			fields["sim_lock_project"] = lock.Project
			fields["sim_lock_next"] = "select a different simulator with mav sim select, or pass --force if you own this run"
		}
	}
	if tools["xcrun"] {
		if sims, err := ListSimulators(c.Runner); err == nil {
			booted, owned := 0, 0
			for _, sim := range sims {
				if sim.State != "Booted" {
					continue
				}
				booted++
				if simulatorOwner(sim) != "" {
					owned++
				}
			}
			if booted > 1 {
				fields["booted_sims"] = strconv.Itoa(booted)
				fields["owned_booted_sims"] = strconv.Itoa(owned)
			}
		}
	}
	// A config that is absent is not a config that is broken. `mav doctor`
	// before `mav setup` is the documented first command in a fresh
	// checkout -- it is how you find out which tools you are missing -- so
	// no file at all stays a clean `ok`. A file that exists and could not
	// be understood is the opposite situation and gets a `fail`.
	if cfgErr != nil && !configMissing(cfgErr) {
		return c.doctorConfigFail(cfgErr, fields)
	}
	return c.OK("doctor", fields).Write(c.Stdout)
}

// doctorConfigFail emits the full diagnosis under a `fail` status carrying
// the load error's own code.
//
// The two halves are both deliberate. doctor keeps printing the driver
// matrix, the tool list and the rest even though the config is unreadable:
// it is the command you reach for BECAUSE something is broken, and
// withholding the diagnosis at that moment is the opposite of its job. But
// it cannot call the result `ok` -- with an unloadable config every other
// field describes a project mav does not actually know, and the pairing of
// `ok` with `launch_recipe=missing` is precisely the contradiction that let
// a misspelt key survive a release. Its caller keeps a missing config file
// out of here entirely, so `mav doctor` in a directory that was never set
// up reads exactly as it always did.
func (c CLI) doctorConfigFail(err error, fields map[string]string) error {
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		fields["config_error"] = err.Error()
		return Fail("config_invalid", fields).Write(c.Stdout)
	}
	merged := map[string]string{}
	for key, value := range fields {
		merged[key] = value
	}
	// The config's own fields win: `next` from a load error says how to fix
	// the file, and that is the next step, not the tool install doctor
	// would otherwise suggest.
	for key, value := range cfgErr.Fields {
		merged[key] = value
	}
	return Fail(cfgErr.Code, merged).Write(c.Stdout)
}

func addDoctorMatrixFields(fields map[string]string, caps Capabilities) {
	if caps.Kind == drivers.KindMac {
		// The sim_*/device_* rows describe iOS targets; printing them about
		// a mac would claim simulator coverage the mac driver never gives.
		// Tree and semantic tap are gated separately: axcli taps but has no
		// tree, and naming it as tree driver would be the same class of lie.
		if caps.Accessibility {
			fields["mac_tree_driver"] = caps.AccessibilityDriver
		}
		if caps.SemanticActions {
			fields["mac_semantic_tap_driver"] = caps.AccessibilityDriver
		}
		if caps.CoordinateTapDriver != "" {
			fields["mac_coord_tap_driver"] = caps.CoordinateTapDriver
		}
		return
	}
	if caps.AccessibilityDriver != "" {
		fields["sim_tree_driver"] = caps.AccessibilityDriver
		fields["device_tree_driver"] = caps.AccessibilityDriver
	}
	if caps.SemanticActions {
		fields["sim_semantic_tap_driver"] = caps.AccessibilityDriver
		fields["device_semantic_tap_driver"] = caps.AccessibilityDriver
	}
	if caps.CoordinateTapDriver != "" {
		fields["sim_coord_tap_driver"] = caps.CoordinateTapDriver
		fields["device_coord_tap_driver"] = caps.CoordinateTapDriver
	}
	if caps.MultitouchDriver != "" {
		fields["sim_multitouch_driver"] = caps.MultitouchDriver
		fields["device_multitouch"] = "unsupported"
	}
	if caps.NetworkCaptureDriver != "" {
		fields["sim_network_driver"] = caps.NetworkCaptureDriver
		fields["device_network"] = "manual_proxy"
	}
}

func (c CLI) setup(ctx context.Context, opts GlobalOptions, args []string) error {
	install := flagValue(args, "--install")
	if install == "" {
		return c.setupProject(opts, args)
	}
	var tools []string
	for _, tool := range strings.Fields(install) {
		if tool == "deps" {
			tools = append(tools, setupCoreDeps...)
			continue
		}
		tools = append(tools, tool)
	}
	if len(tools) == 0 {
		return Fail("setup_install_missing", nil).Write(c.Stdout)
	}
	extra := map[string]string{}
	var upgraded []string
	commands := map[string][]string{
		"axe":       {"brew", "install", "cameroncooke/axe/axe"},
		"baguette":  {"brew", "install", "tddworks/tap/baguette"},
		"mitmproxy": {"brew", "install", "mitmproxy"},
		"simtime":   {"brew", "install", "mobai-app/tap/simtime"},
		// macOS drivers. cua-driver installs with its own script, which is
		// what puts /Applications/CuaDriver.app in place, and that app is
		// the one holding the permissions, so dropping a bare binary on the
		// PATH is not enough. axcli publishes no upstream formula, so it
		// goes through mav's tap as a mirror formula: it points at the
		// original author's release, not a fork.
		"cua-driver": {"sh", "-c", "curl -fsSL https://cua.ai/driver/install.sh | bash"},
		"axcli":      {"brew", "install", "bitomule/tap/axcli"},
	}
	for _, tool := range tools {
		if tool == "simtime" {
			if _, lookErr := c.Runner.LookPath("simtime"); lookErr != nil {
				cmd := commands[tool]
				if opts.Verbose {
					fmt.Fprintln(c.Stderr, strings.Join(cmd, " "))
				}
				result := c.Runner.Run(ctx, cmd[0], cmd[1:]...)
				if result.Err != nil {
					return Fail("setup_failed", map[string]string{"tool": tool, "stderr": firstLine(result.Stderr)}).Write(c.Stdout)
				}
			}
			if err := c.verifySimtime(ctx); err != nil {
				return Fail("setup_failed", map[string]string{
					"tool": "simtime", "stderr": err.Error(),
					"next": "brew reinstall mobai-app/tap/simtime",
				}).Write(c.Stdout)
			}
			continue
		}
		if tool == "lldb" || tool == "lldb-dap" {
			ok, err := c.setupLLDBDAP(ctx)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			continue
		}
		if tool == "idb" {
			ok, err := c.setupIDB(ctx, opts)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			if ok, lifted, err := c.ensureSetupFloor(ctx, opts, tool); err != nil || !ok {
				return err
			} else if lifted {
				upgraded = append(upgraded, tool)
			}
			continue
		}
		if tool == "vm" {
			fields, err := c.setupVM(ctx)
			if err != nil {
				return err
			}
			for key, value := range fields {
				extra[key] = value
			}
			continue
		}
		cmd, ok := commands[tool]
		if !ok {
			return Fail("setup_unknown_tool", map[string]string{"tool": tool}).Write(c.Stdout)
		}
		c.trustBrewTap(ctx, opts, cmd)
		if opts.Verbose {
			fmt.Fprintln(c.Stderr, strings.Join(cmd, " "))
		}
		result := c.Runner.Run(ctx, cmd[0], cmd[1:]...)
		if result.Err != nil {
			return Fail("setup_failed", map[string]string{"tool": tool, "stderr": firstLine(result.Stderr)}).Write(c.Stdout)
		}
		if ok, lifted, err := c.ensureSetupFloor(ctx, opts, tool); err != nil || !ok {
			return err
		} else if lifted {
			upgraded = append(upgraded, tool)
		}
	}
	fields := map[string]string{"installed": strings.Join(tools, ",")}
	if len(upgraded) > 0 {
		fields["upgraded"] = strings.Join(upgraded, ",")
	}
	for key, value := range extra {
		fields[key] = value
	}
	return c.OK("setup", fields).Write(c.Stdout)
}

func (c CLI) verifySimtime(ctx context.Context) error {
	binary, err := c.Runner.LookPath("simtime")
	if err != nil {
		return fmt.Errorf("simtime binary is not on PATH")
	}
	probe := c.Runner.Run(ctx, binary, "--help")
	if probe.Err != nil {
		return fmt.Errorf("simtime --help failed: %s", firstLine(probe.Stderr))
	}
	resolved, err := filepath.EvalSymlinks(binary)
	if err != nil {
		return fmt.Errorf("resolve simtime binary: %w", err)
	}
	dylib := filepath.Join(filepath.Dir(filepath.Dir(resolved)), "libexec", "libsimtime.dylib")
	if info, statErr := os.Stat(dylib); statErr != nil || info.IsDir() {
		return fmt.Errorf("libsimtime.dylib is missing at %s", dylib)
	}
	return nil
}

func (c CLI) setupLLDBDAP(ctx context.Context) (bool, error) {
	result := c.Runner.Run(ctx, "xcrun", "--find", "lldb-dap")
	if result.Err != nil || strings.TrimSpace(result.Stdout) == "" {
		return false, Fail("setup_failed", map[string]string{
			"tool":   "lldb-dap",
			"stderr": firstNonEmpty(firstLine(result.Stderr), "lldb-dap is not bundled with the selected Xcode"),
			"next":   "install/select a full Xcode with xcode-select, then rerun mav setup --install lldb-dap",
		}).Write(c.Stdout)
	}
	probe := c.Runner.Run(ctx, "xcrun", "lldb-dap", "--help")
	if probe.Err != nil {
		return false, Fail("setup_failed", map[string]string{
			"tool": "lldb-dap", "stderr": firstLine(probe.Stderr),
			"next": "select a healthy Xcode with sudo xcode-select -s /Applications/Xcode.app",
		}).Write(c.Stdout)
	}
	return true, nil
}

// trustBrewTap lets Homebrew 7 load a formula from a third-party tap, which it
// refuses until the tap is trusted ("Refusing to load formula ... from
// untrusted tap"). Asking mav to install the tool is the consent. An older
// brew without `trust` fails here harmlessly and loads the tap as it always
// did. `brew install` itself upgrades a formula that is installed but
// outdated, which is how a rerun lifts an old install over mav's floors.
func (c CLI) trustBrewTap(ctx context.Context, opts GlobalOptions, cmd []string) {
	if len(cmd) < 3 || cmd[0] != "brew" || cmd[1] != "install" {
		return
	}
	parts := strings.Split(cmd[2], "/")
	if len(parts) != 3 {
		return
	}
	trust := []string{"brew", "trust", "--tap", parts[0] + "/" + parts[1]}
	if opts.Verbose {
		fmt.Fprintln(c.Stderr, strings.Join(trust, " "))
	}
	c.Runner.Run(ctx, trust[0], trust[1:]...)
}

func (c CLI) setupIDB(ctx context.Context, opts GlobalOptions) (bool, error) {
	if ok, err := c.requireIDBClientInstaller(); !ok {
		return false, err
	}
	if _, err := c.Runner.LookPath("pipx"); err == nil {
		python := ""
		if _, err := c.Runner.LookPath("python3.12"); err == nil {
			python = "python3.12"
		} else if _, err := c.Runner.LookPath("python3.13"); err == nil {
			python = "python3.13"
		}
		if python == "" {
			return false, Fail("setup_failed", map[string]string{"tool": "idb", "stderr": "supported Python missing", "next": "install Python 3.12, then rerun mav setup --install idb"}).Write(c.Stdout)
		}
		// --force reinstalls the latest fb-idb over an old one; a plain install
		// of an installed package is a no-op, which left 1.1.7 clients talking
		// to a 1.6.4 companion.
		cmd := []string{"pipx", "install", "--force", "--python", python, "fb-idb"}
		if opts.Verbose {
			fmt.Fprintln(c.Stderr, strings.Join(cmd, " "))
		}
		result := c.Runner.Run(ctx, cmd[0], cmd[1:]...)
		if result.Err != nil {
			return false, Fail("setup_failed", map[string]string{"tool": "idb", "stderr": firstLine(result.Stderr), "next": "pipx install --python python3.12 fb-idb"}).Write(c.Stdout)
		}
	}
	// Fully qualified: idb-companion lives in facebook/fb, not homebrew-core,
	// so the bare name only ever worked where that tap was already added.
	cmd := []string{"brew", "install", "facebook/fb/idb-companion"}
	c.trustBrewTap(ctx, opts, cmd)
	if opts.Verbose {
		fmt.Fprintln(c.Stderr, strings.Join(cmd, " "))
	}
	result := c.Runner.Run(ctx, cmd[0], cmd[1:]...)
	if result.Err != nil {
		return false, Fail("setup_failed", map[string]string{"tool": "idb", "stderr": firstLine(result.Stderr), "next": "install pipx and Python 3.12, then rerun mav setup --install idb"}).Write(c.Stdout)
	}
	return true, nil
}

// version answers in the same shape as every other command rather than
// printing a bare string: mav's output contract is `ok cmd=... k=v`, and an
// agent that parses every other response should not need a special case for
// this one.
func (c CLI) version() error {
	return OK("version", map[string]string{"version": Version}).Write(c.Stdout)
}

func (c CLI) installSkills(ctx context.Context) error {
	if _, err := c.Runner.LookPath("npx"); err != nil {
		return Fail("install_skills_unavailable", map[string]string{
			"tool": "npx",
			"next": "install Node.js/npm so npx is available, then rerun mav install-skills",
		}).Write(c.Stdout)
	}
	args := []string{"skills", "add", "bitomule/mav", "--skill", "mav", "--global", "--yes"}
	result := c.Runner.Run(ctx, "npx", args...)
	if result.Err != nil {
		fields := map[string]string{
			"code": strconv.Itoa(result.Code),
			"next": "rerun npx skills add bitomule/mav --skill mav --global --yes",
		}
		if stderr := firstLine(result.Stderr); stderr != "" {
			fields["stderr"] = stderr
		}
		if stdout := firstLine(result.Stdout); stdout != "" {
			fields["stdout"] = stdout
		}
		return Fail("install_skills_failed", fields).Write(c.Stdout)
	}
	return c.OK("install-skills", map[string]string{"skill": "mav", "scope": "global"}).Write(c.Stdout)
}

func (c CLI) setupProject(opts GlobalOptions, args []string) error {
	cfg, err := SetupConfig(c.Root, c.Runner)
	// No overlay: this branch ends in SaveConfig, and saving a config with a
	// profile applied would flatten the profile onto the base.
	if existing, loadErr := LoadConfigRaw(c.Root); loadErr == nil {
		cfg = mergeSetupConfig(existing, cfg)
	}
	interactive := !hasFlag(args, "--non-interactive")
	if interactive {
		prompted, promptErr := c.promptSetupConfig(cfg)
		if promptErr != nil {
			return Fail("setup_interrupted", map[string]string{"error": promptErr.Error()}).Write(c.Stdout)
		}
		cfg = prompted
	}
	if saveErr := SaveConfig(c.Root, cfg); saveErr != nil {
		return saveErr
	}
	fields := map[string]string{
		"config": filepath.Join(c.Root, ConfigFile),
		"target": cfg.AppTarget,
		"bundle": cfg.BundleID,
	}
	if hasLaunchCommands(cfg.Launch.Commands) {
		fields["launch_recipe"] = "ok"
		if cfg.Launch.Mode != "" {
			fields["launch_mode"] = cfg.Launch.Mode
		}
	} else {
		fields["launch_recipe"] = "missing"
	}
	if err != nil {
		fields["warning"] = err.Error()
	}
	if interactive {
		fields["interactive"] = "true"
	}
	if _, baguetteErr := c.Runner.LookPath("baguette"); baguetteErr != nil {
		fields["multitouch"] = "missing"
		fields["multitouch_next"] = "mav setup --install baguette"
	}
	return c.OK("setup", fields).Write(c.Stdout)
}

func (c CLI) promptSetupConfig(cfg Config) (Config, error) {
	reader := bufio.NewReader(c.setupInput())
	prompts := c.setupPromptWriter()
	fmt.Fprintln(prompts, "MAV setup interactive. Press Enter to accept the detected/current value, type a custom value, or type '-' to clear an optional value.")
	var err error
	if cfg.ProjectName, err = c.promptString(prompts, reader, "project_name", cfg.ProjectName); err != nil {
		return cfg, err
	}
	if cfg.AppTarget, err = c.promptString(prompts, reader, "app_target", cfg.AppTarget); err != nil {
		return cfg, err
	}
	if cfg.DeviceTarget, err = c.promptString(prompts, reader, "device_target", cfg.DeviceTarget); err != nil {
		return cfg, err
	}
	if cfg.BundleID, err = c.promptString(prompts, reader, "bundle_id", cfg.BundleID); err != nil {
		return cfg, err
	}
	if cfg.ProcessName, err = c.promptString(prompts, reader, "process_name", cfg.ProcessName); err != nil {
		return cfg, err
	}
	if cfg.SimulatorUDID, err = c.promptString(prompts, reader, "simulator_udid", cfg.SimulatorUDID); err != nil {
		return cfg, err
	}
	if cfg.Locale, err = c.promptString(prompts, reader, "locale", cfg.Locale); err != nil {
		return cfg, err
	}
	if cfg.Language, err = c.promptString(prompts, reader, "language", cfg.Language); err != nil {
		return cfg, err
	}
	if cfg.LogSubsystem, err = c.promptString(prompts, reader, "log_subsystem", cfg.LogSubsystem); err != nil {
		return cfg, err
	}
	if cfg.LogCategory, err = c.promptString(prompts, reader, "log_category", cfg.LogCategory); err != nil {
		return cfg, err
	}
	cfg.AllowShell, err = c.promptBool(prompts, reader, "allow_shell", cfg.AllowShell)
	if err != nil {
		return cfg, err
	}
	// Only for a macOS project, because that is the only place `vm` means
	// anything: a simulator is reached from this machine and a phone is
	// plugged into it. Asking everyone would be offering a setting that
	// LoadConfig then rejects.
	if targetKind(cfg) == drivers.KindMac {
		cfg.VM, err = c.promptBool(prompts, reader, "vm", cfg.VM)
		if err != nil {
			return cfg, err
		}
	}
	if cfg.Launch.Mode, err = c.promptString(prompts, reader, "launch.mode", cfg.Launch.Mode); err != nil {
		return cfg, err
	}
	if cfg.Launch.Commands.Healthcheck, err = c.promptString(prompts, reader, "launch.commands.healthcheck", cfg.Launch.Commands.Healthcheck); err != nil {
		return cfg, err
	}
	if cfg.Launch.Commands.Build, err = c.promptString(prompts, reader, "launch.commands.build", cfg.Launch.Commands.Build); err != nil {
		return cfg, err
	}
	if cfg.Launch.Commands.AppPath, err = c.promptString(prompts, reader, "launch.commands.app_path", cfg.Launch.Commands.AppPath); err != nil {
		return cfg, err
	}
	if cfg.Launch.Commands.Install, err = c.promptString(prompts, reader, "launch.commands.install", cfg.Launch.Commands.Install); err != nil {
		return cfg, err
	}
	if cfg.Launch.Commands.Launch, err = c.promptString(prompts, reader, "launch.commands.launch", cfg.Launch.Commands.Launch); err != nil {
		return cfg, err
	}
	if cfg.Launch.Commands.Cleanup, err = c.promptString(prompts, reader, "launch.commands.cleanup", cfg.Launch.Commands.Cleanup); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c CLI) setupInput() io.Reader {
	if c.Stdin != nil {
		return c.Stdin
	}
	return strings.NewReader("")
}

func (c CLI) setupPromptWriter() io.Writer {
	if c.Stderr != nil {
		return c.Stderr
	}
	return io.Discard
}

func (c CLI) promptString(prompts io.Writer, reader *bufio.Reader, label, current string) (string, error) {
	fmt.Fprintf(prompts, "%s [%s]: ", label, displayPromptDefault(current))
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		if err == io.EOF {
			fmt.Fprintln(prompts)
			return current, nil
		}
		return "", err
	}
	answer := strings.TrimSpace(line)
	if answer == "" {
		return current, nil
	}
	if answer == "-" {
		return "", nil
	}
	return answer, nil
}

func (c CLI) promptBool(prompts io.Writer, reader *bufio.Reader, label string, current bool) (bool, error) {
	defaultValue := "n"
	if current {
		defaultValue = "y"
	}
	fmt.Fprintf(prompts, "%s [y/N, current=%s]: ", label, defaultValue)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		if err == io.EOF {
			fmt.Fprintln(prompts)
			return current, nil
		}
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	switch answer {
	case "":
		return current, nil
	case "y", "yes", "true", "1":
		return true, nil
	case "n", "no", "false", "0", "-":
		return false, nil
	default:
		return false, fmt.Errorf("invalid_bool field=%s", label)
	}
}

func displayPromptDefault(value string) string {
	if value == "" {
		return "empty"
	}
	return value
}

func (c CLI) sim(ctx context.Context, opts GlobalOptions, args []string) error {
	if len(args) == 0 {
		return Fail("sim_command_missing", map[string]string{"usage": "mav sim list|select|boot|appearance|statusbar|language|hinge|heal|keychain|media|push|memory-warning"}).Write(c.Stdout)
	}
	switch args[0] {
	case "keychain":
		return c.simKeychain(ctx, args[1:])
	case "media":
		return c.simMedia(ctx, args[1:])
	case "push":
		return c.simPush(ctx, args[1:])
	case "memory-warning":
		return c.simMemoryWarning(ctx, args[1:])
	case "displays", "shutdown":
		return c.automationCommand(ctx, opts, args[0], args[1:])
	case "hinge":
		return c.simHinge(ctx, args[1:])
	case "heal":
		return c.simHeal(ctx, args[1:])
	case "appearance":
		return c.simAppearance(ctx, args[1:])
	case "statusbar":
		return c.simStatusBar(ctx, args[1:])
	case "language":
		return c.simLanguage(ctx, args[1:])
	case "list":
		sims, err := ListSimulators(c.Runner)
		if err != nil {
			fields := map[string]string{"error": err.Error()}
			addSandboxNext(fields, err.Error())
			return Fail("sim_list_failed", fields).Write(c.Stdout)
		}
		if err := c.OK("sim.list", map[string]string{"count": strconv.Itoa(len(sims))}).Write(c.Stdout); err != nil {
			return err
		}
		for _, sim := range sims {
			owner := simulatorOwner(sim)
			if owner == "" {
				fmt.Fprintf(c.Stdout, "sim udid=%s name=%q runtime=%s state=%s\n", sim.UDID, sim.Name, sim.Runtime, sim.State)
			} else {
				fmt.Fprintf(c.Stdout, "sim udid=%s name=%q runtime=%s state=%s owner=%q\n", sim.UDID, sim.Name, sim.Runtime, sim.State, owner)
			}
		}
		return nil
	case "select":
		cfg, err := LoadConfig(c.Root)
		if err != nil {
			return c.failConfig(err)
		}
		c.resolveConfigTools(&cfg)
		// Deliberately no target resolution here. Pinning simulator_udid is
		// the documented escape from a broken target_command (a pin beats
		// it in the precedence order), so failing this command on the very
		// failure it exists to escape would close the only exit. It would
		// also be dead work: every field resolution could fill is
		// overwritten below, and persistTargetSelection rewrites from a
		// freshly loaded raw config anyway.
		sims, err := ListSimulators(c.Runner)
		if err != nil {
			return Fail("sim_list_failed", map[string]string{"error": err.Error()}).Write(c.Stdout)
		}
		sim, ok := SelectSimulator(sims, flagValue(args[1:], "--device"), flagValue(args[1:], "--ios"), flagValue(args[1:], "--udid"))
		if !ok {
			return Fail("sim_not_found", map[string]string{"device": flagValue(args[1:], "--device"), "ios": flagValue(args[1:], "--ios"), "udid": flagValue(args[1:], "--udid")}).Write(c.Stdout)
		}
		if lock, locked := simulatorLockedByOther(sim.UDID, c.Root); locked && !hasFlag(args[1:], "--force") {
			return Fail("sim_locked", map[string]string{"udid": sim.UDID, "run": lock.RunID, "project": lock.Project, "next": "choose another simulator or rerun with --force"}).Write(c.Stdout)
		}
		cfg.TargetKind = "simulator"
		cfg.SimulatorUDID = sim.UDID
		cfg.SimulatorName = sim.Name
		cfg.SimulatorRuntime = sim.Runtime
		if locale := flagValue(args[1:], "--locale"); locale != "" {
			cfg.Locale = locale
		}
		if language := flagValue(args[1:], "--language"); language != "" {
			cfg.Language = language
		}
		if err := persistTargetSelection(c.Root, cfg); err != nil {
			return err
		}
		// A declaration and screen cache from a previous selection of this
		// UDID (or carried over from .mav) describe whatever orientation
		// that earlier session left the device in, not this one's.
		clearDeclaredOrientation(c.Root, sim.UDID)
		clearScreenCache(c.Root, sim.UDID)
		return c.OK("sim.select", map[string]string{"udid": sim.UDID, "name": sim.Name, "runtime": sim.Runtime}).Write(c.Stdout)
	case "boot":
		cfg, err := LoadConfig(c.Root)
		if err != nil {
			return c.failConfig(err)
		}
		c.resolveConfigTools(&cfg)
		if _, err := c.resolveConfigTarget(&cfg); err != nil {
			return c.failTargetCommand(err)
		}
		if targetKind(cfg) != drivers.KindSim {
			return Fail("sim_not_applicable", map[string]string{"target": "device", "next": "select a simulator with mav sim select"}).Write(c.Stdout)
		}
		if cfg.SimulatorUDID == "" {
			return Fail("sim_not_selected", map[string]string{"next": "mav sim select --device 'iPhone' --ios 26"}).Write(c.Stdout)
		}
		target := targetFromConfig(cfg)
		// Booting an already-booted simulator is a documented simctl no-op
		// (see Driver.Boot's tolerance for "Unable to boot device in
		// current state"): it performs no state transition at all, so
		// checking here -- before we possibly change that state -- is what
		// tells a genuine boot from that no-op below.
		//
		// Deliberately NOT isSimulatorBooted: that helper answers a
		// different question ("should a failed command be retried?") and so
		// defaults an unknown state to booted. Here the same default would
		// keep a declaration alive across a real boot, which is the exact
		// staleness this check exists to clear. Unknown must mean "assume it
		// booted" -- clearing costs one re-probe, keeping costs every
		// subsequent gesture landing in the wrong place.
		wasBooted := simulatorAlreadyBooted(c.Runner, cfg.SimulatorUDID)
		driver, _, routeErr := c.router().Route(ctx, drivers.CapBoot, target, "")
		if routeErr != nil {
			return Fail("sim_boot_failed", map[string]string{"stderr": firstLine(routeErr.Error())}).Write(c.Stdout)
		}
		lifecycle, ok := driver.(drivers.LifecycleDriver)
		if !ok {
			return Fail("sim_boot_failed", map[string]string{"stderr": "driver " + driver.ID() + " does not implement lifecycle"}).Write(c.Stdout)
		}
		if bootErr := lifecycle.Boot(ctx, target); bootErr != nil {
			return Fail("sim_boot_failed", map[string]string{"stderr": firstLine(bootErr.Error())}).Write(c.Stdout)
		}
		status := c.Runner.Run(ctx, "xcrun", "simctl", "bootstatus", cfg.SimulatorUDID, "-b")
		if status.Err != nil {
			return Fail("sim_bootstatus_failed", map[string]string{"stderr": firstLine(status.Stderr)}).Write(c.Stdout)
		}
		// A fresh boot resets the device to portrait, so a declaration or
		// screen cache from before this boot would misdescribe it -- but
		// only when the device actually transitioned from non-booted. On an
		// already-booted device `simctl boot` is a no-op (Driver.Boot
		// tolerates it) and the device's real orientation, including a
		// caller's rotation declaration, is untouched.
		if !wasBooted {
			clearDeclaredOrientation(c.Root, cfg.SimulatorUDID)
			clearScreenCache(c.Root, cfg.SimulatorUDID)
			clearDeclaredHinge(c.Root, cfg.SimulatorUDID)
		}
		fields := map[string]string{"udid": cfg.SimulatorUDID, "name": cfg.SimulatorName}
		// Device Hub attaches to every booted simulator and its dtuhidd tears
		// down the input services every driver uses: taps ack and land
		// nowhere. Healing restarts SpringBoard, which only costs nothing
		// here, before any app is running -- so boot does it, and a gesture
		// never does.
		if inputShadowed(ctx, c.Runner, cfg.SimulatorUDID) == shadowYes {
			if _, healErr := c.healInput(ctx, target); healErr != nil {
				fields["input"] = "shadowed"
				fields["next"] = "Device Hub is attached, which is normal; if a tap that must change the screen does not, run `mav sim heal`"
			} else {
				fields["input"] = "healed"
			}
		}
		c.warnSimulatorAppWithDeviceHub(ctx, fields)
		return c.OK("sim.boot", fields).Write(c.Stdout)
	default:
		return Fail("sim_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

// simTarget loads the config and refuses anything that is not a simulator.
// Appearance and the status bar are CoreSimulator-only knobs: a physical
// device has no equivalent, the same way erase and hideKeyboard do not.
func (c CLI) simTarget(feature string, next string) (drivers.Target, error) {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return drivers.Target{}, c.failConfig(err)
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return drivers.Target{}, c.failTargetCommand(err)
	}
	// A Mac gets its own code rather than being lumped in with iPhones:
	// both are refusals, but the reasons differ and an agent branching on
	// the code should not have to guess which platform it is standing on.
	switch targetKind(cfg) {
	case drivers.KindSim:
		return targetFromConfig(cfg), nil
	case drivers.KindMac:
		return drivers.Target{}, Fail(feature+"_unsupported_on_macos", map[string]string{"next": next}).Write(c.Stdout)
	default:
		return drivers.Target{}, Fail(feature+"_unsupported_on_device", map[string]string{"next": next}).Write(c.Stdout)
	}
}

func (c CLI) simAppearance(ctx context.Context, args []string) error {
	appearance := ""
	if len(args) > 0 {
		appearance = args[0]
	}
	if appearance != "light" && appearance != "dark" {
		return Fail("appearance_invalid", map[string]string{"appearance": appearance, "usage": "mav sim appearance light|dark"}).Write(c.Stdout)
	}
	target, err := c.simTarget("appearance", "appearance override is simulator-only; select a simulator with mav sim select")
	if err != nil {
		return err
	}
	driver, _, routeErr := c.router().Route(ctx, drivers.CapAppearance, target, "")
	if routeErr != nil {
		return Fail("appearance_unsupported", map[string]string{"next": "install the Xcode command-line tools so xcrun simctl is available"}).Write(c.Stdout)
	}
	ui, ok := driver.(drivers.AppearanceDriver)
	if !ok {
		return Fail("appearance_unsupported", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	}
	if setErr := ui.SetAppearance(ctx, target, appearance); setErr != nil {
		return Fail("appearance_set_failed", map[string]string{"appearance": appearance, "stderr": firstLine(setErr.Error())}).Write(c.Stdout)
	}
	time.Sleep(appearanceSettle)
	return c.OK("sim.appearance", map[string]string{"appearance": appearance, "driver": driver.ID()}).Write(c.Stdout)
}

const simLanguageUsage = `Usage:
  mav sim language set --language fr-FR [--locale fr_FR]
  mav sim language get

Sets the SIMULATOR's language and region, which is what SpringBoard draws the
status bar, the system alerts and every system string with. This is not the
app's language: ` + "`open: { language: ... }`" + ` is a launch argument and reaches one
process only.

It matters for App Store screenshots because an iPad status bar shows the DATE.
Measured on iPad Pro 13-inch (M4) / iOS 26.3: an English capture taken on a
Spanish-configured simulator reads "Viernes 18 de septiembre", and that shipped
in Boxy's published iPad screenshots for several versions. An iPhone status bar
shows no date, which is why nobody saw it.

--language must carry a region ("fr-FR", not "fr"). A bare subtag does not fail:
it falls back to English, silently, which is the same defect wearing a different
hat.

Changing the language restarts SpringBoard (~5s) and is a no-op when the
simulator is already on that pair, so a screenshot matrix pays it once per
language. It changes the SLOT, not just this run: pair it with a reset at the
end of the flow if the slot is shared.
`

func (c CLI) simLanguage(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return Fail("sim_language_command_missing", map[string]string{"usage": simLanguageUsage}).Write(c.Stdout)
	}
	command := args[0]
	if command != "set" && command != "get" {
		return Fail("sim_language_unknown_command", map[string]string{"command": command, "usage": simLanguageUsage}).Write(c.Stdout)
	}
	target, err := c.simTarget("sim_language", "the simulator language is simulator-only; select a simulator with mav sim select")
	if err != nil {
		return err
	}
	driver, _, routeErr := c.router().Route(ctx, drivers.CapSystemLanguage, target, "")
	if routeErr != nil {
		return Fail("sim_language_unsupported", map[string]string{"next": "install the Xcode command-line tools so xcrun simctl is available"}).Write(c.Stdout)
	}
	language, ok := driver.(drivers.SystemLanguageDriver)
	if !ok {
		return Fail("sim_language_unsupported", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	}
	if command == "get" {
		current, locale, readErr := language.SystemLanguage(ctx, target)
		if readErr != nil {
			return Fail("sim_language_read_failed", map[string]string{"stderr": firstLine(readErr.Error())}).Write(c.Stdout)
		}
		return c.OK("sim.language.get", map[string]string{"language": current, "locale": locale, "driver": driver.ID()}).Write(c.Stdout)
	}
	wanted := flagValue(args, "--language")
	if wanted == "" || strings.HasPrefix(wanted, "--") {
		return Fail("sim_language_missing", map[string]string{"usage": simLanguageUsage}).Write(c.Stdout)
	}
	locale := flagValue(args, "--locale")
	if strings.HasPrefix(locale, "--") {
		return Fail("sim_language_value_missing", map[string]string{"flag": "--locale", "usage": simLanguageUsage}).Write(c.Stdout)
	}
	// A bare subtag is never passed through, because simctl accepts it and
	// iOS then falls back to English without saying so: `fr` produced an
	// English status bar on a simulator that had just been told to be
	// French, measured on iOS 26.3. A region alongside it in --locale is
	// enough to build the tag, which is what every screenshot pipeline
	// already carries -- `--param language=de --param locale=de_DE`.
	if !strings.Contains(wanted, "-") {
		if region := localeRegion(locale); region != "" {
			wanted = wanted + "-" + region
		} else {
			return Fail("sim_language_region_missing", map[string]string{
				"language": wanted,
				"next":     "pass a language tag with a region (" + wanted + "-XX) or a --locale that carries one (" + wanted + "_XX); a bare subtag falls back to English silently",
			}).Write(c.Stdout)
		}
	}
	if locale == "" {
		locale = strings.ReplaceAll(wanted, "-", "_")
	}
	if setErr := language.SetSystemLanguage(ctx, target, wanted, locale); setErr != nil {
		return Fail("sim_language_set_failed", map[string]string{"language": wanted, "locale": locale, "stderr": firstLine(setErr.Error())}).Write(c.Stdout)
	}
	return c.OK("sim.language.set", map[string]string{"language": wanted, "locale": locale, "driver": driver.ID()}).Write(c.Stdout)
}

// localeRegion pulls the region out of a POSIX locale ("de_DE" -> "DE"). It
// returns "" for a locale with no region, which is the case that has to fail
// rather than guess one.
func localeRegion(locale string) string {
	_, region, found := strings.Cut(locale, "_")
	if !found {
		return ""
	}
	region, _, _ = strings.Cut(region, ".")
	if region == "" {
		return ""
	}
	return strings.ToUpper(region)
}

func (c CLI) simStatusBar(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return Fail("status_bar_command_missing", map[string]string{"usage": statusBarUsage}).Write(c.Stdout)
	}
	if args[0] != "set" && args[0] != "clear" {
		return Fail("status_bar_unknown_command", map[string]string{"command": args[0], "usage": statusBarUsage}).Write(c.Stdout)
	}
	// The override is parsed before anything is routed, so a bad value is
	// reported as a bad value. Routing first meant a machine without a
	// working xcrun answered status_bar_unsupported to --wifi-bars 9.
	spec := drivers.StatusBarSpec{}
	fields := map[string]string{}
	if args[0] == "set" {
		parsed, parsedFields, specErr := statusBarSpecFromArgs(args[1:])
		if specErr != nil {
			return specErr.Write(c.Stdout)
		}
		spec, fields = parsed, parsedFields
	}
	target, err := c.simTarget("status_bar", "status bar override is simulator-only; select a simulator with mav sim select")
	if err != nil {
		return err
	}
	driver, _, routeErr := c.router().Route(ctx, drivers.CapStatusBar, target, "")
	if routeErr != nil {
		return Fail("status_bar_unsupported", map[string]string{"next": "install the Xcode command-line tools so xcrun simctl is available"}).Write(c.Stdout)
	}
	bar, ok := driver.(drivers.StatusBarDriver)
	if !ok {
		return Fail("status_bar_unsupported", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	}
	if args[0] == "clear" {
		if clearErr := bar.ClearStatusBar(ctx, target); clearErr != nil {
			return Fail("status_bar_clear_failed", map[string]string{"stderr": firstLine(clearErr.Error())}).Write(c.Stdout)
		}
		return c.OK("sim.statusbar.clear", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	}
	if setErr := bar.SetStatusBar(ctx, target, spec); setErr != nil {
		return Fail("status_bar_set_failed", map[string]string{"stderr": firstLine(setErr.Error())}).Write(c.Stdout)
	}
	fields["driver"] = driver.ID()
	return c.OK("sim.statusbar.set", fields).Write(c.Stdout)
}

// appearanceSettle is how long the screen needs after simctl accepts the new
// user interface style before a capture shows it. simctl's own screenshot is
// current immediately; the axe path MAV prefers on a simulator serves the
// pre-switch frame, so `sim.appearance: dark` followed by `capture` produced
// the light screenshot -- silently, which is the one failure an App Store
// matrix cannot afford. Measured on iPad Pro 11-inch (M5) / iOS 26.3: stale at
// 0s in every trial, one failure at 0.25s, correct at 0.5s and above, correct
// in 8/8 trials at 3s. Two seconds is the shortest wait no trial disagreed
// with, and it is paid once per matrix cell rather than per capture.
//
// The status bar needs no equivalent: its override was already correct in the
// capture taken right after it, in the same live run.
const appearanceSettle = 2 * time.Second

const statusBarUsage = "mav sim statusbar set [--preset appstore] [--time 9:41] [--battery-state charging|charged|discharging] [--battery-level 0-100] [--cellular-mode notSupported|searching|failed|active] [--cellular-bars 0-4] [--wifi-mode searching|failed|active] [--wifi-bars 0-3] [--data-network hide|wifi|3g|4g|lte|lte-a|lte+|5g|5g+|5g-uwb|5g-uc] [--operator-name NAME] | mav sim statusbar clear"

// appStoreStatusBar is the status bar Apple shows in its own marketing shots:
// 9:41, full battery, full signal. It is a starting point, not a lock — every
// field stays individually settable and an explicit flag wins over the preset.
func appStoreStatusBar() drivers.StatusBarSpec {
	return drivers.StatusBarSpec{
		Time:         "9:41",
		DataNetwork:  "wifi",
		WifiMode:     "active",
		WifiBars:     "3",
		CellularMode: "active",
		CellularBars: "4",
		BatteryState: "charged",
		BatteryLevel: "100",
	}
}

// statusBarSpecFromArgs builds the override from flags, applying --preset
// first so a later explicit flag overrides it. It returns the spec plus the
// fields to echo, or the failure Output to write when a value is rejected:
// simctl answers those with a wall of usage text, and a structured code is
// what a flow can branch on. An empty field is left untouched, so overriding
// the clock alone does not reset the rest of the status bar.
func statusBarSpecFromArgs(args []string) (drivers.StatusBarSpec, map[string]string, *Output) {
	spec := drivers.StatusBarSpec{}
	preset := flagValue(args, "--preset")
	if strings.HasPrefix(preset, "--") {
		result := Fail("status_bar_value_missing", map[string]string{"flag": "--preset", "usage": statusBarUsage})
		return spec, nil, &result
	}
	switch preset {
	case "":
	case "appstore":
		spec = appStoreStatusBar()
	default:
		result := Fail("status_bar_preset_invalid", map[string]string{"preset": preset, "allowed": "appstore"})
		return spec, nil, &result
	}
	bindings := []struct {
		flag    string
		field   *string
		allowed []string
		max     int
	}{
		{flag: "--time", field: &spec.Time},
		{flag: "--data-network", field: &spec.DataNetwork, allowed: []string{"hide", "wifi", "3g", "4g", "lte", "lte-a", "lte+", "5g", "5g+", "5g-uwb", "5g-uc"}},
		{flag: "--wifi-mode", field: &spec.WifiMode, allowed: []string{"searching", "failed", "active"}},
		{flag: "--wifi-bars", field: &spec.WifiBars, max: 3},
		{flag: "--cellular-mode", field: &spec.CellularMode, allowed: []string{"notSupported", "searching", "failed", "active"}},
		{flag: "--cellular-bars", field: &spec.CellularBars, max: 4},
		{flag: "--operator-name", field: &spec.OperatorName},
		{flag: "--battery-state", field: &spec.BatteryState, allowed: []string{"charging", "charged", "discharging"}},
		{flag: "--battery-level", field: &spec.BatteryLevel, max: 100},
	}
	for _, binding := range bindings {
		value := flagValue(args, binding.flag)
		if value == "" {
			continue
		}
		// flagValue takes whatever follows the flag, so a forgotten value
		// turns the next flag into the value: `--time --preset appstore`
		// used to reach simctl and come back as its opaque POSIX error.
		if strings.HasPrefix(value, "--") {
			result := Fail("status_bar_value_missing", map[string]string{"flag": binding.flag, "usage": statusBarUsage})
			return spec, nil, &result
		}
		if len(binding.allowed) > 0 && !statusBarValueAllowed(binding.allowed, value) {
			result := Fail("status_bar_value_invalid", map[string]string{"flag": binding.flag, "value": value, "allowed": strings.Join(binding.allowed, "|")})
			return spec, nil, &result
		}
		if binding.max > 0 {
			number, convErr := strconv.Atoi(value)
			if convErr != nil || number < 0 || number > binding.max {
				result := Fail("status_bar_value_invalid", map[string]string{"flag": binding.flag, "value": value, "allowed": "0-" + strconv.Itoa(binding.max)})
				return spec, nil, &result
			}
		}
		*binding.field = value
	}
	fields := statusBarFields(spec)
	if len(fields) == 0 {
		result := Fail("status_bar_fields_missing", map[string]string{"usage": statusBarUsage})
		return spec, nil, &result
	}
	return spec, fields, nil
}

func statusBarValueAllowed(allowed []string, value string) bool {
	for _, candidate := range allowed {
		if candidate == value {
			return true
		}
	}
	return false
}

func statusBarFields(spec drivers.StatusBarSpec) map[string]string {
	fields := map[string]string{}
	for key, value := range map[string]string{
		"time":         spec.Time,
		"dataNetwork":  spec.DataNetwork,
		"wifiMode":     spec.WifiMode,
		"wifiBars":     spec.WifiBars,
		"cellularMode": spec.CellularMode,
		"cellularBars": spec.CellularBars,
		"operatorName": spec.OperatorName,
		"batteryState": spec.BatteryState,
		"batteryLevel": spec.BatteryLevel,
	} {
		if value != "" {
			fields[key] = value
		}
	}
	return fields
}

func (c CLI) device(ctx context.Context, opts GlobalOptions, args []string) error {
	_ = opts
	if len(args) == 0 {
		return Fail("device_command_missing", map[string]string{"usage": "mav device list|select"}).Write(c.Stdout)
	}
	switch args[0] {
	case "doctor":
		return c.automationCommand(ctx, opts, "readiness", args[1:])
	case "discover":
		return c.automationCommand(ctx, opts, "discover", args[1:])
	case "list":
		devices, err := ListPhysicalDevices(ctx, c.Runner)
		if err != nil {
			fields := map[string]string{"error": err.Error()}
			addSandboxNext(fields, err.Error())
			return Fail("device_list_failed", fields).Write(c.Stdout)
		}
		if err := c.OK("device.list", map[string]string{"count": strconv.Itoa(len(devices))}).Write(c.Stdout); err != nil {
			return err
		}
		for _, device := range devices {
			fmt.Fprintf(c.Stdout, "device udid=%s name=%q\n", device.UDID, device.Name)
		}
		return nil
	case "select":
		cfg, err := LoadConfig(c.Root)
		if err != nil {
			return c.failConfig(err)
		}
		udid := flagValue(args[1:], "--udid")
		name := flagValue(args[1:], "--name")
		if udid == "" && name == "" {
			return Fail("device_selector_missing", map[string]string{"usage": "mav device select --udid <device-udid> | --name <device-name>"}).Write(c.Stdout)
		}
		devices, err := ListPhysicalDevices(ctx, c.Runner)
		if err != nil {
			return Fail("device_list_failed", map[string]string{"error": err.Error()}).Write(c.Stdout)
		}
		device, ok := selectPhysicalDevice(devices, udid, name)
		if !ok {
			return Fail("device_not_found", map[string]string{"udid": udid, "name": name}).Write(c.Stdout)
		}
		cfg.TargetKind = "device"
		cfg.DeviceUDID = device.UDID
		cfg.DeviceName = device.Name
		if err := persistTargetSelection(c.Root, cfg); err != nil {
			return err
		}
		return c.OK("device.select", map[string]string{"udid": device.UDID, "name": device.Name}).Write(c.Stdout)
	default:
		return Fail("device_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

func (c CLI) open(ctx context.Context, opts GlobalOptions, args []string) error {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	// Before applyOpenTargetOverrides, which boots a simulator and persists
	// the target selection to .mav/config.yaml: a command that is going to be
	// rejected must not rewrite the project's configured target on its way to
	// being rejected. --no-relaunch skips the whole launch recipe, so none of
	// these three would get to run, and accepting one without executing it
	// would leave the caller validating against a state nobody set up.
	noRelaunch := hasFlag(args, "--no-relaunch")
	fixture := flagValue(args, "--fixture")
	if noRelaunch {
		for _, conflict := range []struct {
			flag    string
			present bool
		}{
			{"--clear-state", hasFlag(args, "--clear-state")},
			{"--fixture", fixture != ""},
			{"--skip-build", hasFlag(args, "--skip-build")},
		} {
			if conflict.present {
				return Fail("open_flags_invalid", map[string]string{"usage": "--no-relaunch cannot be combined with " + conflict.flag}).Write(c.Stdout)
			}
		}
	}
	permissions, permissionsOK, err := c.parseOpenPermissions(flagValue(args, "--permissions"), noRelaunch)
	if !permissionsOK {
		return err
	}
	c = c.withSkipBuild(hasFlag(args, "--skip-build"))
	c.resolveConfigTools(&cfg)
	if err := c.requireAXe2(ctx, cfg); err != nil {
		return c.automationFailure(err)
	}
	request := deviceRequest{Device: flagValue(args, "--device"), IOS: flagValue(args, "--ios")}
	routed := !request.empty() && strings.TrimSpace(cfg.TargetCommand) != "" && flagValue(args, "--udid") == ""
	if routed {
		if problem := deviceRequestProblem(cfg, request); problem != nil {
			return Fail("open_device_unusable", problem).Write(c.Stdout)
		}
		for name, value := range request.env() {
			if err := os.Setenv(name, value); err != nil {
				return err
			}
		}
		args = withoutFlagValues(args, "--device", "--ios")
	}
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return c.failTargetCommand(err)
	}
	if err := c.applyOpenTargetOverrides(ctx, &cfg, args); err != nil {
		return Fail("sim_select_failed", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	if targetKind(cfg) == drivers.KindSim && cfg.SimulatorUDID != "" && !hasFlag(args, "--force") {
		if lock, locked := simulatorLockedByOther(cfg.SimulatorUDID, c.Root); locked {
			return Fail("sim_locked", map[string]string{"udid": cfg.SimulatorUDID, "run": lock.RunID, "project": lock.Project, "next": "select another simulator or rerun with --force"}).Write(c.Stdout)
		}
	}
	var permissionDrivers map[string]string
	if permissions != nil {
		used, ok, err := c.checkOpenPermissions(ctx, cfg, permissions)
		if !ok {
			return err
		}
		permissionDrivers = used
		c.permissions = permissions
	}
	// A run bound via withRun (i.e. this open is a step inside a flow that
	// already allocated its own run) is authoritative: open neither reads
	// nor kills whatever .mav/current-run happens to name, and never
	// overwrites it. Only a standalone `mav open` -- no bound run -- touches
	// the pointer, preserving its existing kill-the-previous-run semantics.
	var previousRunID string
	var run RunState
	bound, hasBoundRun := c.boundRun()
	if hasBoundRun {
		run = bound
	} else if noRelaunch {
		run, err = c.currentOrNewRun()
	} else {
		if existing, err := LoadRun(c.Root, ""); err == nil && existing.ID != "" {
			previousRunID = existing.ID
		}
		run, err = NewProjectRunState(c.Root)
	}
	if err != nil {
		return err
	}
	if routed {
		if err := writeDeviceRequest(run, request); err != nil {
			return err
		}
	}
	if previousRunID != "" {
		superseding := c.withStdout(io.Discard)
		superseding.keepVM = true
		_ = superseding.stop(ctx, GlobalOptions{}, []string{"--run", previousRunID})
	}
	if !hasBoundRun {
		if err := SaveCurrentRun(c.Root, run); err != nil {
			return err
		}
	}
	opened, releaseClaim, claimFailure := c.claimOpenSimulator(cfg, run, hasBoundRun, args)
	if claimFailure != nil {
		return claimFailure.Write(c.Stdout)
	}
	defer func() {
		if !*opened {
			releaseClaim()
		}
	}()
	if err := c.requireAXe2(ctx, cfg); err != nil {
		return c.automationFailure(err)
	}
	if err := c.ensureOpenSimulatorBooted(ctx, cfg, run); err != nil {
		return Fail("sim_boot_failed", map[string]string{"run": run.ID, "logs": run.LogsPath, "stderr": err.Error()}).Write(c.Stdout)
	}
	// A second `open` step later in the same bound-run flow would otherwise
	// leave the first probe-logs `log stream` running forever: with the run
	// reused (not recreated), nothing else ever stops it, and a duplicate
	// log stream would start writing into the same logs.txt. This applies
	// regardless of --no-relaunch: startProbeLogs below always starts a new
	// stream, so a stale one from an earlier open in this same run must
	// always be stopped first, not just on relaunch. Deliberately scoped to
	// just probe-logs -- not a full `stop` of the run -- so this doesn't
	// tear down the video recording, worker, or sim-lock that
	// evidence.start / other earlier steps may have set up for this run.
	//
	// Unconditional, and it used to be guarded by hasBoundRun against what
	// the paragraph above already said. The path that guard missed is
	// `mav open --no-relaunch`, which has no bound run and REUSES the
	// current one: nothing supersedes it, so every invocation stacked
	// another live `log stream` on the same run. Measured at one extra
	// process per open, and they were only reaped when the lease was
	// released. On a fresh run there is nothing recorded yet, so this is a
	// no-op there.
	stopProbeLogs(c.Runner, run)
	probeLogPID, probeLogErr := c.startProbeLogs(ctx, cfg, run)
	if probeLogErr != nil {
		appendFile(run.LogsPath, "mav probe log capture failed: "+probeLogErr.Error()+"\n")
	}
	appPath := ""
	clearStateWarn := ""
	if !noRelaunch {
		var failedStep *launchStep
		var failedResult CommandResult
		appPath, failedStep, failedResult, clearStateWarn = c.runLaunchRecipe(ctx, cfg, run, hasFlag(args, "--clear-state"), fixture)
		if failedStep != nil {
			fields := map[string]string{"run": run.ID, "logs": run.LogsPath, "step": failedStep.Name, "stderr": firstLine(failedResult.Stderr)}
			if fields["stderr"] == "" && failedResult.Err != nil {
				fields["stderr"] = failedResult.Err.Error()
			}
			if errors.Is(failedResult.Err, errBuildSkippedAppMissing) {
				fields["next"] = "rerun without --skip-build"
				return Fail("build_skipped_app_missing", fields).Write(c.Stdout)
			}
			return Fail("launch_step_failed", fields).Write(c.Stdout)
		}
		writeRunFixture(run, fixture)
	}
	if hasFlag(args, "--time-control") {
		if targetKind(cfg) != drivers.KindSim {
			return Fail("time_control_unsupported_on_device", nil).Write(c.Stdout)
		}
		driver, _, routeErr := c.router().Route(ctx, drivers.CapWallClock, targetFromConfig(cfg), "")
		if routeErr != nil {
			return Fail("tool_missing", map[string]string{"tool": "simtime", "next": "mav setup --install simtime"}).Write(c.Stdout)
		}
		clock, ok := driver.(drivers.WallClockDriver)
		if !ok {
			return Fail("time_control_unavailable", nil).Write(c.Stdout)
		}
		if injectErr := clock.InjectTimeControl(ctx, targetFromConfig(cfg)); injectErr != nil {
			return Fail("time_control_inject_failed", map[string]string{"stderr": firstLine(injectErr.Error())}).Write(c.Stdout)
		}
		_ = os.WriteFile(filepath.Join(run.Dir, "time-control.enabled"), []byte(cfg.BundleID+"\n"), 0o600)
		if hasFlag(args, "--preserve-time") {
			_ = os.WriteFile(filepath.Join(run.Dir, "time-control.preserve"), []byte("true\n"), 0o600)
		}
	}
	fields := map[string]string{"run": run.ID, "logs": run.LogsPath, "dir": run.Dir}
	if noRelaunch {
		fields["relaunch"] = "false"
	}
	if appPath != "" {
		fields["app"] = appPath
	}
	if probeLogPID > 0 {
		fields["probe_log_pid"] = strconv.Itoa(probeLogPID)
		fields["log_subsystem"] = probeLogSubsystem(cfg)
		fields["log_category"] = probeLogCategory(cfg)
	}
	fields["target_kind"] = targetKindLabel(targetKind(cfg))
	if clearStateWarn != "" {
		fields["clear_state_warn"] = clearStateWarn
	}
	if fixture != "" {
		fields["fixture"] = fixture
	}
	if permissions != nil {
		fields["permissions"] = permissions.spec
		fields["permissions_drivers"] = permissionDriverField(permissionDrivers)
	}
	if c.vmRun != nil && c.vmRun.resigned {
		fields["resigned"] = "adhoc"
		fields["resigned_note"] = "the guest's copy lost its provisioning profile and the entitlements tied to it (iCloud, push) so it could launch there; this is no longer the exact binary you ship"
	}
	fields["session"] = "direct"
	// The worker is a LOCAL process even in VM mode: it watches this run's
	// lease and reaps it when nobody renews. That reaping is what hands a
	// leased machine back after the agent driving it crashes, so keying the
	// decision off c.Runner -- which is the guest's in VM mode -- would
	// switch off exactly the safety net the VM needs most.
	if _, ok := c.hostRunner().(ExecRunner); ok {
		if session, workerErr := startRunWorker(c.Root, run); workerErr == nil {
			fields["session"] = session
		} else {
			appendFile(run.LogsPath, "mav worker fallback: "+workerErr.Error()+"\n")
		}
	}
	if sim, ok := c.finishOpenSimulatorClaim(cfg, run, hasBoundRun, probeLogPID); ok {
		fields["sim_lock"] = sim
	}
	*opened = true
	fields["target"] = targetName(cfg)
	if fields["target"] == "" {
		fields["target"] = targetUDID(cfg)
	}
	if fields["target"] == "" {
		fields["target"] = "booted"
	}
	if routed {
		for name, value := range map[string]string{"device": request.Device, "ios": request.IOS} {
			if value != "" {
				fields[name] = value
			}
		}
	}
	if targetKind(cfg) == drivers.KindSim {
		c.warnSimulatorAppWithDeviceHub(ctx, fields)
	}
	return c.OK("open", fields).Write(c.Stdout)
}

func (c CLI) timeControl(ctx context.Context, opts GlobalOptions, args []string) error {
	_ = opts
	if len(args) == 0 {
		return Fail("time_command_missing", map[string]string{"usage": "mav time freeze|travel|scale|status|reset"}).Write(c.Stdout)
	}
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return c.failTargetCommand(err)
	}
	if targetKind(cfg) == drivers.KindMac {
		return c.macTime(ctx, cfg, args)
	}
	if targetKind(cfg) != drivers.KindSim {
		return Fail("time_control_unsupported_on_device", nil).Write(c.Stdout)
	}
	run, runErr := c.resolveRun("")
	if runErr != nil || !exists(filepath.Join(run.Dir, "time-control.enabled")) {
		return Fail("time_control_not_loaded", map[string]string{"next": "mav open --time-control"}).Write(c.Stdout)
	}
	driver, _, routeErr := c.router().Route(ctx, drivers.CapWallClock, targetFromConfig(cfg), "")
	if routeErr != nil {
		return Fail("tool_missing", map[string]string{"tool": "simtime", "next": "mav setup --install simtime"}).Write(c.Stdout)
	}
	clock, ok := driver.(drivers.WallClockDriver)
	if !ok {
		return Fail("time_control_unavailable", nil).Write(c.Stdout)
	}
	fields := map[string]string{"driver": driver.ID()}
	switch args[0] {
	case "freeze":
		at := flagValue(args[1:], "--at")
		if at == "" && len(args) > 1 {
			at = args[1]
		}
		if at == "" {
			return Fail("time_at_missing", nil).Write(c.Stdout)
		}
		status, err := clock.FreezeTime(ctx, targetFromConfig(cfg), at)
		if err != nil {
			return Fail("time_freeze_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		fields["at"], fields["status"] = at, status
	case "travel":
		by := flagValue(args[1:], "--by")
		if by == "" && len(args) > 1 {
			by = args[1]
		}
		if by == "" {
			return Fail("time_by_missing", nil).Write(c.Stdout)
		}
		status, err := clock.TravelTime(ctx, targetFromConfig(cfg), by)
		if err != nil {
			return Fail("time_travel_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		fields["by"], fields["status"] = by, status
	case "scale":
		raw := flagValue(args[1:], "--factor")
		if raw == "" && len(args) > 1 {
			raw = args[1]
		}
		factor, parseErr := strconv.ParseFloat(raw, 64)
		if parseErr != nil || factor <= 0 {
			return Fail("time_factor_invalid", map[string]string{"factor": raw}).Write(c.Stdout)
		}
		status, err := clock.ScaleTime(ctx, targetFromConfig(cfg), factor)
		if err != nil {
			return Fail("time_scale_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		fields["factor"], fields["status"] = raw, status
	case "status":
		status, err := clock.TimeStatus(ctx, targetFromConfig(cfg))
		if err != nil {
			return Fail("time_status_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		fields["status"] = status
	case "reset":
		if err := clock.ResetTime(ctx, targetFromConfig(cfg)); err != nil {
			return Fail("time_reset_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		fields["reset"] = "true"
	default:
		return Fail("time_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
	return c.OK("time."+args[0], fields).Write(c.Stdout)
}

func (c CLI) ensureOpenSimulatorBooted(ctx context.Context, cfg Config, run RunState) error {
	if targetKind(cfg) != drivers.KindSim || cfg.SimulatorUDID == "" || !hasTool(cfg, "xcrun") {
		return nil
	}
	boot := c.Runner.Run(ctx, "xcrun", "simctl", "boot", cfg.SimulatorUDID)
	appendCommand(run, "xcrun simctl boot "+cfg.SimulatorUDID, boot)
	if boot.Err != nil && !strings.Contains(boot.Stderr, "Unable to boot device in current state") {
		return fmt.Errorf("%s", firstLine(boot.Stderr))
	}
	status := c.Runner.Run(ctx, "xcrun", "simctl", "bootstatus", cfg.SimulatorUDID, "-b")
	appendCommand(run, "xcrun simctl bootstatus "+cfg.SimulatorUDID+" -b", status)
	if status.Err != nil {
		return fmt.Errorf("%s", firstLine(status.Stderr))
	}
	return nil
}

func (c CLI) applyOpenTargetOverrides(ctx context.Context, cfg *Config, args []string) error {
	device := flagValue(args, "--device")
	ios := flagValue(args, "--ios")
	udid := flagValue(args, "--udid")
	if locale := flagValue(args, "--locale"); locale != "" {
		cfg.Locale = locale
	}
	if language := flagValue(args, "--language"); language != "" {
		cfg.Language = language
	}
	if device == "" && ios == "" && udid == "" {
		return nil
	}
	sims, err := ListSimulators(c.Runner)
	if err != nil {
		return err
	}
	sim, ok := SelectSimulator(sims, device, ios, udid)
	if !ok {
		return fmt.Errorf("sim_not_found")
	}
	if lock, locked := simulatorLockedByOther(sim.UDID, c.Root); locked && !hasFlag(args, "--force") {
		return fmt.Errorf("sim_locked run=%s project=%s", lock.RunID, lock.Project)
	}
	cfg.SimulatorUDID = sim.UDID
	cfg.SimulatorName = sim.Name
	cfg.SimulatorRuntime = sim.Runtime
	cfg.TargetKind = "simulator"
	boot := c.Runner.Run(ctx, "xcrun", "simctl", "boot", sim.UDID)
	if boot.Err != nil && !strings.Contains(boot.Stderr, "Unable to boot device in current state") {
		return fmt.Errorf("%s", firstLine(boot.Stderr))
	}
	_ = c.Runner.Run(ctx, "xcrun", "simctl", "bootstatus", sim.UDID, "-b")
	return persistTargetSelection(c.Root, *cfg)
}

func simctlLaunchLanguageArgs(cfg Config) []string {
	args := []string{}
	if cfg.Language != "" {
		args = append(args, "-AppleLanguages", "("+cfg.Language+")")
		if cfg.Locale != "" {
			args = append(args, "-AppleLocale", cfg.Locale)
		}
	} else if cfg.Locale != "" {
		args = append(args, "-AppleLocale", cfg.Locale)
	}
	return args
}

func (c CLI) startProbeLogs(ctx context.Context, cfg Config, run RunState) (int, error) {
	// Guarantee a watchdog worker exists for this run before starting a
	// long-lived log stream, even when the caller reaches startProbeLogs
	// without ever going through open() -- see ensureRunWorker.
	defer c.ensureRunWorker(run)
	predicate := probeLogPredicate(cfg)
	if targetKind(cfg) == drivers.KindMac {
		// On the Mac the stream is the host's own: the same line as on the
		// simulator minus the leading `simctl spawn <udid>`. The predicate
		// and the format do not change, so everything consuming logs.txt
		// downstream keeps working as is.
		args := []string{"stream", "--style", "compact", "--level", "debug", "--predicate", predicate}
		pid, err := c.Runner.Start(ctx, run.LogsPath, "log", args...)
		if err == nil {
			appendProcess(run, "probe-logs", pid, "log "+strings.Join(args, " "))
		}
		return pid, err
	}
	if targetKind(cfg) == drivers.KindDevice {
		if !hasTool(cfg, "idb") {
			return 0, nil
		}
		args := []string{"log"}
		if cfg.DeviceUDID != "" {
			args = append(args, "--udid", cfg.DeviceUDID)
		}
		args = append(args, "--", "--style", "compact", "--level", "debug", "--predicate", predicate)
		pid, err := c.Runner.Start(ctx, run.LogsPath, "idb", args...)
		if err == nil {
			appendProcess(run, "probe-logs", pid, "idb "+strings.Join(args, " "))
		}
		return pid, err
	}
	if hasTool(cfg, "xcrun") && cfg.SimulatorUDID != "" {
		args := []string{"simctl", "spawn", cfg.SimulatorUDID, "log", "stream", "--style", "compact", "--level", "debug", "--predicate", predicate}
		pid, err := c.Runner.Start(ctx, run.LogsPath, "xcrun", args...)
		if err == nil {
			appendProcess(run, "probe-logs", pid, "xcrun "+strings.Join(args, " "))
		}
		return pid, err
	}
	if hasTool(cfg, "idb") {
		args := []string{"log"}
		if cfg.SimulatorUDID != "" {
			args = append(args, "--udid", cfg.SimulatorUDID)
		}
		args = append(args, "--", "--style", "compact", "--level", "debug", "--predicate", predicate)
		pid, err := c.Runner.Start(ctx, run.LogsPath, "idb", args...)
		if err == nil {
			appendProcess(run, "probe-logs", pid, "idb "+strings.Join(args, " "))
		}
		return pid, err
	}
	if !hasTool(cfg, "xcrun") {
		return 0, fmt.Errorf("log_tool_missing")
	}
	args := []string{"simctl", "spawn", "booted", "log", "stream", "--style", "compact", "--level", "debug", "--predicate", predicate}
	pid, err := c.Runner.Start(ctx, run.LogsPath, "xcrun", args...)
	if err == nil {
		appendProcess(run, "probe-logs", pid, "xcrun "+strings.Join(args, " "))
	}
	return pid, err
}

func probeLogPredicate(cfg Config) string {
	parts := []string{fmt.Sprintf(`(subsystem == "%s" AND category == "%s")`, probeLogSubsystem(cfg), probeLogCategory(cfg))}
	if cfg.ProcessName != "" {
		parts = append(parts, fmt.Sprintf(`process == "%s"`, cfg.ProcessName))
	}
	if cfg.BundleID != "" {
		parts = append(parts, fmt.Sprintf(`subsystem == "%s"`, cfg.BundleID))
	}
	parts = append(parts, `eventMessage CONTAINS "MAV_LOG"`)
	return strings.Join(parts, " OR ")
}

// ui is the standalone-command entry point for `mav ui <verb>` -- the
// hot-path surface this exists for (an agent driving `mav ui tap`, `mav ui
// tree`, ... command-by-command, not through `mav run`). That distinction
// matters: `mav run` flows already survive a target_command-backed pool
// slot being reclaimed mid-run via startTargetCommandKeepAlive's periodic
// ping, but nothing pings on their behalf between two standalone commands,
// so a simulator that goes down inside the target-command cache's TTL (see
// bootedSimulatorCacheTTL) between two `mav ui` calls has no earlier warning
// -- dispatchWithStaleTargetRetry is what recovers from it here, once,
// after the fact.

func (c CLI) ui(ctx context.Context, opts GlobalOptions, args []string) error {
	if len(args) == 0 {
		return Fail("ui_command_missing", map[string]string{"usage": "mav ui tree|orientation|tap|doubleTap|type|erase|hideKeyboard|swipe|drag|dragPath|toggle|press|longPress|pinch|rotate|twoFingerPan|actions|wait|scrollUntil"}).Write(c.Stdout)
	}
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return c.failTargetCommand(err)
	}
	var dispatchErr error
	out := c.dispatchWithStaleTargetRetry(cfg, func(callee CLI, cfg Config) {
		dispatchErr = callee.dispatchUICommand(ctx, opts, cfg, args)
	})
	// The output is ALWAYS written, also when the command failed: the
	// `fail code=...` line is the result, not a side effect of success.
	// Returning before writing it left the user with nothing to read exactly
	// in the case where it matters most.
	if _, writeErr := io.WriteString(c.Stdout, out); writeErr != nil {
		return writeErr
	}
	return dispatchErr
}

// dispatchUICommand is the actual `mav ui <verb>` switch, split out of ui so
// dispatchWithStaleTargetRetry can run it twice (original attempt, then one
// retry) against two different cfg values without re-parsing args or
// re-resolving the target a caller already resolved.
func (c CLI) dispatchUICommand(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if err := c.requireAXe2(ctx, cfg); err != nil {
		return c.automationFailure(err)
	}
	if args[0] != "tree" {
		binding, rest, e := splitInputContext(args[1:])
		if e != nil {
			return c.automationFailure(e)
		}
		cfg.InputContext = binding
		args = append([]string{args[0]}, rest...)
		if e := validateOperationContext(args[0], binding); e != nil {
			return c.automationFailure(e)
		}
		if contextRequested(binding) && opts.PreferDriver != "" && opts.PreferDriver != "auto" && opts.PreferDriver != "axe" {
			return c.automationFailure(contextUnsupported("the preferred driver cannot enforce selected input"))
		}

	}

	switch args[0] {
	case "key", "keySequence", "keyCombo", "touch", "draw", "slider", "gesture", "batch", "turn", "settings", "statusbar", "displays", "readiness", "shutdown", "clipboard":
		req, err := c.prepareAutomation(args[0], args[1:])
		if err != nil {
			return c.automationFailure(err)
		}
		return c.automationOutput(ctx, cfg, opts, req)
	case "tree":
		return c.uiTree(ctx, opts, cfg, args[1:])
	case "find":
		return c.uiFind(ctx, opts, cfg, args[1:])
	case "web":
		return c.uiWeb(ctx, opts, cfg, args[1:])
	case "orientation":
		return c.uiOrientation(ctx, opts, cfg, args[1:])
	case "tap":
		return c.uiTap(ctx, opts, cfg, args[1:])
	case "doubleTap":
		return c.uiDoubleTap(ctx, opts, cfg, args[1:])
	case "type":
		return c.uiType(ctx, opts, cfg, args[1:])
	case "erase":
		return c.uiErase(ctx, opts, cfg, args[1:])
	case "hideKeyboard":
		return c.uiHideKeyboard(ctx, opts, cfg, args[1:])
	case "swipe":
		return c.uiSwipe(ctx, opts, cfg, args[1:])
	case "drag":
		return c.uiDrag(ctx, opts, cfg, args[1:])
	case "dragPath":
		return c.uiDragPath(ctx, opts, cfg, args[1:])
	case "toggle":
		return c.uiToggle(ctx, opts, cfg, args[1:])
	case "press":
		return c.uiPress(ctx, opts, cfg, args[1:])
	case "longPress":
		return c.uiLongPress(ctx, opts, cfg, args[1:])
	case "pinch":
		return c.uiPinch(ctx, opts, cfg, args[1:])
	case "rotate":
		return c.uiRotate(ctx, opts, cfg, args[1:])
	case "twoFingerPan":
		return c.uiTwoFingerPan(ctx, opts, cfg, args[1:])
	case "actions":
		return c.uiActions(ctx, opts, cfg, args[1:])
	case "wait":
		return c.uiWait(ctx, opts, cfg, args[1:])
	case "scrollUntil":
		return c.uiScrollUntil(ctx, opts, args[1:])
	default:
		return Fail("ui_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

func (c CLI) uiTree(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if err := c.requireAXe2(ctx, cfg); err != nil {
		return c.automationFailure(err)
	}
	contextArgs := []string{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--selected":
			contextArgs = append(contextArgs, args[i])
		case "--screen-id", "--screen-uuid", "--expected-pid":
			if i+1 >= len(args) {
				return c.automationFailure(fmt.Errorf("%s needs a value", args[i]))
			}
			contextArgs = append(contextArgs, args[i], args[i+1])
			i++
		}
	}
	binding, e := automationCLI("readiness", contextArgs)
	if e != nil {
		return c.automationFailure(e)
	}
	cfg.InputContext = binding.Context
	if e := validateOperationContext("tree", cfg.InputContext); e != nil {
		return c.automationFailure(e)
	}
	if contextRequested(cfg.InputContext) && hasFlag(args, "--include-system") {
		return c.automationFailure(contextUnsupported("selected system-tree reads are unavailable"))
	}
	if raw := flagValue(args, "--point"); raw != "" {
		pair := strings.Split(raw, ",")
		if len(pair) != 2 {
			return c.automationFailure(fmt.Errorf("point must be x,y"))
		}
		x, e := strconv.Atoi(pair[0])
		if e != nil {
			return c.automationFailure(e)
		}
		y, e := strconv.Atoi(pair[1])
		if e != nil {
			return c.automationFailure(e)
		}
		target := targetFromConfig(cfg)
		d, _, e := c.router().Route(ctx, drivers.CapTreeAX, target, routerPrefer(opts.PreferDriver))
		if e != nil {
			return c.automationFailure(e)
		}
		if e := validateContextDriver(d, target); e != nil {
			return c.automationFailure(e)
		}
		point, ok := d.(drivers.PointTreeDriver)
		if !ok {
			return c.automationFailure(fmt.Errorf("point tree unsupported"))
		}
		r, e := point.TreeAtPoint(ctx, target, x, y)
		if e != nil {
			return c.automationFailure(e)
		}
		if e = c.OK("ui.tree", map[string]string{"driver": d.ID(), "point": raw}).Write(c.Stdout); e != nil {
			return e
		}
		return writeElementLines(c.Stdout, ExtractElements(string(r.JSON)))
	}

	prefer, err := c.normalizePreferDriver(opts.PreferDriver)
	if err != nil {
		return Fail("prefer_driver_invalid", map[string]string{"usage": c.preferDriverUsage()}).Write(c.Stdout)
	}
	includeSystem := hasFlag(args, "--include-system")
	if includeSystem && targetKind(cfg) != drivers.KindSim {
		return Fail("tree_system_unsupported_on_device", map[string]string{"next": "run mav ui tree on a simulator for system/SpringBoard inspection"}).Write(c.Stdout)
	}
	described, err := c.describeUITree(ctx, cfg, prefer, includeSystem)
	if err != nil {
		return c.writeUITreeToolError(cfg, err)
	}
	driver := described.Driver
	result := described.Result
	recovered := false
	if driver == "axe" && result.Err == nil && isEmptyAXTree(result.Stdout) {
		if err := c.recoverEmptyAXTree(ctx, cfg); err == nil {
			if retry, retryErr := c.describeUITree(ctx, cfg, prefer, includeSystem); retryErr == nil {
				described = retry
				driver = retry.Driver
				result = retry.Result
				recovered = true
			}
		}
	}
	for attempt := 0; attempt < automationSessionRetries && result.Err != nil && isAutomationSessionTimeout(result.Stderr); attempt++ {
		time.Sleep(automationSessionRetryDelay)
		retry, retryErr := c.describeUITree(ctx, cfg, prefer, includeSystem)
		if retryErr != nil {
			break
		}
		described = retry
		driver = retry.Driver
		result = retry.Result
	}
	if result.Err != nil {
		fields := map[string]string{"stderr": firstLine(result.Stderr)}
		addSandboxNext(fields, result.Stderr)
		if isAutomationSessionTimeout(result.Stderr) {
			return Fail("ui_tree_session_timeout", withAutomationSessionNext(fields)).Write(c.Stdout)
		}
		return Fail("ui_tree_failed", fields).Write(c.Stdout)
	}
	if opts.Raw {
		fmt.Fprint(c.Stdout, result.Stdout)
		return nil
	}
	if isEmptyAXTree(result.Stdout) {
		if stuck := c.confirmStuckAXTree(ctx, cfg, driver); stuck != nil {
			fields := stuck.fields()
			fields["recovered"] = strconv.FormatBool(recovered)
			return Fail(axTreeStuckCode, fields).Write(c.Stdout)
		}
		return Fail("ui_tree_empty", map[string]string{"driver": driver, "reason": "simulator_accessibility_unavailable", "recovered": strconv.FormatBool(recovered)}).Write(c.Stdout)
	}
	state := c.observeUITree(cfg, result.Stdout, driver, true)
	fields := map[string]string{"driver": driver, "nodes": strconv.Itoa(state.Nodes), "screen": state.Screen}
	if state.ScreenSource != "" {
		fields["screen_source"] = state.ScreenSource
	}
	if state.ScreenSource == "identity_missing" {
		addIdentityMissingNext(fields, described)
	}
	if recovered {
		fields["recovered"] = "true"
	}
	if described.ActiveBundle != "" && described.ActiveBundle != cfg.BundleID {
		fields["active_bundle"] = described.ActiveBundle
		fields["system_source"] = strconv.FormatBool(described.SystemSource)
	}
	agentMode := hasFlag(args, "--agent")
	withFrame := hasFlag(args, "--with-frame")
	if agentMode {
		fields["agent"] = "true"
	}
	if err := c.OK("ui.tree", fields).Write(c.Stdout); err != nil {
		return err
	}
	if agentMode {
		// Agent mode: rank, cap to 40, drop noisy fields. Stays in the
		// same line-oriented shape as the legacy output so existing
		// line-parser agents keep working; only the field set differs.
		agents := AgentTree(state.Elements, AgentTreeOptions{WithFrame: withFrame})
		return writeAgentElementLines(c.Stdout, agents)
	}
	return writeElementLines(c.Stdout, state.Elements)
}

type uiTreeState struct {
	Screen       string
	ScreenSource string
	Driver       string
	Elements     []Element
	Nodes        int
}

// observeUITree extracts the framework-neutral view of `raw` and
// derives a natural screen id from the elements alone. No
// persisted map, no recogniser pipeline — `state.Screen` is either
// the kebab-case form of the shallowest View-suffix root id
// (e.g. `ItemDetailView` → `item-detail-view`) or `"unknown"`. The `cfg`
// argument is kept on the signature so callers don't need to
// thread it conditionally; it's reserved for any future driver-
// specific observation tweaks.
func (c CLI) observeUITree(cfg Config, raw, treeDriver string, _persist bool) uiTreeState {
	state := uiTreeState{
		Driver:   treeDriver,
		Screen:   "unknown",
		Elements: ExtractElements(raw),
	}
	// nodes= reports the elements that are printed, so it matches the lines.
	state.Nodes = len(state.Elements)
	if id, _, ok := explicitScreenIdentity(state.Elements); ok {
		state.Screen = id
		state.ScreenSource = "identity"
	} else {
		state.ScreenSource = "identity_missing"
	}
	return state
}

func addIdentityMissingNext(fields map[string]string, described describedUITree) {
	if described.SystemSource {
		fields["system_overlay"] = "true"
		fields["next"] = "this looks like a system overlay. Cannot add accessibility id from app code. Use --include-system or coordinate taps."
		return
	}
	fields["next"] = "add a stable screen accessibility identifier to the screen root before mapping"
}

func (c CLI) writeUITreeToolError(cfg Config, err error) error {
	fields := treeToolMissingFields(cfg)
	// The router's own error names every driver it considered and why it
	// rejected each one; folding it in is what lets an agent tell "not
	// installed" apart from "installed but its daemon is down".
	if err != nil {
		fields["detail"] = firstLine(err.Error())
	}
	return Fail("tool_missing", fields).Write(c.Stdout)
}

// treeToolMissingFields names each platform's tree driver. The macOS tree
// comes from the host's Accessibility API through cua-driver; axe and idb
// are iOS tools that provide nothing there, and prescribing them sent the
// reader to install exactly the wrong thing.
func treeToolMissingFields(cfg Config) map[string]string {
	if targetKind(cfg) == drivers.KindMac {
		return map[string]string{"tool": "cua-driver", "next": "mav setup --install cua-driver"}
	}
	return map[string]string{"tool": "axe >= 2.0.4", "next": "mav setup --install axe"}
}

func screenConfidence(source string) string {
	switch source {
	case "recognized":
		return "0.80"
	case "inferred":
		return "0.55"
	case "start":
		return "0.40"
	default:
		return "1.00"
	}
}

type describedUITree struct {
	Driver       string
	Result       CommandResult
	ActiveBundle string
	SystemSource bool
}

type readyUITree struct {
	Raw    string
	Driver string
}

// describeUITree reads the screen, or hands back the one already read if
// nothing has happened since. The cache is off unless this invocation turned
// it on (see withTreeCache), so every command that never asked for one reads
// exactly as often as it always did.
func (c CLI) describeUITree(ctx context.Context, cfg Config, prefer string, includeSystem bool) (describedUITree, error) {
	if cached, ok := c.trees.lookup(prefer, includeSystem); ok {
		return cached, nil
	}
	described, err := c.describeUITreeUncached(ctx, cfg, prefer, includeSystem)
	if err == nil {
		c.trees.store(prefer, includeSystem, described)
	}
	return described, err
}

func (c CLI) describeUITreeUncached(ctx context.Context, cfg Config, prefer string, includeSystem bool) (describedUITree, error) {
	if includeSystem {
		if targetKind(cfg) != drivers.KindSim {
			return describedUITree{}, fmt.Errorf("tree_system_unsupported_on_device")
		}
		target := targetFromConfig(cfg)
		baguette, err := baguetteTree(ctx, c.router(), target, true)
		if err == nil {
			return describedUITree{Driver: "baguette", Result: CommandResult{Stdout: baguette}, SystemSource: true}, nil
		}
		if prefer != "auto" {
			return describedUITree{}, err
		}
	}
	target := targetFromConfig(cfg)
	// No per-tool gate: the router decides. Asking first for
	// `hasTool(cfg, "axe")` duplicated the decision outside of it, and that
	// went unnoticed while every target was served by axe. As soon as one
	// appeared that was not (macOS), this `if` sent axe anyway and the tree
	// died asking for a --udid that does not exist. If there is no driver
	// for this capability on this target, ErrNoDriver itself explains it
	// better than a boolean can.
	driver, _, err := c.router().Route(ctx, drivers.CapTreeAX, target, routerPrefer(prefer))
	if err != nil {
		return describedUITree{}, err
	}
	if e := validateContextDriver(driver, target); e != nil {
		return describedUITree{}, e
	}
	treeDriver, ok := driver.(drivers.TreeDriver)
	if !ok {
		return describedUITree{}, fmt.Errorf("tree_tool_missing")
	}
	tree, err := treeDriver.Tree(ctx, target, drivers.TreeSpec{})
	if err != nil {
		return describedUITree{Driver: driver.ID(), Result: CommandResult{Stderr: err.Error(), Err: err}}, nil
	}
	return describedUITree{Driver: driver.ID(), Result: CommandResult{Stdout: string(tree.JSON)}}, nil
}

// describeUITreeAtPoint reads only what is under one coordinate. It is never
// cached and never fills the cache: a point is not a screen, and serving it to
// something that asked for the screen would hand back a tree with one branch
// in it.
func (c CLI) describeUITreeAtPoint(ctx context.Context, cfg Config, prefer string, x, y int) (describedUITree, error) {
	target := targetFromConfig(cfg)
	driver, _, err := c.router().Route(ctx, drivers.CapTreeAX, target, routerPrefer(prefer))
	if err != nil {
		return describedUITree{}, err
	}
	pointDriver, ok := driver.(drivers.PointTreeDriver)
	if !ok {
		return describedUITree{}, fmt.Errorf("point_tree_unsupported")
	}
	tree, err := pointDriver.TreeAtPoint(ctx, target, x, y)
	if err != nil {
		return describedUITree{Driver: driver.ID(), Result: CommandResult{Stderr: err.Error(), Err: err}}, nil
	}
	return describedUITree{Driver: driver.ID(), Result: CommandResult{Stdout: string(tree.JSON)}}, nil
}

func (c CLI) recoverEmptyAXTree(ctx context.Context, cfg Config) error {
	if targetKind(cfg) != drivers.KindSim {
		return fmt.Errorf("device_accessibility_recovery_unavailable")
	}
	if !hasTool(cfg, "xcrun") || cfg.SimulatorUDID == "" {
		return fmt.Errorf("simulator_recovery_unavailable")
	}
	run, _ := c.resolveRun("")
	shutdown := c.Runner.Run(ctx, "xcrun", "simctl", "shutdown", cfg.SimulatorUDID)
	if run.ID != "" {
		appendCommand(run, "xcrun simctl shutdown "+cfg.SimulatorUDID, shutdown)
	}
	boot := c.Runner.Run(ctx, "xcrun", "simctl", "boot", cfg.SimulatorUDID)
	if run.ID != "" {
		appendCommand(run, "xcrun simctl boot "+cfg.SimulatorUDID, boot)
	}
	if boot.Err != nil && !strings.Contains(boot.Stderr, "Unable to boot device in current state") {
		return fmt.Errorf("sim_boot_failed")
	}
	// The shutdown/boot pair above resets the device to portrait; a
	// declaration or screen cache from before it would misdescribe the
	// device recoverEmptyAXTree just rebooted.
	clearDeclaredOrientation(c.Root, cfg.SimulatorUDID)
	clearScreenCache(c.Root, cfg.SimulatorUDID)
	status := c.Runner.Run(ctx, "xcrun", "simctl", "bootstatus", cfg.SimulatorUDID, "-b")
	if run.ID != "" {
		appendCommand(run, "xcrun simctl bootstatus "+cfg.SimulatorUDID+" -b", status)
	}
	if status.Err != nil {
		return fmt.Errorf("sim_bootstatus_failed")
	}
	if run.ID != "" {
		if pid, err := c.startProbeLogs(ctx, cfg, run); err == nil && pid > 0 {
			appendFile(run.LogsPath, fmt.Sprintf("mav restarted probe log capture pid=%d after accessibility recovery\n", pid))
		}
	}
	if cfg.BundleID != "" {
		args := []string{"simctl", "launch", cfg.SimulatorUDID, cfg.BundleID}
		args = append(args, simctlLaunchLanguageArgs(cfg)...)
		launch := c.Runner.Run(ctx, "xcrun", args...)
		if run.ID != "" {
			appendCommand(run, "xcrun "+strings.Join(args, " "), launch)
		}
		if launch.Err != nil {
			return fmt.Errorf("launch_failed")
		}
		time.Sleep(1200 * time.Millisecond)
	}
	return nil
}

func (c CLI) waitForTreeReady(ctx context.Context, cfg Config, timeout time.Duration) (readyUITree, error) {
	deadline := time.Now().Add(timeout)
	recovered := false
	for time.Now().Before(deadline) {
		described, err := c.describeUITree(ctx, cfg, "auto", false)
		if err != nil {
			return readyUITree{}, err
		}
		driver := described.Driver
		result := described.Result
		if result.Err == nil && isEmptyAXTree(result.Stdout) && !recovered {
			_ = c.recoverEmptyAXTree(ctx, cfg)
			recovered = true
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if result.Err == nil && !isEmptyAXTree(result.Stdout) && countTreeNodes(result.Stdout) > 1 && len(ExtractElements(result.Stdout)) > 0 {
			state := c.observeUITree(cfg, result.Stdout, driver, false)
			if state.ScreenSource == "identity_missing" {
				time.Sleep(300 * time.Millisecond)
				continue
			}
			return readyUITree{Raw: result.Stdout, Driver: driver}, nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return readyUITree{}, fmt.Errorf("tree_not_ready")
}

// tapToolMissingFields explains what is missing to be able to tap, and on
// macOS that is NOT the same as on iOS.
//
// The iOS message suggests falling back to coordinates, which there is a
// reasonable workaround. On the Mac it would be the opposite of the right
// advice: tapping by coordinates is exactly the path that can land in
// another application if the window moved. What is missing there is a
// driver that delivers by PID.
// snapshotForVerification reads the tree so it can be compared after an
// action. Returns nil if it cannot be read: verification is an extra, and
// not being able to do it must never turn a correct tap into a failure.
func (c CLI) snapshotForVerification(ctx context.Context, cfg Config) []Element {
	described, err := c.describeUITree(ctx, cfg, "auto", false)
	if err != nil || described.Result.Err != nil {
		return nil
	}
	return ExtractElements(described.Result.Stdout)
}

// verifyTapChangedSomething answers the question mav's evidence layer
// cannot afford to leave unanswered: did the tap do anything?
//
// It exists because a tap can report success having done nothing. AXPress
// returns OK and does nothing on browser-rendered views, and a synthetic
// event can end up in a window that is no longer where it was. Reporting
// "ok" there is worse than failing: the agent keeps building on a screen
// that did not change, and the failure shows up three steps later with no
// apparent relation to the cause.
//
// Returns "changed", "unchanged" or "unknown". CAREFUL with "unchanged": it
// does not always mean the tap failed, some actions legitimately do not
// change the tree, so it is a signal for the reader to weigh, not a
// verdict.
func (c CLI) verifyTapChangedSomething(ctx context.Context, cfg Config, before []Element) string {
	if before == nil {
		return "unknown"
	}
	after := c.snapshotForVerification(ctx, cfg)
	if after == nil {
		return "unknown"
	}
	if screenFingerprint(before) == screenFingerprint(after) {
		return "unchanged"
	}
	return "changed"
}

// screenFingerprint identifies a screen by what is on it, and deliberately
// not by TreeDiff.
//
// TreeDiff answers "what is different", which is a different question and a
// worse instrument for this one: it compares `frame`, and two reads of a
// perfectly still screen disagree there by fractions of a point, so a gesture
// that did nothing comes back `changed`. That is the silent green this
// verification exists to catch, arriving through the check itself. `value` is
// out for the same reason one step louder — a clock, a counter or a spinner
// moves on its own.
//
// Counting nodes is not an option either, measured: 80 nodes before a tap and
// 80 after, with the screen changed from one settings list to another.
// Identity, not arithmetic.
func screenFingerprint(els []Element) string {
	keys := make([]string, 0, len(els))
	for _, el := range els {
		keys = append(keys, el.ID+"\x1f"+el.Label+"\x1f"+el.Role)
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, "\x1e")))
	return hex.EncodeToString(sum[:])
}

// tapToolPresent answers whether ANY tool capable of tapping exists.
//
// It used to ask only for axe, which is never installed on the Mac, so
// `ui tap` failed with tool_missing even with the macOS driver healthy,
// asking for a tool that is no longer the only one serving input there.
func tapToolPresent(caps Capabilities, cfg Config) bool {
	if targetKind(cfg) == drivers.KindMac {
		return caps.Tools["cua-driver"] || caps.Tools["axcli"]
	}
	return caps.Tools["axe"]
}

// swipeToolMissingFields names each platform's scrolling tool. On the Mac
// neither axe nor idb exists, so asking for them sent people to install iOS
// tools that fix nothing.
func swipeToolMissingFields(cfg Config) map[string]string {
	if targetKind(cfg) == drivers.KindMac {
		return map[string]string{"tool": "cua-driver", "next": "mav setup --install cua-driver"}
	}
	return map[string]string{"tool": "axe|idb"}
}

// typeToolMissingFields names each platform's typing tool.
func typeToolMissingFields(cfg Config) map[string]string {
	if targetKind(cfg) == drivers.KindMac {
		return map[string]string{"tool": "cua-driver", "next": "mav setup --install cua-driver"}
	}
	return map[string]string{"tool": "axe", "next": "mav setup --install axe"}
}

// macTime controls the clock on macOS, which is the whole machine's.
//
// It splits from the simtime path on purpose instead of pretending they are
// the same: `freeze` and `scale` do not exist here, a system clock runs and
// cannot be stopped or sped up, and time travel has a different scope.
// Mixing them would have given an API that says yes to things that then do
// not happen.
func (c CLI) macTime(ctx context.Context, _ Config, args []string) error {
	switch args[0] {
	case "status":
		return c.OK("time.status", c.macTimeStatus(ctx)).Write(c.Stdout)
	case "freeze", "scale":
		return Fail("time_control_unsupported_on_macos", map[string]string{
			"command": args[0],
			"why":     "the macOS clock is the machine's; it cannot be frozen or scaled, only moved",
			"next":    "use mav time travel --to TIMESTAMP",
		}).Write(c.Stdout)
	case "reset":
		if !c.macClockAllowed(ctx, args) {
			return c.macClockRefusal().Write(c.Stdout)
		}
		if err := c.macTimeReset(ctx); err != nil {
			return Fail("time_reset_failed", map[string]string{"error": firstLine(err.Error())}).Write(c.Stdout)
		}
		return c.OK("time.reset", c.macTimeStatus(ctx)).Write(c.Stdout)
	case "travel":
		to := flagValue(args[1:], "--to")
		if to == "" {
			return Fail("time_travel_target_missing", map[string]string{"usage": "mav time travel --to 2030-01-01T00:00:00Z"}).Write(c.Stdout)
		}
		at, err := time.Parse(time.RFC3339, to)
		if err != nil {
			return Fail("time_travel_target_invalid", map[string]string{"to": to, "usage": "RFC3339, e.g. 2030-01-01T00:00:00Z"}).Write(c.Stdout)
		}
		if !c.macClockAllowed(ctx, args) {
			return c.macClockRefusal().Write(c.Stdout)
		}
		if err := c.macTimeTravel(ctx, at); err != nil {
			return Fail("time_travel_failed", map[string]string{"error": firstLine(err.Error())}).Write(c.Stdout)
		}
		fields := c.macTimeStatus(ctx)
		fields["to"] = to
		return c.OK("time.travel", fields).Write(c.Stdout)
	default:
		return Fail("time_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

// macClockAllowed keeps the gate closed by default outside a VM.
func (c CLI) macClockAllowed(ctx context.Context, args []string) bool {
	return c.macClockInVM(ctx) || hasFlag(args, "--system-clock")
}

func (c CLI) macClockRefusal() Output {
	return Fail("time_control_needs_system_clock", map[string]string{
		"why":  "on macOS this moves the whole machine's clock, not just the app's",
		"next": "run it inside a macOS VM, or pass --system-clock if you mean the host",
	})
}

// locationUnsupportedFields explains why there is no fake location on
// macOS, instead of leaving a bare "unsupported" that invites an afternoon
// of searching.
//
// Xcode's "Simulate Location" is NOT the debugger's: it travels over the
// DVT channel, which belongs to iOS devices, and does nothing against a
// macOS app. lldb has no equivalent command, and the tools that exist,
// LocationSimulator and company, fake a connected iPhone, not the Mac.
// CoreLocationCLI only reads. All that remains is private locationd API or
// disabled SIP, and neither is a path mav is going to take.
func locationUnsupportedFields(cfg Config) map[string]string {
	if targetKind(cfg) != drivers.KindMac {
		return nil
	}
	return map[string]string{
		"why":  "macOS has no supported way to feed CoreLocation a fake fix; Xcode's Simulate Location is an iOS-device feature and does nothing for a Mac app",
		"next": "run the location-dependent path on a simulator target",
	}
}

func tapToolMissingFields(cfg Config) map[string]string {
	if targetKind(cfg) == drivers.KindMac {
		return map[string]string{
			"tool": "cua-driver",
			"next": "mav setup --install cua-driver; taps on macOS need PID-targeted delivery, coordinates can land on another app",
		}
	}
	return map[string]string{"tool": "axe", "next": "use mav ui tap --x X --y Y when AXe is unavailable"}
}

func (c CLI) uiTap(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "tap", args); handled {
		return err
	}
	selector, selectorErr := selectorFromCLI(args)
	if selectorErr != nil {
		return Fail("selector_invalid", map[string]string{"error": selectorErr.Error()}).Write(c.Stdout)
	}
	id := selector.ID
	text := selector.Text
	value := selector.Value
	x := flagValue(args, "--x")
	y := flagValue(args, "--y")
	prefer, err := c.normalizePreferDriver(opts.PreferDriver)
	if err != nil {
		return Fail("prefer_driver_invalid", map[string]string{"usage": c.preferDriverUsage()}).Write(c.Stdout)
	}
	caps := c.resolveCapabilities(ctx, cfg)
	if !selector.IsZero() {
		fields := map[string]string{}
		command := "mav ui tap"
		if id != "" {
			fields["id"] = id
			command += " --id " + id
		} else if text != "" {
			fields["text"] = text
			command += " --text " + text
		} else {
			fields["value"] = value
			command += " --value " + value
		}
		if !tapToolPresent(caps, cfg) {
			return Fail("tool_missing", tapToolMissingFields(cfg)).Write(c.Stdout)
		}
		if isSimpleSemanticSelector(selector) && value != "" {
			return Fail("tap_target_missing", map[string]string{"usage": "mav ui tap --value VALUE requires another predicate or a stable --id"}).Write(c.Stdout)
		}
		if !isSimpleSemanticSelector(selector) {
			matched, matchErr := c.resolveSelector(ctx, cfg, selector, prefer)
			if matchErr != nil {
				return selectorFail(selector, matched, matchErr).Write(c.Stdout)
			}
			fields["matched_id"] = matched.ID
			fields["matched_text"] = elementText(matched)
			fields["role"] = matched.Role
			// A resolved element is tapped as an element whenever it can be,
			// and only falls back to its centre point when it cannot.
			//
			// This used to go straight to coordinates, which reads as the
			// obvious thing and is measured not to work: on a simpool slot
			// (iPhone 17 Pro / iOS 26.3) `axe tap -x 364 -y 84` reports
			// success and the tree is identical either side, while
			// `axe tap --label Configuración` — which prints that it
			// resolved to *the same point*, (364.0, 84.0) — actually taps.
			// So every advanced selector (--index, --role, --near-text) was
			// silently doing nothing on a simulator while answering ok.
			// A `find` is the exception, and it is the one case where the
			// coordinate is both cheaper and better evidenced than the label.
			//
			// Cheaper because `--text` hands the label back to axe, which
			// resolves the selector by reading the screen again -- a read this
			// call already paid for. Measured on iPhone 17 Pro / iOS 26.3 from
			// a simpool slot, 10 taps each alternated in one batch, clean
			// launch before every tap, all 20 navigated: 786 ms by coordinate
			// against 899 ms by label.
			//
			// Better evidenced because a model-resolved find has just asked
			// the screen what is under this exact point, and been told it is
			// this element. Nothing else in mav taps a coordinate it has
			// confirmed that recently.
			if selector.Find != "" {
				if x, y, ok := TapPoint(matched); ok {
					return c.uiTap(ctx, opts, cfg, append(onlyFastPathArgs(args),
						"--x", strconv.Itoa(x), "--y", strconv.Itoa(y)))
				}
			}
			if id, label, ok := elementTapHandle(matched); ok {
				handleArgs := onlyFastPathArgs(args)
				if id != "" {
					handleArgs = append(handleArgs, "--id", id)
				} else {
					handleArgs = append(handleArgs, "--text", label)
				}
				return c.uiTap(ctx, opts, cfg, handleArgs)
			}
			mx, my, mw, mh, ok := parseElementFrame(matched.Frame)
			if !ok {
				return Fail("selector_frame_missing", selectorDiagnosticFields(selector, matched)).Write(c.Stdout)
			}
			return c.uiTap(ctx, opts, cfg, append(onlyFastPathArgs(args),
				"--x", strconv.Itoa(int(mx+mw/2)), "--y", strconv.Itoa(int(my+mh/2))))
		}
		// On an open foldable the AXe tap lands on the dark cover, so the
		// element is read from the tree, which does describe the inner panel,
		// and its centre goes out through the coordinate path below.
		if c.foldableOpen(cfg) && routerPrefer(prefer) != "" && routerPrefer(prefer) != "axe" {
			matched, matchErr := c.resolveOnOpenFoldable(ctx, cfg, selector, prefer)
			if matchErr != nil {
				return selectorFail(selector, matched, matchErr).Write(c.Stdout)
			}
			if x, y, ok := TapPoint(matched); ok {
				return c.uiTap(ctx, opts, cfg, append(onlyFastPathArgs(args),
					"--x", strconv.Itoa(x), "--y", strconv.Itoa(y)))
			}
		}
		target := targetFromConfig(cfg)
		driver, _, err := c.router().Route(ctx, drivers.CapSemanticTap, target, routerPrefer(prefer))
		if err != nil {
			return Fail("tool_missing", tapToolMissingFields(cfg)).Write(c.Stdout)
		}
		td, ok := driver.(drivers.TapDriver)
		if !ok {
			return Fail("tool_missing", map[string]string{"tool": "axe"}).Write(c.Stdout)
		}
		// The BEFORE tree is only read when verification is requested,
		// because reading it costs seconds and this is the hot loop.
		verify := hasFlag(args, "--verify")
		var before []Element
		if verify {
			before = c.snapshotForVerification(ctx, cfg)
		}
		_, tapErr := td.Tap(ctx, target, drivers.TapSpec{Selector: drivers.ElementSelector{ID: id, Text: text, Value: value}})
		result := CommandResult{}
		if tapErr != nil {
			if driver.ID() == "axe" {
				if e := c.tapCoincidentMatches(ctx, opts, cfg, args, selector, prefer, tapErr); e != errSelectorTreeFallbackUnavailable {
					return e
				}
				// A control of a web page or sign-in sheet is not in the tree.
				webFields, handled, webErr := c.webTapFallback(ctx, cfg, selectorTapAutomation(id, text, value), tapErr)
				if !handled {
					return c.automationFailure(tapErr)
				}
				if webFields == nil {
					return webErr
				}
				for k, v := range webFields {
					fields[k] = v
				}
				if verify {
					// The tree compared by --verify cannot see the page the
					// tap acted on, so it would read unchanged either way.
					fields["verified"] = "unavailable"
				}
				c.appendCurrentCommand(command, result)
				return c.writeFastPathResult(ctx, cfg, args, "ui.tap", fields)
			}
			result = CommandResult{Stderr: tapErr.Error(), Err: tapErr}
			// The tree is the other way to reach the same element, and it
			// keeps working when the tool's own selector resolution does
			// not -- AXe below 1.7.0 cannot decode a tree that carries a
			// numeric AXValue (a slider), so every selector tap on such a
			// screen dies with a Swift decoding error while `mav ui tree`
			// lists the element perfectly. Retry through coordinates
			// before calling the tap failed.
			if fallbackErr := c.tapSelectorViaTree(ctx, opts, cfg, args, selector, prefer, result.Stderr); fallbackErr != errSelectorTreeFallbackUnavailable {
				return fallbackErr
			}
			diagnosticFields, hasTextDiagnostic := c.diagnoseTextTapFailure(ctx, cfg, text, result.Stderr)
			if hasTextDiagnostic {
				return Fail("ui_tap_text_no_label_match", diagnosticFields).Write(c.Stdout)
			}
			tapFields := map[string]string{"stderr": firstLine(result.Stderr)}
			if strings.Contains(result.Stderr, "is outside the display's point bounds") {
				tapFields["next"] = "the tree frame is in a different orientation than the lit display (an open iPhone Duo is landscape); run `mav ui orientation landscape-left|landscape-right`, then repeat"
				return Fail("ui_tap_outside_display", tapFields).Write(c.Stdout)
			}
			// An ambiguous locator is not a tap failure: the selector
			// describes several things and the tool refuses to choose on
			// its own, which is correct. But the message is the tool's and
			// does not say what to do, so the agent is left staring.
			if strings.Contains(result.Stderr, "must be unique") {
				tapFields["next"] = "the selector matches more than one element; add --index N to pick one (0-based, in tree order), or use --id, --role, --near-text, or a longer --text -- a label the screen repeats verbatim has no longer spelling, so --index is the answer there"
			}
			return Fail("ui_tap_failed", tapFields).Write(c.Stdout)
		}
		fields["driver"] = driver.ID()
		if verify {
			fields["verified"] = c.verifyTapChangedSomething(ctx, cfg, before)
			if fields["verified"] == "unchanged" {
				c.shadowedInputNext(ctx, cfg, fields)
			}
		}
		c.appendCurrentCommand(command, result)
		return c.writeFastPathResult(ctx, cfg, args, "ui.tap", fields)
	}
	if x != "" && y != "" {
		if !caps.CoordinateTap {
			// tapToolMissingFields keeps the guidance per platform: on a mac
			// the coordinate tap comes from cua-driver, not idb.
			fields := tapToolMissingFields(cfg)
			if targetKind(cfg) != drivers.KindMac {
				fields = map[string]string{"tool": "idb"}
				// Asked for here rather than on every command: this is the
				// only tap path that prints it, and it only runs when the
				// tap has already failed for want of a driver.
				if _, next := c.ResolveIDBIssue(ctx); next != "" {
					fields["next"] = next
				}
			}
			return Fail("tool_missing", c.withFallbackFields(fields)).Write(c.Stdout)
		}
		xi, _ := strconv.Atoi(x)
		yi, _ := strconv.Atoi(y)
		target := targetFromConfig(cfg)
		// CapCoordTap: on sim axe/baguette/idb tie at cost 50 and the ID
		// tiebreak would give axe, not idb; without this prefer the output's
		// driver= would change. The prefer is iOS-only: idb provides nothing
		// on a mac, and hard-preferring it there made the router reject the
		// healthy mac driver and every coordinate tap die tool_missing.
		// axe, not idb, and this is the fix rather than a preference.
		//
		// idb's tap goes out through FBSimulator's tapAt, which drops the
		// touch and exits 0 regardless: measured 4 of 6 at one point against
		// 6 of 6 for the same point through AXe's physical touch down/up, on
		// one slot, from a clean launch each time. The semantic path was
		// pinned to physical this morning for exactly that reason; the
		// coordinate path kept the flaky transport only because this line
		// sent it to idb before the router could pick.
		coordPrefer := "axe"
		if targetKind(cfg) == drivers.KindMac {
			coordPrefer = ""
		}
		// Measured on iPhone Duo / iOS 27.1, open flat, tapping Settings'
		// Accessibility row from a clean launch: idb 1.6.4 navigated 2 of 2;
		// AXe (physical), AXe by label and baguette 0.2.1 delivered 0 of 4,
		// all reporting success. They send to the cover's digitizer.

		coordMissing := func() map[string]string {
			if targetKind(cfg) == drivers.KindMac {
				return tapToolMissingFields(cfg)
			}
			return map[string]string{"tool": "idb"}
		}
		driver, _, err := c.router().Route(ctx, drivers.CapCoordTap, target, coordPrefer)
		if err != nil {
			return Fail("tool_missing", c.withFallbackFields(coordMissing())).Write(c.Stdout)
		}
		td, ok := driver.(drivers.TapDriver)
		if !ok {
			return Fail("tool_missing", c.withFallbackFields(coordMissing())).Write(c.Stdout)
		}
		// Measured on 2026-09-19, iPhone 17 Pro / iOS 26.3 on a simpool slot:
		// EVERY coordinate tap available here delivers nothing while
		// reporting success. `axe tap -x -y` prints "✓ Tap at (364.0, 84.0)
		// completed successfully" and the tree is byte-identical before and
		// after, on two different targets; idb's own CLI cannot even reach
		// its companion. Semantic taps through AX actions work on the same
		// screen in the same second, so the point was not wrong — the HID
		// path is. mav printed `ok` for all of it.
		//
		// The obvious fix — verify every coordinate tap — is not taken here,
		// and deliberately: it costs a tree read per tap (323-537 ms
		// measured) and the hot loop is guaranteed not to read one, which
		// several tests hold mav to. So the default stays fast and stops
		// implying delivery instead: without --verify the result now says
		// `delivered=unconfirmed` in as many words. Whether that trade is
		// right is a decision for a person, not for this function.
		verify := hasFlag(args, "--verify")
		var before []Element
		if verify {
			before = c.snapshotForVerification(ctx, cfg)
		}
		hid := hidResult{X: xi, Y: yi}
		if driver.ID() != "axe" {
			hid = c.hidPoint(ctx, cfg, xi, yi)
		}
		hidX, hidY, rotation, detectedAngle := hid.X, hid.Y, hid.Rotation, hid.Detected
		if rotation != 0 && treeShapeContradictsRotation(before, rotation) {
			// The screen cache only re-probes on an angle change, so a
			// foreground app that went portrait-shaped under the same angle
			// still gets its taps rotated off a cache hit. The --verify
			// snapshot was just read anyway; when its screen extent
			// contradicts the applied rotation, the transform was into the
			// wrong space, so the tap goes out raw and the angle is
			// surfaced as rotation_unavailable instead of a confident
			// rotation= pointing 100pt away.
			hidX, hidY, rotation = xi, yi, 0
			hid = hidResult{X: xi, Y: yi, Detected: detectedAngle, Source: hid.Source}
		}
		// A landscape tree with nothing claiming a rotation is a simulator
		// something other than Simulator.app turned. MAV cannot tell the two
		// landscapes apart from the shape alone, so it says so rather than
		// guessing -- but only when a tree was already read for another
		// reason, because reading one per tap would cost seconds in the hot
		// loop.
		unknownLandscape := detectedAngle == 0 && len(before) > 0 && treeIsLandscape(before)
		tapErr := error(nil)
		_, tapErr = td.Tap(ctx, target, drivers.TapSpec{X: hidX, Y: hidY})
		result := CommandResult{}
		if tapErr != nil {
			if driver.ID() == "axe" {
				return c.automationFailure(tapErr)
			}
			result = CommandResult{Stderr: tapErr.Error(), Err: tapErr}
			// No ambiguous-locator hint here: this branch dispatches a
			// point, never a selector, so the tool has nothing to call
			// ambiguous. The hint lives in the semantic branch, which is
			// the only one that can produce that message.
			tapFields := map[string]string{"stderr": firstLine(result.Stderr)}
			return Fail("ui_tap_failed", c.withFallbackFields(tapFields)).Write(c.Stdout)
		}
		c.appendCurrentCommand("mav ui tap --x "+x+" --y "+y, result)
		coordFields := map[string]string{"x": x, "y": y, "driver": driver.ID(), "route_recorded": "false"}
		hid.X, hid.Y, hid.Rotation = hidX, hidY, rotation
		addRotationFields(coordFields, hid)
		if unknownLandscape {
			addUnknownLandscapeFields(coordFields)
		}
		if verify {
			effect := c.verifyTapChangedSomething(ctx, cfg, before)
			coordFields["verified"] = effect
			// `unchanged` after a tap the driver called a success is the
			// signature of the HID path swallowing it. Naming it here is the
			// difference between a caller retrying blind and a caller
			// switching to a selector, which does work.
			if effect == "unchanged" {
				coordFields["next"] = "the driver reported the tap and the screen did not change; on a simulator the coordinate path can swallow it silently — tap the element by selector (`mav ui tap --text ...`) rather than by point"
				c.shadowedInputNext(ctx, cfg, coordFields)
			}
		} else {
			// `ok` on this line means the driver accepted the point, and on
			// a simulator that has been measured to mean nothing at all.
			// Saying so costs a word and stops the caller reading delivery
			// into a line that never promised it.
			coordFields["delivered"] = "unconfirmed"
			coordFields["next"] = "the driver accepted the point; nothing here says the app received it — simulator coordinate taps have been measured reporting success and delivering nothing. Pass --verify, or tap by selector (`mav ui tap --text ...`), which goes through a path that works"
		}
		coordFields = c.withFallbackFields(coordFields)
		return c.writeFastPathResult(ctx, cfg, args, "ui.tap", coordFields)
	}
	return Fail("tap_target_missing", map[string]string{"usage": "mav ui tap --id ID | --x X --y Y | --text TEXT"}).Write(c.Stdout)
}

// errSelectorTreeFallbackUnavailable says the tree could not resolve the
// selector either, so the caller should report its own diagnosis of the
// original failure instead of this one.
var errSelectorTreeFallbackUnavailable = errors.New("selector_tree_fallback_unavailable")

// tapSelectorViaTree taps the element a selector names by reading it out of
// the accessibility tree and tapping the centre of its frame. It is the same
// route mav already takes for compound selectors; the semantic path only
// exists because the tool can reach a few elements the tree does not expose
// (SwiftUI TabView items, for one), so this runs as a retry rather than as a
// replacement.
func (c CLI) tapSelectorViaTree(ctx context.Context, opts GlobalOptions, cfg Config, args []string, selector Selector, prefer string, reason string) error {
	// Without a coordinate driver the recursive uiTap call below cannot run
	// at all, and it would report ITS OWN tool_missing (already written to
	// stdout) instead of leaving the caller's original diagnosis in place --
	// so bail before dispatching, not after.
	if !c.resolveCapabilities(ctx, cfg).CoordinateTap {
		return errSelectorTreeFallbackUnavailable
	}
	matched, matchErr := c.resolveSelector(ctx, cfg, selector, prefer)
	if matchErr != nil {
		return errSelectorTreeFallbackUnavailable
	}
	mx, my, mw, mh, ok := parseElementFrame(matched.Frame)
	if !ok || mw <= 0 || mh <= 0 {
		return errSelectorTreeFallbackUnavailable
	}
	fallback := map[string]string{
		"selector_via":   "tree",
		"selector_error": firstLine(reason),
		"matched_id":     matched.ID,
		"matched_text":   elementText(matched),
		"role":           matched.Role,
	}
	if strings.Contains(reason, "DecodingError") {
		fallback["next"] = "the installed axe cannot resolve selectors on this screen; brew upgrade cameroncooke/axe/axe (fixed in 1.7.0)"
	}
	if c.tapFallbackSink != nil {
		*c.tapFallbackSink = fallback
	}
	return c.withTapFallback(fallback).uiTap(ctx, opts, cfg, append(onlyFastPathArgs(args),
		"--x", strconv.Itoa(int(mx+mw/2)), "--y", strconv.Itoa(int(my+mh/2))))
}

// coincidentTapPoint answers whether a selector AXe refused as ambiguous names
// one control on screen: structural ancestors repeat an innermost button's id
// and contain its frame. A fresh ordinary tree read is not atomic admission;
// selected input must keep AXe's original refusal instead of losing its binding.
func (c CLI) coincidentTapPoint(ctx context.Context, cfg Config, prefer string, selector Selector, tapErr error) (map[string]string, int, int, bool) {
	var native *drivers.DriverError
	if contextRequested(cfg.InputContext) || !errors.As(tapErr, &native) || native.Code != "ambiguousElement" || native.Delivery != drivers.DeliveryNotSent {
		return nil, 0, 0, false
	}
	// Do not reuse a prior flow read or switch the coordinate source to another driver.
	described, err := c.describeUITreeUncached(ctx, cfg, "axe", false)
	if err != nil || described.Result.Err != nil {
		return nil, 0, 0, false
	}
	elements := ExtractElements(described.Result.Stdout)
	matches, err := MatchElements(elements, selector)
	if err != nil || len(matches) < 2 {
		return nil, 0, 0, false
	}
	type framed struct {
		el         Element
		index      int
		x, y, w, h float64
	}
	chain := make([]framed, 0, len(matches))
	for _, m := range matches {
		if !isOfferableState(m) {
			return nil, 0, 0, false
		}
		index := -1
		for i, el := range elements {
			if el == m {
				index = i
				break
			}
		}
		x, y, w, h, ok := parseElementFrame(m.Frame)
		if index < 0 || !ok || w <= 0 || h <= 0 {
			return nil, 0, 0, false
		}
		chain = append(chain, framed{m, index, x, y, w, h})
	}
	// Matching nodes are in pre-order. Geometry alone cannot distinguish two
	// independent controls that happen to overlap, even with complete containment.
	const tolerance = 0.5
	for i := 1; i < len(chain); i++ {
		outer, inner := chain[i-1], chain[i]
		switch normalizedRole(outer.el.Role) {
		case "group", "other", "container", "view", "navigationbar", "toolbar":
		default:
			return nil, 0, 0, false
		}
		if inner.index <= outer.index || inner.el.Depth <= outer.el.Depth {
			return nil, 0, 0, false
		}
		for _, between := range elements[outer.index+1 : inner.index] {
			if between.Depth <= outer.el.Depth {
				return nil, 0, 0, false
			}
		}
		if inner.x < outer.x-tolerance || inner.y < outer.y-tolerance ||
			inner.x+inner.w > outer.x+outer.w+tolerance || inner.y+inner.h > outer.y+outer.h+tolerance {
			return nil, 0, 0, false
		}
	}
	target := chain[len(chain)-1]
	if normalizedRole(target.el.Role) != "button" || ctx.Err() != nil {
		return nil, 0, 0, false
	}
	// State can be inherited from an ancestor with a different identifier.
	// Follow only the target's ancestry, not unrelated preceding siblings.
	ancestors := []Element{}
	for _, el := range elements[:target.index+1] {
		for len(ancestors) > 0 && ancestors[len(ancestors)-1].Depth >= el.Depth {
			ancestors = ancestors[:len(ancestors)-1]
		}
		ancestors = append(ancestors, el)
	}
	for _, ancestor := range ancestors {
		if !isOfferableState(ancestor) {
			return nil, 0, 0, false
		}
	}
	fields := map[string]string{
		"selector_via":   "tree",
		"selector_error": firstLine(tapErr.Error()),
		"matched_id":     target.el.ID,
		"matched_text":   elementText(target.el),
		"matches":        strconv.Itoa(len(matches)),
		"nested":         "true",
	}
	return fields, int(target.x + target.w/2), int(target.y + target.h/2), true
}

// tapCoincidentMatches is coincidentTapPoint for the CLI tap path.
func (c CLI) tapCoincidentMatches(ctx context.Context, opts GlobalOptions, cfg Config, args []string, selector Selector, prefer string, tapErr error) error {
	if !c.resolveCapabilities(ctx, cfg).CoordinateTap {
		return errSelectorTreeFallbackUnavailable
	}
	fallback, x, y, ok := c.coincidentTapPoint(ctx, cfg, prefer, selector, tapErr)
	if !ok {
		return errSelectorTreeFallbackUnavailable
	}
	if c.tapFallbackSink != nil {
		*c.tapFallbackSink = fallback
	}
	return c.withTapFallback(fallback).uiTap(ctx, opts, cfg, append(onlyFastPathArgs(args),
		"--x", strconv.Itoa(x), "--y", strconv.Itoa(y)))
}

// elementTapHandle is the name an already-resolved element can be tapped by,
// or ok=false when it has none and only its centre point is left.
//
// Label before id, which is the opposite of what reads right, and the order
// is measured rather than reasoned: iOS mirrors a row's id onto its container
// and its control, so `--id home_settings_button` comes back
// "Multiple (2) accessibility elements matched" and is refused, while
// `--text Configuración` taps it. An id that is duplicated is not more
// specific, it is unusable.
//
// Neither is guaranteed unique — a list repeats its labels too — and that is
// fine here: an ambiguous selector fails loudly and lands in the existing tree
// fallback, which is a better outcome than a point tap that reports success
// and does nothing.
func elementTapHandle(el Element) (id, label string, ok bool) {
	if strings.TrimSpace(el.Label) != "" {
		return "", el.Label, true
	}
	if strings.TrimSpace(el.ID) != "" {
		return el.ID, "", true
	}
	return "", "", false
}

func isSimpleSemanticSelector(selector Selector) bool {
	copy := selector
	copy.ID, copy.Text, copy.Value = "", "", ""
	return copy.IsZero()
}

func selectorDiagnosticFields(selector Selector, matched Element) map[string]string {
	fields := map[string]string{}
	if selector.ID != "" {
		fields["id"] = selector.ID
	}
	if selector.Text != "" {
		fields["text"] = selector.Text
	}
	if selector.TextContains != "" {
		fields["text_contains"] = selector.TextContains
	}
	if selector.Role != "" {
		fields["role"] = selector.Role
	}
	if matched.ID != "" {
		fields["candidate_id"] = matched.ID
	}
	return fields
}

func (c CLI) resolveSelector(ctx context.Context, cfg Config, selector Selector, prefer string) (Element, error) {
	// A selector carrying words is resolved by asking, not by matching, and
	// this is the single place both halves of mav come through: every command
	// that resolves a selector against the tree - tap, type, longPress,
	// toggle - gets `find`, and the guard that goes with it, without being
	// touched one by one.
	if selector.Find != "" {
		return c.resolveFindForAction(ctx, cfg, selector, prefer)
	}
	described, err := c.describeUITree(ctx, cfg, prefer, false)
	if err != nil || described.Result.Err != nil {
		return Element{}, fmt.Errorf("tree_failed")
	}
	elements := ExtractElements(described.Result.Stdout)
	matches, err := MatchElements(elements, selector)
	if err != nil {
		return Element{}, err
	}
	if len(matches) == 0 {
		return Element{}, fmt.Errorf("selector_not_found")
	}
	if len(matches) > 1 {
		return matches[0], &ambiguousSelectorError{matches: len(matches)}
	}
	return matches[0], nil
}

// ambiguousSelectorError is "this selector describes several things and mav
// will not choose for you", carrying how many. It spells its Error() as the
// bare code on purpose: the call sites pass matchErr.Error() straight to
// Fail, so the code on the wire is unchanged and only the remediation is
// new.
type ambiguousSelectorError struct{ matches int }

func (e *ambiguousSelectorError) Error() string { return "selector_ambiguous" }

// selectorFail is the one shape every "the selector did not resolve to
// exactly one element" answer takes: the code on the wire, the predicates
// that were asked for, and -- when the reason is ambiguity -- how many
// things matched and how to choose between them.
func selectorFail(selector Selector, matched Element, err error) Output {
	fields := selectorDiagnosticFields(selector, matched)
	addSelectorAmbiguousNext(fields, err)
	// A find that did not answer carries its own why - abstained, vetoed, no
	// key - and the code alone (find_abstained) does not say which.
	var findErr *findSelectorError
	if errors.As(err, &findErr) {
		for key, value := range findErr.Fields() {
			if fields[key] == "" {
				fields[key] = value
			}
		}
	}
	return Fail(err.Error(), fields)
}

// addSelectorAmbiguousNext attaches the way out of selector_ambiguous.
//
// Refusing to choose between several matches is right. Refusing without
// saying what to do next is what stalled four separate agents in one day on
// the same screen: iOS Settings lists "Pantalla y tamaño del texto" four
// times, so the advice the axe-side refusal carries -- use --id, or a longer
// --text -- has no answer there. There is no longer spelling of a label that
// is identical four times, and the cells expose no id. `--index` has existed
// the whole time and nothing pointed at it.
func addSelectorAmbiguousNext(fields map[string]string, err error) {
	var ambiguous *ambiguousSelectorError
	if !errors.As(err, &ambiguous) {
		return
	}
	if fields == nil {
		return
	}
	fields["matches"] = strconv.Itoa(ambiguous.matches)
	if _, ok := fields["next"]; ok {
		return
	}
	fields["next"] = fmt.Sprintf("the selector matches %d elements; add --index N to pick one (0-based, in tree order) after checking mav ui tree, or narrow it with --id, --role or --near-text", ambiguous.matches)
}

func fastPathArgs(args []string) []string {
	out := make([]string, 0, len(args))
	skipNext := false
	for i, arg := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(arg, "--wait-") || arg == "--observe" {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				skipNext = true
			}
			continue
		}
		out = append(out, arg)
	}
	return out
}

func onlyFastPathArgs(args []string) []string {
	out := []string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		// --verify is kept: the fallback to coordinates is exactly the path
		// most likely to tap the wrong place, so losing verification there
		// would be losing it where it is needed most.
		if !strings.HasPrefix(arg, "--wait-") && arg != "--observe" && arg != "--verify" {
			continue
		}
		out = append(out, arg)
		if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
			out = append(out, args[i+1])
			i++
		}
	}
	return out
}

func (c CLI) writeFastPathResult(ctx context.Context, cfg Config, args []string, command string, fields map[string]string) error {
	postInputFailure := func(code string, fields map[string]string) Output {
		if fields == nil {
			fields = map[string]string{}
		}
		fields["delivery"] = "sent"
		fields["retry"] = "unsafe"
		return Fail(code, fields)
	}

	waitID := flagValue(args, "--wait-id")
	waitText := flagValue(args, "--wait-text")
	waitValue := flagValue(args, "--wait-value")
	waitChanged := flagValue(args, "--wait-changed-from")
	waitStable := hasFlag(args, "--wait-stable")
	observe := flagValue(args, "--observe")
	if observe == "" {
		observe = "none"
	}
	switch observe {
	case "none", "agent", "tree", "delta":
	default:
		return postInputFailure("observe_invalid", map[string]string{"observe": observe}).Write(c.Stdout)
	}
	timeout := parseFlowDuration(flagValue(args, "--wait-timeout"), 5*time.Second)
	if timeout <= 0 {
		return postInputFailure("wait_timeout_invalid", nil).Write(c.Stdout)
	}
	if waitID != "" || waitText != "" || waitValue != "" || waitChanged != "" || waitStable {
		deadline := time.Now().Add(timeout)
		var lastHash string
		var lastElements []Element
		stableCount := 0
		for {
			if waitChanged != "" {
				ok, err := c.screenshotChangedFrom(ctx, waitChanged)
				if err == nil && ok {
					break
				}
			} else {
				described, err := c.describeUITree(ctx, cfg, "auto", false)
				if err == nil && described.Result.Err == nil {
					elements := ExtractElements(described.Result.Stdout)
					lastElements = elements
					if waitStable {
						hash := hashElements(elements)
						if hash == lastHash && hash != "" {
							stableCount++
						} else {
							stableCount = 0
							lastHash = hash
						}
						if stableCount >= 1 {
							break
						}
					} else if flowConditionMatchesElements(elements, FlowCondition{ID: waitID, Text: waitText, Value: waitValue}) {
						break
					}
				}
			}
			if time.Now().After(deadline) {
				diagnostics := map[string]string{"action": command, "timeout": timeout.String()}
				if path := c.captureFastPathFailure(ctx, cfg); path != "" {
					diagnostics["screenshot"] = path
				}
				if len(lastElements) > 0 {
					if run, runErr := c.currentOrNewRun(); runErr == nil {
						treePath := filepath.Join(run.Dir, "failure-fast-path-tree.json")
						data, _ := json.MarshalIndent(lastElements, "", "  ")
						_ = os.WriteFile(treePath, data, 0o644)
						diagnostics["tree"] = treePath
					}
					var candidates []string
					for _, element := range AgentTree(lastElements, AgentTreeOptions{}) {
						if text := firstNonEmpty(element.ID, element.Label, element.Title); text != "" {
							candidates = append(candidates, text)
						}
						if len(candidates) == 5 {
							break
						}
					}
					diagnostics["candidates"] = strings.Join(candidates, ",")
				}
				if len(lastElements) == 0 {
					if stuck := c.diagnoseStuckAXTree(ctx, cfg); stuck != nil {
						return postInputFailure(axTreeStuckCode, mergeAXTreeStuckFields(diagnostics, stuck)).Write(c.Stdout)
					}
				}
				return postInputFailure("wait_timeout", diagnostics).Write(c.Stdout)
			}
			time.Sleep(200 * time.Millisecond)
		}
		fields["wait"] = "ok"
		fields["wait_timeout"] = timeout.String()
	}
	if observe == "none" {
		return c.OK(command, fields).Write(c.Stdout)
	}
	described, err := c.describeUITree(ctx, cfg, "auto", false)
	if err != nil || described.Result.Err != nil {
		return postInputFailure("tree_failed", fields).Write(c.Stdout)
	}
	elements := ExtractElements(described.Result.Stdout)
	fields["observe"] = observe
	fields["nodes"] = strconv.Itoa(len(elements))
	if err := c.OK(command, fields).Write(c.Stdout); err != nil {
		return err
	}
	switch observe {
	case "agent":
		return writeAgentElementLines(c.Stdout, AgentTree(elements, AgentTreeOptions{}))
	case "tree":
		// Compact caps at 80 and writeElementLines warns above 80, so handing
		// it the already-capped list made its `node_more` line unreachable: on
		// a 202-node screen more than half went missing without a word. The
		// full list goes in, the printer still prints 80, and now it says so.
		return writeElementLines(c.Stdout, elements)
	case "delta":
		run, _ := c.resolveRun("")
		previous := loadFastPathTree(run)
		delta := TreeDiff(previous, elements)
		data, _ := json.Marshal(delta)
		_, err := fmt.Fprintf(c.Stdout, "tree_delta json=%s\n", quoteIfNeeded(string(data)))
		if run.Dir != "" {
			_ = saveFastPathTree(run, elements)
		}
		return err
	}
	return nil
}

func hashElements(elements []Element) string {
	data, _ := json.Marshal(elements)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c CLI) captureFastPathFailure(ctx context.Context, cfg Config) string {
	run, err := c.currentOrNewRun()
	if err != nil {
		return ""
	}
	path := filepath.Join(run.Dir, "failure-fast-path.png")
	result, err := c.captureScreenshot(ctx, cfg, path)
	if err != nil || result.Err != nil {
		return ""
	}
	return path
}

func loadFastPathTree(run RunState) []Element {
	if run.Dir == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(run.Dir, "fast-path-tree.json"))
	if err != nil {
		return nil
	}
	var elements []Element
	_ = json.Unmarshal(data, &elements)
	return elements
}

func saveFastPathTree(run RunState, elements []Element) error {
	data, err := json.Marshal(elements)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(run.Dir, "fast-path-tree.json"), data, 0o644)
}

func (c CLI) diagnoseTextTapFailure(ctx context.Context, cfg Config, text, stderr string) (map[string]string, bool) {
	if text == "" {
		return nil, false
	}
	target := targetFromConfig(cfg)
	driver, _, err := c.router().Route(ctx, drivers.CapTreeAX, target, "")
	if err != nil {
		return nil, false
	}
	treeDriver, ok := driver.(drivers.TreeDriver)
	if !ok {
		return nil, false
	}
	tree, err := treeDriver.Tree(ctx, target, drivers.TreeSpec{})
	if err != nil {
		return nil, false
	}
	labelMatches := 0
	valueMatches := 0
	for _, el := range ExtractElements(string(tree.JSON)) {
		if el.Label == text {
			labelMatches++
		}
		if el.Value == text {
			valueMatches++
		}
	}
	if valueMatches == 0 || labelMatches > 0 {
		return nil, false
	}
	fields := map[string]string{
		"text":          text,
		"matched_value": strconv.Itoa(valueMatches),
		"matched_label": strconv.Itoa(labelMatches),
		"next":          "--text matched AXValue but not AXLabel; prefer --id or tap coordinates from a capture",
	}
	if line := firstLine(stderr); line != "" {
		fields["stderr"] = line
	}
	return fields, true
}

func (c CLI) appendCurrentCommand(command string, result CommandResult) {
	run, err := c.resolveRun("")
	if err == nil && run.ID != "" {
		appendCommand(run, command, result)
	}
}

func (c CLI) uiType(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	args, delayValue, delayPresent := splitTypeDelayFlag(args)
	var delayPerChar time.Duration
	if delayPresent {
		parsed, delayErr := parseTypeDelay(delayValue)
		if delayErr != nil {
			return Fail("type_delay_invalid", map[string]string{"error": delayErr.Error(), "usage": typeDelayFlag + " 100ms"}).Write(c.Stdout)
		}
		delayPerChar = parsed
	}
	if hasFlag(args, "--spec") || hasFlag(args, "--stdin") || hasFlag(args, "--file") {
		if delayPresent {
			return Fail("type_delay_invalid", map[string]string{"error": typeDelayFlag + " applies to TEXT given on the command line, not to --spec, --stdin or --file"}).Write(c.Stdout)
		}
		if handled, e := c.tryNativeUI(ctx, opts, cfg, "type", args); handled {
			return e
		}
	}
	if len(args) == 0 {
		return Fail("type_text_missing", nil).Write(c.Stdout)
	}
	_, err := c.normalizePreferDriver(opts.PreferDriver)
	if err != nil {
		return Fail("prefer_driver_invalid", map[string]string{"usage": c.preferDriverUsage()}).Write(c.Stdout)
	}
	selector, selectorErr := selectorFromCLI(args)
	if selectorErr != nil {
		return Fail("selector_invalid", map[string]string{"error": selectorErr.Error()}).Write(c.Stdout)
	}
	textArgs := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "--wait-") || args[i] == "--observe" || isSelectorCLIFlag(args[i]) {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				i++
			}
			continue
		}
		textArgs = append(textArgs, args[i])
	}
	text := strings.Join(textArgs, " ")
	if text == "" {
		return Fail("type_text_missing", nil).Write(c.Stdout)
	}
	if !selector.IsZero() {
		var tapOutput bytes.Buffer
		if err := c.withStdout(&tapOutput).uiTap(ctx, opts, cfg, selectorCLIArgs(selector)); err != nil || strings.HasPrefix(strings.TrimSpace(tapOutput.String()), "fail ") {
			return Fail("ui_type_target_failed", map[string]string{"result": firstLine(tapOutput.String())}).Write(c.Stdout)
		}
	}
	target := targetFromConfig(cfg)
	// CapType: axe wins the cost tiebreak anyway, but without this prefer
	// the router would also probe baguette, whose Probe runs a real
	// subprocess (`baguette list --json`) on every `mav ui type`.
	// The prefer is only named where axe is the canonical one. On macOS
	// forcing it shut out the driver that does know how to type there, and
	// the error ended up asking to install an iOS tool.
	typePrefer := "axe"
	if targetKind(cfg) == drivers.KindMac {
		typePrefer = ""
	}
	driver, _, err := c.router().Route(ctx, drivers.CapType, target, typePrefer)
	if err != nil {
		return Fail("tool_missing", typeToolMissingFields(cfg)).Write(c.Stdout)
	}
	td, ok := driver.(drivers.TypeDriver)
	if !ok {
		return Fail("tool_missing", map[string]string{"tool": "axe"}).Write(c.Stdout)
	}
	spec := drivers.TextSpec{Text: text, Selector: drivers.ElementSelector{ID: selector.ID}}
	charsSent := len(text)
	if delayPerChar > 0 {
		sent, typeErr := typeWithDelay(ctx, td, target, spec, delayPerChar, sleepContext)
		if typeErr != nil {
			if driver.ID() == "axe" {
				return c.automationFailure(typeErr)
			}
			return Fail("ui_type_failed", map[string]string{"stderr": firstLine(typeErr.Error()), "chars_sent": strconv.Itoa(sent)}).Write(c.Stdout)
		}
		charsSent = sent
	} else if err := td.Type(ctx, target, spec); err != nil {
		if driver.ID() == "axe" {
			return c.automationFailure(err)
		}
		return Fail("ui_type_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	fields := map[string]string{
		"chars":      strconv.Itoa(len(text)),
		"chars_sent": strconv.Itoa(charsSent),
		"driver":     driver.ID(),
	}
	if delayPerChar > 0 {
		fields["delay_per_char"] = delayPerChar.String()
	}
	return c.writeFastPathResult(ctx, cfg, args, "ui.type", fields)
}

// isSelectorCLIFlag names every flag that describes WHERE, so `mav ui type`
// can tell the target apart from the characters to type. Anything missing from
// this list is typed into the field: `--find` was, from v0.26.0 until this
// commit, and a flow step
//
//   - type: { where: { find: "the search field" }, text: "Kitchen" }
//
// left the field reading `Kitchen --find the search field` while the step
// reported ok. Measured on a simpool slot, read back out of the tree as
// value="Kitchen ”find the search field in the bottom toolbar". The same step
// with a structural `where` was right, which is why this looked like `find`
// being broken for `type` and fine for `tap` - `tap` never splits its args
// into a target and a payload, so it never asks this question.
//
// Keep it in step with selectorCLIArgs: every flag that function can emit has
// to be answered here.
func isSelectorCLIFlag(value string) bool {
	switch value {
	case "--id", "--text", "--text-contains", "--text-starts-with", "--text-regex",
		"--value", "--value-contains", "--role", "--enabled", "--selected", "--focused",
		"--visible", "--index", "--bounds", "--near-id", "--near-text",
		"--near-direction", "--near-distance", "--where-json", "--find":
		return true
	default:
		return false
	}
}

func (c CLI) uiErase(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	inputSent := false
	eraseFailure := func(code string, fields map[string]string) Output {
		if inputSent {
			if fields == nil {
				fields = map[string]string{}
			}
			fields["delivery"] = "sent"
			fields["retry"] = "unsafe"
		}
		return Fail(code, fields)
	}

	if hasFlag(args, "--spec") {
		if handled, e := c.tryNativeUI(ctx, opts, cfg, "erase", args); handled {
			return e
		}
	}
	_ = opts
	// macOS can: the driver empties the field by setting the empty value,
	// which depends neither on guessing how many deletions to send nor on
	// the field having focus. On a real iPhone there is still no path.

	id := flagValue(args, "--id")
	text := flagValue(args, "--text")
	value := flagValue(args, "--value")
	focused := flagValue(args, "--focused") == "true" || hasFlag(args, "--focused")
	selector, selectorErr := selectorFromCLI(args)
	if selectorErr != nil {
		return eraseFailure("selector_invalid", map[string]string{"error": selectorErr.Error()}).Write(c.Stdout)
	}
	// `--find` names the field in words. Emptying a field you can only
	// describe is the common half of "fill in a form that already has
	// something in it", and without this the only way to it was an id.
	//
	// The two moves are the ones `type` already makes, and for the same
	// reason: no driver has semantic targeting for erase. AXe deletes from
	// whatever holds focus and ignores the selector outright, so words have
	// to become FOCUS before anything is deleted — resolve, tap, then erase
	// the field that is now focused. Going straight to the driver with the
	// resolved id would have deleted from whatever was focused before,
	// reported ok, and left the field it was pointed at untouched.
	//
	// The tap is uiTap's, not a second resolution: that is the one route that
	// spends the find decision through its ledger, so a find still resolves
	// once per step here as it does everywhere else.
	if selector.Find != "" {
		var tapOutput bytes.Buffer
		if err := c.withStdout(&tapOutput).uiTap(ctx, opts, cfg, selectorCLIArgs(selector)); err != nil ||
			strings.HasPrefix(strings.TrimSpace(tapOutput.String()), "fail ") {
			return eraseFailure("ui_erase_target_failed", map[string]string{"result": firstLine(tapOutput.String())}).Write(c.Stdout)
		}
		focused = true
		// The selector's own --text is a predicate for the tap, not a hint
		// about how long the field is. Letting it through as the erase
		// length would send the wrong number of deletions.
		text = ""
	}
	target := targetFromConfig(cfg)
	spec := drivers.TextSpec{Text: text, Selector: drivers.ElementSelector{ID: id, Value: value}, Focused: focused}

	// Everything below reads the field back out of the tree between rounds,
	// and that is the point of it. `ui erase` answered ok for months while
	// deleting nothing: it was routed to baguette, whose HID keyboard
	// delivers no keystroke into a simulator field, and an exit code cannot
	// tell that apart from a field that emptied. Measured 2026-09-22 on a
	// Boxy search field holding "a12345": erase reported
	// `ok cmd=ui.erase driver=baguette` and the tree still read
	// value='a12345'. Nothing here trusts a driver's own word again.
	before, err := c.readEraseSnapshot(ctx, cfg)
	if err != nil {
		return eraseFailure("ui_erase_unverifiable", map[string]string{
			"stderr": firstLine(err.Error()),
			"next":   "erase will not report success it cannot check; fix the accessibility tree read first (`mav ui tree`)",
		}).Write(c.Stdout)
	}
	if before.Fields == 0 {
		return eraseFailure("ui_erase_no_field", map[string]string{
			"tree_driver": before.Driver,
			"next":        "no editable field is in the tree that " + before.Driver + " read; tap the field first (`mav ui tap --text ...`), or check that this driver can see the app's fields",
		}).Write(c.Stdout)
	}

	driverID := ""
	current := before
	rounds := 0
	for rounds < maxEraseRounds {
		if current.Longest == 0 {
			break
		}
		rounds++
		round := spec
		round.Deletions = current.Longest
		served, eraseErr := baguetteErase(ctx, c.router(), target, round)
		if served != "" {
			driverID = served
		}
		if eraseErr != nil {
			if served == "axe" {
				if inputSent {
					eraseErr = afterInputError(eraseErr)
				}
				return c.automationFailure(eraseErr)
			}
			return eraseFailure("ui_erase_failed", map[string]string{"driver": driverID, "stderr": firstLine(eraseErr.Error())}).Write(c.Stdout)
		}
		inputSent = true
		after, readErr := c.readEraseSnapshot(ctx, cfg)
		if readErr != nil {
			return eraseFailure("ui_erase_unverifiable", map[string]string{
				"driver": driverID,
				"stderr": firstLine(readErr.Error()),
				"next":   "the deletions were sent but the result could not be read back; re-read the tree (`mav ui tree`)",
			}).Write(c.Stdout)
		}
		if after.Values == current.Values {
			// Nothing moved. On a later round that is what empty looks
			// like from here: a field back at its placeholder does not
			// change when you delete from it again. On the FIRST round it
			// is ambiguous — an already-empty field and a dead delete path
			// look identical — so it is settled by measurement rather than
			// by assuming the friendly reading, which is exactly the
			// assumption this command used to ship.
			if rounds == 1 {
				verdict, probed, probeErr := c.probeEraseNoChange(ctx, cfg, target, spec, before)
				switch {
				case verdict == eraseProbeAlreadyEmpty && probeErr == nil:
					current = probed
					rounds = 0
				case verdict == eraseProbeNoFocus:
					return eraseFailure("ui_erase_no_focus", map[string]string{
						"driver": driverID,
						"value":  before.Values,
						"next":   "the field did not take a character, so nothing here is focused; tap the field first (`mav ui tap --text ...`)",
					}).Write(c.Stdout)
				default:
					failure := map[string]string{
						"driver": driverID,
						"value":  probed.Values,
						"next":   "the driver accepted the deletions and the field did not change, and a probe character it accepted could not be deleted either; the field may now hold one extra character. Check `mav doctor` for the driver serving erase",
					}
					if probeErr != nil {
						failure["stderr"] = firstLine(probeErr.Error())
					}
					return eraseFailure("ui_erase_ineffective", failure).Write(c.Stdout)
				}
				break
			}
			current = after
			break
		}
		current = after
	}
	if current.Values != before.Values && rounds >= maxEraseRounds {
		return eraseFailure("ui_erase_incomplete", map[string]string{
			"driver": driverID,
			"rounds": strconv.Itoa(rounds),
			"value":  current.Values,
			"next":   "the field kept changing without settling; erase it in smaller steps or clear it from the app",
		}).Write(c.Stdout)
	}

	fields := map[string]string{"driver": driverID, "rounds": strconv.Itoa(rounds)}
	if rounds == 0 {
		fields["already_empty"] = "true"
	}
	if id != "" {
		fields["id"] = id
	}
	if text != "" {
		fields["text"] = text
	}
	if value != "" {
		fields["value"] = value
	}
	if focused {
		fields["focused"] = "true"
	}
	return c.OK("ui.erase", fields).Write(c.Stdout)
}

func (c CLI) uiHideKeyboard(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	_ = opts
	_ = args
	// On macOS there is no on-screen keyboard to hide, so this does not
	// fail: it does nothing. A flow shared between iOS and Mac will call
	// it, and breaking it over something superfluous there would force
	// forking the flow by platform, which is exactly what profiles exist to
	// avoid.
	if targetKind(cfg) == drivers.KindMac {
		return c.OK("ui.hideKeyboard", map[string]string{"note": "no on-screen keyboard on macOS"}).Write(c.Stdout)
	}
	if targetKind(cfg) != drivers.KindSim {
		return Fail("hide_keyboard_unsupported_on_device", map[string]string{"next": "device hide-keyboard is not supported; tap outside the field"}).Write(c.Stdout)
	}
	target := targetFromConfig(cfg)
	if err := baguetteHideKeyboard(ctx, c.router(), target); err != nil {
		return Fail("ui_hide_keyboard_failed", map[string]string{"driver": "baguette", "stderr": err.Error()}).Write(c.Stdout)
	}
	return c.OK("ui.hideKeyboard", map[string]string{"driver": "baguette"}).Write(c.Stdout)
}

func (c CLI) uiSwipe(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "swipe", args); handled {
		return err
	}
	prefer, err := c.normalizePreferDriver(opts.PreferDriver)
	if err != nil {
		return Fail("prefer_driver_invalid", map[string]string{"usage": c.preferDriverUsage()}).Write(c.Stdout)
	}
	direction := flagValue(args, "--direction")
	if direction == "" && len(args) > 0 && isSwipeDirection(args[0]) {
		direction = args[0]
	}
	if direction == "" {
		direction = "up"
	}
	if !isSwipeDirection(direction) {
		return Fail("swipe_direction_invalid", map[string]string{"direction": direction, "usage": "mav ui swipe [--direction up|down|left|right] [--start-x X --start-y Y --end-x X --end-y Y]"}).Write(c.Stdout)
	}
	startX, startY, endX, endY := swipeCoordinates(direction)
	// A partial coordinate set is not a gesture. Every endpoint the caller
	// leaves out keeps a direction default, which is a hard-coded portrait-
	// HID-space constant, so the drag would mix one tree-space point with
	// three touch-space ones and be rotated as if all four were tree-space.
	// There is no reading of that a caller could have meant.
	supplied := 0
	for _, coordinate := range []struct {
		flag  string
		value *string
	}{
		{"--start-x", &startX},
		{"--start-y", &startY},
		{"--end-x", &endX},
		{"--end-y", &endY},
	} {
		if value := flagValue(args, coordinate.flag); value != "" {
			*coordinate.value = value
			supplied++
		}
	}
	if supplied > 0 && supplied < 4 {
		return Fail("swipe_coordinates_incomplete", map[string]string{
			"supplied": strconv.Itoa(supplied),
			"next":     "pass all four of --start-x --start-y --end-x --end-y, or none of them to use the --direction defaults",
			"usage":    "mav ui swipe [--direction up|down|left|right] [--start-x X --start-y Y --end-x X --end-y Y]",
		}).Write(c.Stdout)
	}
	customCoordinates := supplied == 4
	target := targetFromConfig(cfg)
	// Resolved once and reused below for the routing switch and the
	// direction branch: resolveRotation reads a declaration file (or, on the
	// window path, shells out through cfprefsd) and every one of those
	// resolves returns the same reading for the duration of this command.
	swipeRotationAngle := c.directionSwipeRotationAngle(cfg)
	preferred := ""
	rotationRerouted := false
	switch {
	case prefer != "" && prefer != "auto":
		// An explicit --prefer-driver rules. Accepting the flag and then
		// overwriting it with "axe" would be dead configuration of the same
		// kind target_command_ignored exists to make visible: the user asks
		// for a driver, mav says yes, and runs another without a word.
		preferred = prefer
	case hasTool(cfg, "axe") && swipeRotationAngle == 0:
		preferred = "axe"
	case hasTool(cfg, "axe"):
		// AXe 1.7 and later refuse coordinate gestures outright on a rotated
		// simulator whose UI orientation SimulatorKit will not report --
		// which is every headless boot, i.e. every simpool run:
		//
		//   Error: Unable to determine rotated simulator orientation.
		//
		// It is a correct refusal on AXe's part, and better than dispatching
		// into the wrong space, but it makes AXe unusable exactly where MAV
		// already knows the rotation and has applied it. idb and baguette
		// take the rotated point without complaint, so the route goes to
		// them and the reason rides on the result line instead of surfacing
		// as a bare ui_swipe_failed carrying somebody else's error text.
		rotationRerouted = true
	}
	// CapSwipe: same Probe cost as CapType, plus cfg.Tools["axe"]=true with
	// no axe on PATH must remain a hard error instead of a silent fallback
	// to baguette/idb (see TestUISwipePreferAxeDoesNotFallbackToIDB).
	swipeRouter := c.router()
	if rotationRerouted {
		swipeRouter = c.routerWithout("axe")
	}
	driver, _, err := swipeRouter.Route(ctx, drivers.CapSwipe, target, preferred)
	if err != nil {
		if prefer == "axe" {
			return Fail("tool_missing", map[string]string{"tool": "axe", "next": "install AXe or use --prefer-driver auto"}).Write(c.Stdout)
		}
		if prefer != "" && prefer != "auto" {
			return Fail("prefer_driver_unusable", map[string]string{"driver": prefer, "capability": string(drivers.CapSwipe), "next": "use --prefer-driver auto to let mav route ui swipe"}).Write(c.Stdout)
		}
		return Fail("tool_missing", swipeToolMissingFields(cfg)).Write(c.Stdout)
	}
	gd, ok := driver.(interface {
		Swipe(context.Context, drivers.Target, drivers.SwipeSpec) error
	})
	if !ok {
		return Fail("tool_missing", swipeToolMissingFields(cfg)).Write(c.Stdout)
	}
	sx, _ := strconv.Atoi(startX)
	sy, _ := strconv.Atoi(startY)
	ex, _ := strconv.Atoi(endX)
	ey, _ := strconv.Atoi(endY)
	hidSX, hidSY, hidEX, hidEY, rotation, detectedAngle := sx, sy, ex, ey, 0, 0
	rotationSource := ""
	derived := false
	if customCoordinates {
		// Both endpoints go through the same rotation: a swipe is two points
		// in the same space, and rotating one of them would turn a vertical
		// drag into a diagonal one. Direction-default coordinates are
		// hard-coded portrait-space constants, not tree-space points a
		// caller read off `mav ui tree`, so they are re-derived below
		// instead of being rotated again.
		start := c.hidPoint(ctx, cfg, sx, sy)
		end := c.hidPoint(ctx, cfg, ex, ey)
		hidSX, hidSY, rotation, detectedAngle, rotationSource = start.X, start.Y, start.Rotation, start.Detected, start.Source
		hidEX, hidEY = end.X, end.Y
		endRotation := end.Rotation
		if rotation != endRotation {
			// hidPoint's bounds guard is per point: one endpoint's rotated
			// image can land inside the portrait touch surface while the
			// other's falls off it, and dispatching one endpoint rotated
			// and the other raw is the diagonal drag the comment above
			// exists to forbid. A disagreement is proof the pair was not in
			// the space the angle claimed, so both endpoints go out raw and
			// the detected angle is surfaced as rotation_unavailable.
			hidSX, hidSY, hidEX, hidEY, rotation = sx, sy, ex, ey, 0
		}
	} else if angle := swipeRotationAngle; angle != 0 {
		// A direction default is a fraction of the screen, not a fixed
		// point, so on a rotated simulator it is re-derived against the
		// screen the caller is actually looking at and then rotated like any
		// tree-space pair. Dispatching the portrait constants verbatim drags
		// along the wrong axis: an "up" swipe runs sideways, which is how a
		// scrollUntil burns every attempt and reports only a timeout.
		if dsx, dsy, dex, dey, source, ok := c.rotatedDirectionSwipe(ctx, cfg, direction, angle); ok {
			hidSX, hidSY, hidEX, hidEY = dsx, dsy, dex, dey
			rotation, detectedAngle, derived = angle, angle, true
			rotationSource = source
		} else {
			// No screen size to re-derive against. The constants go out as
			// written, which is wrong on a rotated screen, so the angle is
			// surfaced rather than returning a bare ok.
			detectedAngle = angle
		}
	}
	// Same story as the coordinate tap, and measured twice by two different
	// nodes on 2026-09-19: `mav ui swipe --direction up` returns
	// `ok cmd=ui.swipe driver=axe` with the tree identical either side, on
	// slot-5 and slot-2. A swipe that reports ok and leaves the screen where
	// it was is worse than one that fails, because the caller reads it as
	// "already at the end of the list". --verify looks; without it the
	// result says it did not.
	swipeVerify := hasFlag(args, "--verify")
	var swipeBefore []Element
	if swipeVerify {
		swipeBefore = c.snapshotForVerification(ctx, cfg)
	}
	if err := gd.Swipe(ctx, target, drivers.SwipeSpec{Direction: direction, StartX: hidSX, StartY: hidSY, EndX: hidEX, EndY: hidEY}); err != nil {
		return Fail("ui_swipe_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	fields := map[string]string{"direction": direction, "driver": driver.ID()}
	if swipeVerify {
		effect := c.verifyTapChangedSomething(ctx, cfg, swipeBefore)
		fields["verified"] = effect
		if effect == "unchanged" {
			fields["next"] = "the driver reported the swipe and the screen did not change; the gesture did not reach the app — do not treat this as 'already at the end of the list'"
			c.shadowedInputNext(ctx, cfg, fields)
		}
	} else {
		fields["delivered"] = "unconfirmed"
		fields["next"] = "the driver accepted the gesture; nothing here says the screen moved — simulator swipes have been measured reporting ok and moving nothing. Pass --verify to find out"
	}
	if rotation != 0 {
		fields["rotation"] = strconv.Itoa(rotation)
		fields["hid_start"] = strconv.Itoa(hidSX) + "," + strconv.Itoa(hidSY)
		fields["hid_end"] = strconv.Itoa(hidEX) + "," + strconv.Itoa(hidEY)
		if rotationSource != "" {
			fields["rotation_source"] = rotationSource
		}
		if derived {
			// The endpoints are not the caller's: they were re-derived as
			// fractions of the rotated screen. Saying so keeps the numbers
			// on the line from reading as something the caller passed.
			fields["direction_endpoints"] = "derived"
		}
		if rotationRerouted {
			fields["rotation_rerouted"] = "axe"
		}
	} else if detectedAngle != 0 {
		fields["rotation_unavailable"] = strconv.Itoa(detectedAngle)
		// The direction hint tells the caller to pass explicit coordinates.
		// Saying that to somebody who just passed all four of them names
		// their gesture wrong and asks for what they already did.
		if customCoordinates {
			fields["next"] = "coordinates were dispatched unrotated; re-run once the app's accessibility tree is available"
		} else {
			fields["next"] = directionSwipeRotationNext
		}
	}
	if customCoordinates {
		fields["direction"] = "custom"
		fields["start_x"] = startX
		fields["start_y"] = startY
		fields["end_x"] = endX
		fields["end_y"] = endY
	}
	return c.writeFastPathResult(ctx, cfg, args, "ui.swipe", fields)
}

func (c CLI) uiDoubleTap(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "doubleTap", args); handled {
		return err
	}
	if targetKind(cfg) == drivers.KindMac {
		return c.macDoubleTap(ctx, opts, cfg, args)
	}
	if targetKind(cfg) != drivers.KindSim {
		return Fail("double_tap_unsupported_on_device", nil).Write(c.Stdout)
	}
	x, y, err := c.actionCoordinates(ctx, cfg, opts, args)
	if err != nil {
		return Fail(err.Error(), nil).Write(c.Stdout)
	}
	target := targetFromConfig(cfg)
	driver, _, err := c.router().Route(ctx, drivers.CapDoubleTap, target, "")
	if err != nil {
		return Fail("tool_missing", map[string]string{"tool": "baguette"}).Write(c.Stdout)
	}
	advanced, ok := driver.(drivers.AdvancedGestureDriver)
	if !ok {
		return Fail("double_tap_unsupported", nil).Write(c.Stdout)
	}
	duration := parseFlowDuration(flagValue(args, "--duration"), 80*time.Millisecond)
	screenWidth, screenHeight := c.targetScreenSize(ctx, cfg)
	// Both dispatch paths get the same transform. Rotating only one of them
	// would make the same command land in two different places depending on
	// whether the gesture worker happened to be up, which is the worst of
	// the three possible behaviours.
	hid := c.hidPoint(ctx, cfg, x, y)
	// hid.X/Y live in the native portrait space once a rotation was applied
	// (that is what hidPoint dispatches in), so the worker's width/height
	// must be the portrait size the transform was computed against, not
	// targetScreenSize's tree-derived dims — those are in the rotated
	// (landscape) space and would normalize the portrait point against the
	// wrong axis.
	workerWidth, workerHeight := screenWidth, screenHeight
	if hid.Rotation != 0 {
		workerWidth, workerHeight = hid.PortraitWidth, hid.PortraitHeight
	}
	if sendErr := c.sendWorkerGestureWithRestart(target.UDID, tapWorkerEvents(hid.X, hid.Y, workerWidth, workerHeight, int(duration.Milliseconds()), 2)); sendErr == nil {
		workerFields := map[string]string{
			"x": strconv.Itoa(x), "y": strconv.Itoa(y), "driver": "baguette", "session": "worker",
		}
		addRotationFields(workerFields, hid)
		return c.writeFastPathResult(ctx, cfg, args, "ui.doubleTap", workerFields)
	}
	if err := advanced.DoubleTap(ctx, target, drivers.TapSpec{X: hid.X, Y: hid.Y, Duration: int(duration.Milliseconds())}); err != nil {
		return Fail("ui_double_tap_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	directFields := map[string]string{
		"x": strconv.Itoa(x), "y": strconv.Itoa(y), "driver": driver.ID(), "session": "direct",
	}
	addRotationFields(directFields, hid)
	return c.writeFastPathResult(ctx, cfg, args, "ui.doubleTap", directFields)
}

// macDoubleTap is the macOS side of `ui doubleTap`. It hands the SELECTOR to
// the driver instead of resolving coordinates here, unlike the simulator
// path: the mac driver double-clicks by element token, which lands on
// background windows, while a coordinate computed from a tree snapshot is
// only valid for as long as nobody moves the window.
func (c CLI) macDoubleTap(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	prefer, err := c.normalizePreferDriver(opts.PreferDriver)
	if err != nil {
		return Fail("prefer_driver_invalid", map[string]string{"usage": c.preferDriverUsage()}).Write(c.Stdout)
	}
	selector, selectorErr := selectorFromCLI(args)
	if selectorErr != nil {
		return Fail("selector_invalid", map[string]string{"error": selectorErr.Error()}).Write(c.Stdout)
	}
	// Coordinates are validated on flag PRESENCE, not on the parsed value:
	// treating (0,0) as "no target" would make a legal corner click
	// unrepresentable, and a typo in one axis would silently click at 0.
	xRaw, yRaw := flagValue(args, "--x"), flagValue(args, "--y")
	hasCoords := xRaw != "" || yRaw != ""
	x, y := 0, 0
	if hasCoords {
		var xErr, yErr error
		x, xErr = strconv.Atoi(xRaw)
		y, yErr = strconv.Atoi(yRaw)
		if xRaw == "" || yRaw == "" || xErr != nil || yErr != nil {
			return Fail("gesture_invalid", map[string]string{"usage": "mav ui doubleTap --x X --y Y (both, integers)"}).Write(c.Stdout)
		}
	}
	if !hasCoords && selector.IsZero() {
		return Fail("tap_target_missing", map[string]string{"usage": "mav ui doubleTap --id ID | --text TEXT | --x X --y Y"}).Write(c.Stdout)
	}
	// Same rule as ui tap: a bare --value describes content, not a target.
	if !hasCoords && isSimpleSemanticSelector(selector) && selector.Value != "" {
		return Fail("tap_target_missing", map[string]string{"usage": "mav ui doubleTap --value VALUE requires another predicate or a stable --id"}).Write(c.Stdout)
	}
	target := targetFromConfig(cfg)
	driver, _, err := c.router().Route(ctx, drivers.CapDoubleTap, target, routerPrefer(prefer))
	if err != nil {
		return Fail("tool_missing", tapToolMissingFields(cfg)).Write(c.Stdout)
	}
	advanced, ok := driver.(drivers.AdvancedGestureDriver)
	if !ok {
		return Fail("double_tap_unsupported", nil).Write(c.Stdout)
	}
	fields := map[string]string{"driver": driver.ID()}
	var spec drivers.TapSpec
	switch {
	case hasCoords:
		spec = drivers.TapSpec{X: x, Y: y}
		fields["x"], fields["y"] = strconv.Itoa(x), strconv.Itoa(y)
	case isSimpleSemanticSelector(selector):
		spec = drivers.TapSpec{Selector: drivers.ElementSelector{ID: selector.ID, Text: selector.Text}}
		if selector.ID != "" {
			fields["id"] = selector.ID
		}
		if selector.Text != "" {
			fields["text"] = selector.Text
		}
	default:
		// A rich selector (--text-contains, --role, --near-*, ...) is
		// resolved against the tree here, like ui tap does; forwarding only
		// ID/Text to the driver would silently drop every other predicate.
		matched, matchErr := c.resolveSelector(ctx, cfg, selector, prefer)
		if matchErr != nil {
			return selectorFail(selector, matched, matchErr).Write(c.Stdout)
		}
		mx, my, mw, mh, frameOK := parseElementFrame(matched.Frame)
		if !frameOK {
			return Fail("selector_frame_missing", selectorDiagnosticFields(selector, matched)).Write(c.Stdout)
		}
		spec = drivers.TapSpec{X: int(mx + mw/2), Y: int(my + mh/2)}
		fields["matched_id"] = matched.ID
		fields["matched_text"] = elementText(matched)
		fields["x"], fields["y"] = strconv.Itoa(spec.X), strconv.Itoa(spec.Y)
	}
	if err := advanced.DoubleTap(ctx, target, spec); err != nil {
		return Fail("ui_double_tap_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	return c.writeFastPathResult(ctx, cfg, args, "ui.doubleTap", fields)
}

func (c CLI) actionCoordinates(ctx context.Context, cfg Config, opts GlobalOptions, args []string) (int, int, error) {
	if xRaw, yRaw := flagValue(args, "--x"), flagValue(args, "--y"); xRaw != "" && yRaw != "" {
		x, xErr := strconv.Atoi(xRaw)
		y, yErr := strconv.Atoi(yRaw)
		if xErr != nil || yErr != nil {
			return 0, 0, fmt.Errorf("gesture_invalid")
		}
		return x, y, nil
	}
	selector, err := selectorFromCLI(args)
	if err != nil || selector.IsZero() {
		return 0, 0, fmt.Errorf("selector_invalid")
	}
	prefer, _ := c.normalizePreferDriver(opts.PreferDriver)
	matched, err := c.resolveSelector(ctx, cfg, selector, prefer)
	if err != nil {
		return 0, 0, err
	}
	x, y, width, height, ok := parseElementFrame(matched.Frame)
	if !ok {
		return 0, 0, fmt.Errorf("selector_frame_missing")
	}
	return int(x + width/2), int(y + height/2), nil
}

func (c CLI) uiDrag(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "drag", args); handled {
		return err
	}
	_ = opts
	if targetKind(cfg) != drivers.KindSim {
		return Fail("drag_unsupported_on_device", nil).Write(c.Stdout)
	}
	sx, err1 := strconv.Atoi(flagValue(args, "--start-x"))
	sy, err2 := strconv.Atoi(flagValue(args, "--start-y"))
	ex, err3 := strconv.Atoi(flagValue(args, "--end-x"))
	ey, err4 := strconv.Atoi(flagValue(args, "--end-y"))
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return Fail("drag_invalid", map[string]string{"usage": "mav ui drag --start-x X --start-y Y --end-x X --end-y Y"}).Write(c.Stdout)
	}
	duration := parseFlowDuration(flagValue(args, "--duration"), 500*time.Millisecond)
	target := targetFromConfig(cfg)
	screenWidth, screenHeight := c.targetScreenSize(ctx, cfg)
	// Both endpoints must go through the same rotation atomically: a drag is
	// two points in the same space, and rotating only one would turn a
	// straight drag into a diagonal one. If either endpoint's rotated image
	// falls off the portrait surface (hidPoint's bounds guard), both go out
	// raw rather than mixing spaces.
	hidSX, hidSY, hidEX, hidEY, rotation, workerWidth, workerHeight := sx, sy, ex, ey, 0, screenWidth, screenHeight
	detectedAngle := 0
	start := c.hidPoint(ctx, cfg, sx, sy)
	end := c.hidPoint(ctx, cfg, ex, ey)
	detectedAngle = start.Detected
	if start.Rotation != 0 && start.Rotation == end.Rotation {
		hidSX, hidSY, hidEX, hidEY, rotation = start.X, start.Y, end.X, end.Y, start.Rotation
		workerWidth, workerHeight = start.PortraitWidth, start.PortraitHeight
	}
	fields := map[string]string{}
	if rotation != 0 {
		fields["rotation"] = strconv.Itoa(rotation)
		// Same shape as ui swipe's: a drag has two endpoints, so there is no
		// single hid_x/hid_y pair to report. SKILL.md promises these on every
		// rotated coordinate gesture.
		fields["hid_start"] = strconv.Itoa(hidSX) + "," + strconv.Itoa(hidSY)
		fields["hid_end"] = strconv.Itoa(hidEX) + "," + strconv.Itoa(hidEY)
		if start.Source != "" {
			fields["rotation_source"] = start.Source
		}
	} else if detectedAngle != 0 {
		fields["rotation_unavailable"] = strconv.Itoa(detectedAngle)
		fields["next"] = "coordinates were dispatched unrotated; re-run once the app's accessibility tree is available"
	}
	if sendErr := c.sendWorkerGestureWithRestart(target.UDID, dragPathWorkerEvents([]drivers.PathPoint{
		{X: hidSX, Y: hidSY}, {X: hidEX, Y: hidEY, DurationMs: int(duration.Milliseconds())},
	}, workerWidth, workerHeight)); sendErr == nil {
		fields["driver"] = "baguette"
		fields["session"] = "worker"
		return c.writeFastPathResult(ctx, cfg, args, "ui.drag", fields)
	}
	driver, _, err := c.router().Route(ctx, drivers.CapDrag, target, "")
	if err != nil {
		return Fail("tool_missing", map[string]string{"tool": "baguette"}).Write(c.Stdout)
	}
	advanced, ok := driver.(drivers.AdvancedGestureDriver)
	if !ok {
		return Fail("drag_unsupported", nil).Write(c.Stdout)
	}
	if err := advanced.Drag(ctx, target, drivers.DragSpec{
		StartX: hidSX, StartY: hidSY, EndX: hidEX, EndY: hidEY, DurationMs: int(duration.Milliseconds()),
	}); err != nil {
		return Fail("ui_drag_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	fields["driver"] = driver.ID()
	fields["session"] = "direct"
	return c.writeFastPathResult(ctx, cfg, args, "ui.drag", fields)
}

func (c CLI) uiDragPath(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "dragPath", args); handled {
		return err
	}
	_ = opts
	if targetKind(cfg) != drivers.KindSim {
		return Fail("drag_path_unsupported_on_device", nil).Write(c.Stdout)
	}
	var points []drivers.PathPoint
	for _, raw := range repeatedFlagValues(args, "--point") {
		point, err := parseDragPathPoint(raw)
		if err != nil {
			return Fail("drag_path_invalid", map[string]string{"point": raw}).Write(c.Stdout)
		}
		points = append(points, point)
	}
	if len(points) < 2 {
		return Fail("drag_path_invalid", map[string]string{"usage": "mav ui dragPath --point x,y --point x,y:duration"}).Write(c.Stdout)
	}
	target := targetFromConfig(cfg)
	screenWidth, screenHeight := c.targetScreenSize(ctx, cfg)
	// Every point in the path must go through the same rotation, all or
	// nothing: rotating some points and not others would bend a straight
	// path at whichever point the guard rejected. A single hidPoint failure
	// (a bounds-guard trip, a disagreeing angle) drops the whole path back
	// to raw tree-space coordinates rather than partially rotating it.
	hidPoints := make([]drivers.PathPoint, len(points))
	rotation, detectedAngle := 0, 0
	rotationSource := ""
	workerWidth, workerHeight := screenWidth, screenHeight
	consistent := true
	for i, p := range points {
		hid := c.hidPoint(ctx, cfg, p.X, p.Y)
		hidPoints[i] = drivers.PathPoint{X: hid.X, Y: hid.Y, DurationMs: p.DurationMs}
		if i == 0 {
			rotation, detectedAngle, rotationSource = hid.Rotation, hid.Detected, hid.Source
			if hid.Rotation != 0 {
				workerWidth, workerHeight = hid.PortraitWidth, hid.PortraitHeight
			}
		} else if hid.Rotation != rotation {
			// The first point rotated (or didn't) one way and this one
			// disagrees -- a mid-path bounds-guard trip or an angle change.
			// Bending part of the path is worse than sending it all raw.
			consistent = false
		}
	}
	if !consistent {
		for i, p := range points {
			hidPoints[i] = p
		}
		workerWidth, workerHeight = screenWidth, screenHeight
		rotation = 0
	}
	fields := map[string]string{"points": strconv.Itoa(len(points))}
	if rotation != 0 {
		fields["rotation"] = strconv.Itoa(rotation)
		// The whole path was rotated by one angle (a mid-path disagreement
		// resets rotation to 0 above), so its ends are enough to show where
		// it went without printing every point.
		fields["hid_start"] = strconv.Itoa(hidPoints[0].X) + "," + strconv.Itoa(hidPoints[0].Y)
		last := hidPoints[len(hidPoints)-1]
		fields["hid_end"] = strconv.Itoa(last.X) + "," + strconv.Itoa(last.Y)
		if rotationSource != "" {
			fields["rotation_source"] = rotationSource
		}
	} else if detectedAngle != 0 {
		fields["rotation_unavailable"] = strconv.Itoa(detectedAngle)
		fields["next"] = "coordinates were dispatched unrotated; re-run once the app's accessibility tree is available"
	}
	if err := c.sendWorkerGestureWithRestart(target.UDID, dragPathWorkerEvents(hidPoints, workerWidth, workerHeight)); err == nil {
		fields["driver"] = "baguette"
		fields["session"] = "worker"
		return c.writeFastPathResult(ctx, cfg, args, "ui.dragPath", fields)
	}
	driver, _, err := c.router().Route(ctx, drivers.CapDragPath, target, "")
	if err != nil {
		return Fail("tool_missing", map[string]string{"tool": "baguette"}).Write(c.Stdout)
	}
	advanced, ok := driver.(drivers.AdvancedGestureDriver)
	if !ok {
		return Fail("drag_path_unsupported", nil).Write(c.Stdout)
	}
	if err := advanced.DragPath(ctx, target, drivers.DragPathSpec{Points: hidPoints}); err != nil {
		return Fail("ui_drag_path_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	fields["driver"] = driver.ID()
	fields["session"] = "direct"
	return c.writeFastPathResult(ctx, cfg, args, "ui.dragPath", fields)
}

func (c CLI) sendWorkerGestureWithRestart(udid string, events []workerGestureEvent) error {
	run, err := c.resolveRun("")
	if err != nil {
		return err
	}
	if !workerPing(run) {
		if _, err := startRunWorker(c.Root, run); err != nil {
			return err
		}
	}
	if err := sendWorkerGesture(run, udid, events); err == nil {
		return nil
	}
	if err := sendWorkerGesture(run, udid, events); err == nil {
		return nil
	}
	_, _ = sendWorkerRequest(run, workerRequest{Command: "stop"})
	_ = os.Remove(workerSocket(run))
	if _, err := startRunWorker(c.Root, run); err != nil {
		return err
	}
	return sendWorkerGesture(run, udid, events)
}

// fallbackScreenWidth/Height are used only when the target's real point
// size cannot be determined (e.g. the AX tree is unavailable). They match
// the iPhone 17 Pro simulator and are not accurate for other targets.
const fallbackScreenWidth, fallbackScreenHeight = 402, 874

// targetScreenSizeCache memoizes the resolved screen size per target UDID
// for the life of the process. A target's screen size never changes, so
// this avoids paying for a full AX-tree fetch on every single doubleTap/
// drag/dragPath gesture in a flow - only the first such gesture per target
// fetches the tree; the rest reuse the cached value.
var (
	targetScreenSizeCacheMu sync.Mutex
	targetScreenSizeCache   = map[string][2]int{}
)

// targetScreenSize returns the target's screen size in points, derived from
// the maximum element bounds in the current accessibility tree (baguette
// input events must be sized to the real screen to land taps/drags
// correctly - it normalizes x/width and y/height). Falls back to the
// iPhone 17 Pro's point size if the tree cannot be fetched.
func (c CLI) targetScreenSize(ctx context.Context, cfg Config) (int, int) {
	udid := targetFromConfig(cfg).UDID
	if udid != "" {
		targetScreenSizeCacheMu.Lock()
		cached, ok := targetScreenSizeCache[udid]
		targetScreenSizeCacheMu.Unlock()
		if ok {
			return cached[0], cached[1]
		}
	}
	described, err := c.describeUITree(ctx, cfg, "auto", false)
	if err != nil || described.Result.Err != nil {
		return fallbackScreenWidth, fallbackScreenHeight
	}
	elements := ExtractElements(described.Result.Stdout)
	width, height := 0.0, 0.0
	for _, el := range elements {
		x, y, w, h, ok := parseElementFrame(el.Frame)
		if !ok {
			continue
		}
		width = math.Max(width, x+w)
		height = math.Max(height, y+h)
	}
	if width <= 0 || height <= 0 {
		return fallbackScreenWidth, fallbackScreenHeight
	}
	resolvedWidth, resolvedHeight := int(width), int(height)
	if udid != "" {
		targetScreenSizeCacheMu.Lock()
		targetScreenSizeCache[udid] = [2]int{resolvedWidth, resolvedHeight}
		targetScreenSizeCacheMu.Unlock()
	}
	return resolvedWidth, resolvedHeight
}

func tapWorkerEvents(x, y, width, height, durationMs, count int) []workerGestureEvent {
	var events []workerGestureEvent
	for i := 0; i < count; i++ {
		down, _ := json.Marshal(map[string]any{"type": "touch1-down", "x": x, "y": y, "width": width, "height": height})
		up, _ := json.Marshal(map[string]any{"type": "touch1-up", "x": x, "y": y, "width": width, "height": height})
		events = append(events, workerGestureEvent{JSON: string(down)})
		events = append(events, workerGestureEvent{JSON: string(up), DelayMs: durationMs})
	}
	return events
}

func dragPathWorkerEvents(points []drivers.PathPoint, width, height int) []workerGestureEvent {
	events := make([]workerGestureEvent, 0, len(points)+1)
	for i, point := range points {
		kind := "touch1-move"
		if i == 0 {
			kind = "touch1-down"
		}
		body, _ := json.Marshal(map[string]any{
			"type": kind, "x": point.X, "y": point.Y, "width": width, "height": height,
		})
		events = append(events, workerGestureEvent{JSON: string(body), DelayMs: point.DurationMs})
	}
	last := points[len(points)-1]
	body, _ := json.Marshal(map[string]any{
		"type": "touch1-up", "x": last.X, "y": last.Y, "width": width, "height": height,
	})
	events = append(events, workerGestureEvent{JSON: string(body)})
	return events
}

func repeatedFlagValues(args []string, name string) []string {
	var values []string
	for i := 0; i < len(args); i++ {
		if args[i] == name && i+1 < len(args) {
			values = append(values, args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(args[i], name+"=") {
			values = append(values, strings.TrimPrefix(args[i], name+"="))
		}
	}
	return values
}

func parseDragPathPoint(raw string) (drivers.PathPoint, error) {
	duration := 0
	parts := strings.SplitN(raw, ":", 2)
	if len(parts) == 2 {
		parsed := parseFlowDuration(parts[1], 0)
		if parsed <= 0 {
			return drivers.PathPoint{}, fmt.Errorf("duration_invalid")
		}
		duration = int(parsed.Milliseconds())
	}
	coords := strings.Split(parts[0], ",")
	if len(coords) != 2 {
		return drivers.PathPoint{}, fmt.Errorf("coordinates_invalid")
	}
	x, xErr := strconv.Atoi(coords[0])
	y, yErr := strconv.Atoi(coords[1])
	if xErr != nil || yErr != nil {
		return drivers.PathPoint{}, fmt.Errorf("coordinates_invalid")
	}
	return drivers.PathPoint{X: x, Y: y, DurationMs: duration}, nil
}

func (c CLI) uiToggle(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	selector, err := selectorFromCLI(args)
	if err != nil || selector.IsZero() {
		return Fail("selector_invalid", nil).Write(c.Stdout)
	}
	desired := strings.ToLower(flagValue(args, "--state"))
	if desired != "" && desired != "on" && desired != "off" {
		return Fail("toggle_state_invalid", map[string]string{"state": desired}).Write(c.Stdout)
	}
	prefer, _ := c.normalizePreferDriver(opts.PreferDriver)
	matched, err := c.resolveSelector(ctx, cfg, selector, prefer)
	if err != nil {
		return selectorFail(selector, matched, err).Write(c.Stdout)
	}
	current, known := elementToggleState(matched)
	if desired != "" && known && (desired == "on") == current {
		return c.writeFastPathResult(ctx, cfg, args, "ui.toggle", map[string]string{
			"state": desired, "changed": "false",
		})
	}
	x, y, width, height, ok := parseElementFrame(matched.Frame)
	if !ok {
		return Fail("selector_frame_missing", nil).Write(c.Stdout)
	}
	tapArgs := []string{"--x", strconv.Itoa(int(x + width/2)), "--y", strconv.Itoa(int(y + height/2))}
	var out bytes.Buffer
	if err := c.withStdout(&out).uiTap(ctx, opts, cfg, tapArgs); err != nil || strings.HasPrefix(strings.TrimSpace(out.String()), "fail ") {
		return Fail("ui_toggle_failed", map[string]string{"result": firstLine(out.String())}).Write(c.Stdout)
	}
	return c.writeFastPathResult(ctx, cfg, args, "ui.toggle", map[string]string{
		"state": desired, "changed": "true",
	})
}

func elementToggleState(el Element) (bool, bool) {
	for _, raw := range []string{el.Value, el.Selected} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "on", "yes", "checked", "selected":
			return true, true
		case "0", "false", "off", "no", "unchecked":
			return false, true
		}
	}
	return false, false
}

func (c CLI) uiPress(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "press", args); handled {
		return err
	}
	_ = opts
	if targetKind(cfg) != drivers.KindSim {
		return Fail("press_unsupported_on_device", nil).Write(c.Stdout)
	}
	button := strings.ToLower(flagValue(args, "--button"))
	mapping := map[string]drivers.HardwareButton{
		"home": drivers.BtnHome, "lock": drivers.BtnLock,
		"volume_up": drivers.BtnVolumeUp, "volume_down": drivers.BtnVolumeDown,
	}
	btn, ok := mapping[button]
	if !ok {
		return Fail("button_invalid", map[string]string{"button": button}).Write(c.Stdout)
	}
	target := targetFromConfig(cfg)
	driver, _, err := c.router().Route(ctx, drivers.CapHardwareBtn, target, "")
	if err != nil {
		return Fail("tool_missing", map[string]string{"tool": "baguette"}).Write(c.Stdout)
	}
	hardware, ok := driver.(drivers.HardwareButtonDriver)
	if !ok {
		return Fail("press_unsupported", nil).Write(c.Stdout)
	}
	if err := hardware.PressButton(ctx, target, btn); err != nil {
		return Fail("ui_press_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	return c.OK("ui.press", map[string]string{"button": button, "driver": driver.ID()}).Write(c.Stdout)
}

// uiLongPress holds one finger down. It is not multitouch, so unlike pinch,
// rotate and twoFingerPan it is not gated to the simulator: on a physical
// device idb is the only tap driver, and `idb ui tap --duration` holds there
// exactly as it does on a simulator.
// longPressUsage names both ways in: the coordinate pair it always took, and
// the selector -- id, or words through `--find` -- it now resolves to one.
const longPressUsage = `mav ui longPress (--x X --y Y | --id ID | --find "...") [--duration 800ms]`

func (c CLI) uiLongPress(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "longPress", args); handled {
		return err
	}
	x := flagValue(args, "--x")
	y := flagValue(args, "--y")
	durationText := flagValue(args, "--duration")
	var xv, yv float64
	if x == "" && y == "" {
		// A long press was a coordinate-only gesture, which left a caller who
		// could only DESCRIBE the target with nowhere to go — and describing
		// it is the normal way to reach a context menu on a row whose id is
		// repeated down the list.
		//
		// actionCoordinates is the route the other selector-driven gestures
		// already take, so `find` arrives here for free and so does every
		// structural predicate: it resolves the selector once and hands back
		// the centre of what it named.
		px, py, err := c.actionCoordinates(ctx, cfg, opts, args)
		if err != nil {
			selector, _ := selectorFromCLI(args)
			if !selector.IsZero() {
				return selectorFail(selector, Element{}, err).Write(c.Stdout)
			}
			return Fail("gesture_invalid", map[string]string{"error": err.Error(), "usage": longPressUsage}).Write(c.Stdout)
		}
		xv, yv = float64(px), float64(py)
	} else {
		parsedX, err := parseRequiredFloat(x, "x")
		if err != nil {
			return Fail("gesture_invalid", map[string]string{"error": err.Error(), "usage": longPressUsage}).Write(c.Stdout)
		}
		parsedY, err := parseRequiredFloat(y, "y")
		if err != nil {
			return Fail("gesture_invalid", map[string]string{"error": err.Error(), "usage": longPressUsage}).Write(c.Stdout)
		}
		xv, yv = parsedX, parsedY
	}
	duration := parseFlowDuration(durationText, 800*time.Millisecond)
	if duration <= 0 {
		return Fail("gesture_invalid", map[string]string{"error": "duration_invalid"}).Write(c.Stdout)
	}
	durationMs := int(duration / time.Millisecond)
	target := targetFromConfig(cfg)
	// baguette consumes the same native-portrait point space idb does,
	// measured side by side on a rotated simulator, so a multitouch gesture
	// needs the same transform a tap does.
	if targetKind(cfg) != drivers.KindMac && (opts.PreferDriver == "" || opts.PreferDriver == "auto" || opts.PreferDriver == "axe") {
		return c.automationOutput(ctx, cfg, opts, Automation{Command: "longPress", Options: map[string]any{"X": int(xv), "Y": int(yv), "Duration": durationMs}})
	}
	hid := c.hidPoint(ctx, cfg, int(xv), int(yv))
	spec := drivers.TapSpec{X: hid.X, Y: hid.Y, Duration: durationMs}
	pressDriver, pressErr := baguetteTapDriver(ctx, c.routerWithout("axe"), target, spec)
	if pressErr != nil {
		return c.writeGestureError(pressErr)
	}
	fields := map[string]string{
		"x":        formatNumber(xv),
		"y":        formatNumber(yv),
		"duration": strconv.Itoa(durationMs) + "ms",
		"driver":   pressDriver,
	}
	addRotationFields(fields, hid)
	c.appendCurrentCommand("mav ui longPress "+strings.Join(args, " "), CommandResult{})
	return c.OK("ui.longPress", fields).Write(c.Stdout)
}

func (c CLI) uiPinch(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	for _, option := range []string{"--hold", "--rotate"} {
		if flagPresent(args, option) {
			return c.gestureOptionUnsupported("pinch", option, "no driver can do it; drop the option")
		}
	}
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "pinch", args); handled {
		return err
	}
	_ = opts
	if targetKind(cfg) != drivers.KindSim {
		return Fail("gesture_unsupported_on_device", map[string]string{"gesture": "pinch", "next": "use sim for multitouch"}).Write(c.Stdout)
	}
	params := gestureParamsFromArgs(args)
	x, err := parseRequiredFloat(params.X, "x")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	y, err := parseRequiredFloat(params.Y, "y")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	if strings.TrimSpace(params.Scale) == "" {
		return Fail("gesture_invalid", map[string]string{"error": "scale_missing"}).Write(c.Stdout)
	}
	scale, err := parseRequiredFloat(params.Scale, "scale")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	if scale <= 0 {
		return Fail("gesture_invalid", map[string]string{"error": "scale_must_be_positive"}).Write(c.Stdout)
	}
	duration := parseFlowDuration(params.Duration, 800*time.Millisecond)
	if duration <= 0 {
		return Fail("gesture_invalid", map[string]string{"error": "duration_invalid"}).Write(c.Stdout)
	}
	durationMs := int(duration / time.Millisecond)
	target := targetFromConfig(cfg)
	// The anchor is a position and the pan is a displacement, so they rotate
	// differently: the anchor through hidPoint, the pan through hidVector,
	// which applies the axis swap without the screen-width translation.
	hid := c.hidPoint(ctx, cfg, int(x), int(y))
	spec := drivers.PinchSpec{X: hid.X, Y: hid.Y, Scale: scale, DurationMs: durationMs}
	if option := unknownOption(args, "--x", "--y", "--scale", "--duration"); option != "" {
		return c.gestureOptionUnsupported("pinch", option, "drop it, or drop --prefer-driver so AXe runs the gesture")
	}
	if err := baguettePinch(ctx, c.routerWithout("axe"), target, spec); err != nil {
		return c.writeGestureError(err)
	}
	fields := map[string]string{
		"x":        formatNumber(x),
		"y":        formatNumber(y),
		"scale":    formatNumber(scale),
		"duration": strconv.Itoa(durationMs) + "ms",
		"driver":   "baguette",
	}
	addRotationFields(fields, hid)
	c.appendCurrentCommand("mav ui pinch "+strings.Join(args, " "), CommandResult{})
	return c.OK("ui.pinch", fields).Write(c.Stdout)
}

func (c CLI) uiRotate(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if flagPresent(args, "--hold") {
		return c.gestureOptionUnsupported("rotate", "--hold", "no driver can do it; drop the option")
	}
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "rotate", args); handled {
		return err
	}
	_ = opts
	if targetKind(cfg) != drivers.KindSim {
		return Fail("gesture_unsupported_on_device", map[string]string{"gesture": "rotate", "next": "use sim for multitouch"}).Write(c.Stdout)
	}
	params := gestureParamsFromArgs(args)
	x, err := parseRequiredFloat(params.X, "x")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	y, err := parseRequiredFloat(params.Y, "y")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	if strings.TrimSpace(params.Degrees) == "" {
		return Fail("gesture_invalid", map[string]string{"error": "degrees_missing"}).Write(c.Stdout)
	}
	degrees, err := parseRequiredFloat(params.Degrees, "degrees")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	duration := parseFlowDuration(params.Duration, 800*time.Millisecond)
	if duration <= 0 {
		return Fail("gesture_invalid", map[string]string{"error": "duration_invalid"}).Write(c.Stdout)
	}
	durationMs := int(duration / time.Millisecond)
	target := targetFromConfig(cfg)
	// Only the anchor moves. Degrees are an in-plane angle, and rotating the
	// coordinate frame does not change how far the fingers turn about it.
	hid := c.hidPoint(ctx, cfg, int(x), int(y))
	spec := drivers.RotateSpec{X: hid.X, Y: hid.Y, Degrees: degrees, DurationMs: durationMs}
	if option := unknownOption(args, "--x", "--y", "--degrees", "--angle", "--duration"); option != "" {
		return c.gestureOptionUnsupported("rotate", option, "drop it, or drop --prefer-driver so AXe runs the gesture")
	}
	if err := baguetteRotate(ctx, c.routerWithout("axe"), target, spec); err != nil {
		return c.writeGestureError(err)
	}
	fields := map[string]string{
		"x":        formatNumber(x),
		"y":        formatNumber(y),
		"degrees":  formatNumber(degrees),
		"duration": strconv.Itoa(durationMs) + "ms",
		"driver":   "baguette",
	}
	addRotationFields(fields, hid)
	c.appendCurrentCommand("mav ui rotate "+strings.Join(args, " "), CommandResult{})
	return c.OK("ui.rotate", fields).Write(c.Stdout)
}

func (c CLI) uiTwoFingerPan(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	if flagPresent(args, "--hold") {
		return c.gestureOptionUnsupported("twoFingerPan", "--hold", "no driver can do it; drop the option")
	}
	if handled, err := c.tryNativeUI(ctx, opts, cfg, "twoFingerPan", args); handled {
		return err
	}
	_ = opts
	if targetKind(cfg) != drivers.KindSim {
		return Fail("gesture_unsupported_on_device", map[string]string{"gesture": "twoFingerPan", "next": "use sim for multitouch"}).Write(c.Stdout)
	}
	params := gestureParamsFromArgs(args)
	x, err := parseRequiredFloat(params.X, "x")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	y, err := parseRequiredFloat(params.Y, "y")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	panX, err := parseOptionalFloat(params.PanX, 0, "panX")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	panY, err := parseOptionalFloat(params.PanY, 0, "panY")
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	if panX == 0 && panY == 0 {
		return Fail("gesture_invalid", map[string]string{"error": "pan_delta_missing"}).Write(c.Stdout)
	}
	duration := parseFlowDuration(params.Duration, 800*time.Millisecond)
	if duration <= 0 {
		return Fail("gesture_invalid", map[string]string{"error": "duration_invalid"}).Write(c.Stdout)
	}
	durationMs := int(duration / time.Millisecond)
	target := targetFromConfig(cfg)
	hid := c.hidPoint(ctx, cfg, int(x), int(y))
	hidPanX, hidPanY := hidVector(int(panX), int(panY), hid.Rotation)
	spec := drivers.TwoFingerPanSpec{X: hid.X, Y: hid.Y, PanX: hidPanX, PanY: hidPanY, DurationMs: durationMs}
	if option := unknownOption(args, "--x", "--y", "--pan-x", "--pan-y", "--duration"); option != "" {
		return c.gestureOptionUnsupported("twoFingerPan", option, "drop it, or drop --prefer-driver so AXe runs the gesture")
	}
	if err := baguetteTwoFingerPan(ctx, c.routerWithout("axe"), target, spec); err != nil {
		return c.writeGestureError(err)
	}
	fields := map[string]string{
		"x":        formatNumber(x),
		"y":        formatNumber(y),
		"pan_x":    formatNumber(panX),
		"pan_y":    formatNumber(panY),
		"duration": strconv.Itoa(durationMs) + "ms",
		"driver":   "baguette",
	}
	addRotationFields(fields, hid)
	c.appendCurrentCommand("mav ui twoFingerPan "+strings.Join(args, " "), CommandResult{})
	return c.OK("ui.twoFingerPan", fields).Write(c.Stdout)
}

func (c CLI) uiActions(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	_ = opts
	if targetKind(cfg) != drivers.KindSim {
		return Fail("gesture_unsupported_on_device", map[string]string{"gesture": "w3c_actions", "next": "use sim for multitouch"}).Write(c.Stdout)
	}
	path := flagValue(args, "--file")
	if path == "" {
		return Fail("gesture_invalid", map[string]string{"error": "actions_file_missing"}).Write(c.Stdout)
	}
	body, err := loadW3CActionsBody(c.Root, path)
	if err != nil {
		return Fail("gesture_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	target := targetFromConfig(cfg)
	if err := baguetteW3CActions(ctx, c.router(), target, body); err != nil {
		return c.writeGestureError(err)
	}
	c.appendCurrentCommand("mav ui actions --file "+path, CommandResult{})
	return c.OK("ui.actions", map[string]string{"driver": "baguette", "file": path}).Write(c.Stdout)
}

func (c CLI) gestureOptionUnsupported(gesture, option, next string) error {
	return Fail("gesture_option_unsupported", map[string]string{"gesture": gesture, "option": option, "next": next}).Write(c.Stdout)
}

func flagPresent(args []string, name string) bool {
	for _, arg := range args {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

func unknownOption(args []string, allowed ...string) string {
	for _, arg := range args {
		name, _, _ := strings.Cut(arg, "=")
		if strings.HasPrefix(name, "--") && !slices.Contains(allowed, name) {
			return name
		}
	}
	return ""
}

func (c CLI) writeGestureError(err error) error {
	return Fail("ui_gesture_failed", map[string]string{"driver": "baguette", "stderr": err.Error()}).Write(c.Stdout)
}

func (c CLI) uiWait(ctx context.Context, opts GlobalOptions, cfg Config, args []string) error {
	_ = cfg
	prefer, err := c.normalizePreferDriver(opts.PreferDriver)
	if err != nil {
		return Fail("prefer_driver_invalid", map[string]string{"usage": c.preferDriverUsage()}).Write(c.Stdout)
	}
	id := flagValue(args, "--id")
	text := flagValue(args, "--text")
	value := flagValue(args, "--value")
	if id == "" && text == "" && value == "" {
		return Fail("wait_target_missing", map[string]string{"usage": "mav ui wait --id ID | --text TEXT | --value VALUE"}).Write(c.Stdout)
	}
	timeout := 5 * time.Second
	if raw := flagValue(args, "--timeout"); raw != "" {
		if parsed := parseFlowDuration(raw, timeout); parsed > 0 {
			timeout = parsed
		}
	}
	params := map[string]string{"id": id, "text": text, "value": value, "timeout": timeout.String()}
	var fromSystem bool
	waiter := c
	waiter.systemMatchSink = &fromSystem
	if err := waiter.waitForFlowConditionWithPrefer(ctx, params, nil, prefer); err != nil {
		fields := map[string]string{}
		for key, raw := range params {
			if raw != "" {
				fields[key] = raw
			}
		}
		if extra := axTreeStuckFields(err); extra != nil {
			return Fail(axTreeStuckCode, mergeAXTreeStuckFields(fields, err)).Write(c.Stdout)
		}
		for key, raw := range c.webContentFields(ctx, cfg, []string{text, value}) {
			fields[key] = raw
		}
		return Fail("ui_wait_timeout", fields).Write(c.Stdout)
	}
	fields := map[string]string{}
	for key, raw := range params {
		if raw != "" && key != "timeout" {
			fields[key] = raw
		}
	}
	if fromSystem {
		fields["source"] = "system"
	}
	return c.OK("ui.wait", fields).Write(c.Stdout)
}

func (c CLI) uiScrollUntil(ctx context.Context, opts GlobalOptions, args []string) error {
	prefer, err := c.normalizePreferDriver(opts.PreferDriver)
	if err != nil {
		return Fail("prefer_driver_invalid", map[string]string{"usage": c.preferDriverUsage()}).Write(c.Stdout)
	}
	params := map[string]string{
		"id":        flagValue(args, "--id"),
		"text":      flagValue(args, "--text"),
		"value":     flagValue(args, "--value"),
		"direction": flagValue(args, "--direction"),
		"maxSwipes": flagValue(args, "--max-swipes"),
	}
	fields, err := c.scrollUntilFlowConditionWithPrefer(ctx, params, prefer)
	if err != nil {
		if fields == nil {
			fields = map[string]string{}
		}
		for key, value := range params {
			if value != "" {
				fields[key] = value
			}
		}
		return Fail(err.Error(), fields).Write(c.Stdout)
	}
	for key, value := range params {
		if value != "" {
			fields[key] = value
		}
	}
	return c.OK("ui.scrollUntil", fields).Write(c.Stdout)
}

func (c CLI) app(ctx context.Context, opts GlobalOptions, args []string) error {
	_ = opts
	if len(args) == 0 {
		return Fail("app_command_missing", map[string]string{"usage": "mav app list|kill"}).Write(c.Stdout)
	}
	cfg, cfgErr := c.mustLoadConfig()
	if cfgErr != nil {
		return c.failTargetCommand(cfgErr)
	}
	target := targetFromConfig(cfg)
	switch args[0] {
	case "list":
		driver, _, err := c.router().Route(ctx, drivers.CapAppList, target, "")
		if err != nil {
			return Fail("app_list_unsupported", nil).Write(c.Stdout)
		}
		utility, ok := driver.(drivers.DeviceUtilityDriver)
		if !ok {
			return Fail("app_list_unsupported", nil).Write(c.Stdout)
		}
		raw, err := utility.ListApps(ctx, target)
		if err != nil {
			return Fail("app_list_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		if opts.Raw {
			_, err = fmt.Fprint(c.Stdout, raw)
			return err
		}
		return c.OK("app.list", map[string]string{"driver": driver.ID(), "bytes": strconv.Itoa(len(raw))}).Write(c.Stdout)
	case "kill":
		bundle := flagValue(args[1:], "--bundle")
		if bundle == "" {
			bundle = cfg.BundleID
		}
		driver, _, err := c.router().Route(ctx, drivers.CapTerminate, target, "")
		if err != nil {
			return Fail("app_kill_unsupported", nil).Write(c.Stdout)
		}
		utility, ok := driver.(drivers.DeviceUtilityDriver)
		if !ok {
			return Fail("app_kill_unsupported", nil).Write(c.Stdout)
		}
		if err := utility.Terminate(ctx, target, bundle); err != nil {
			return Fail("app_kill_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		return c.OK("app.kill", map[string]string{"bundle": bundle, "driver": driver.ID()}).Write(c.Stdout)
	default:
		return Fail("app_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

func (c CLI) openURL(ctx context.Context, opts GlobalOptions, args []string) error {
	_ = opts
	if len(args) == 0 || strings.HasPrefix(args[0], "--") {
		return Fail("url_missing", map[string]string{"usage": "mav openURL URL"}).Write(c.Stdout)
	}
	cfg, cfgErr := c.mustLoadConfig()
	if cfgErr != nil {
		return c.failTargetCommand(cfgErr)
	}
	target := targetFromConfig(cfg)
	driver, _, err := c.router().Route(ctx, drivers.CapOpenURL, target, "")
	if err != nil {
		return Fail("open_url_unsupported", nil).Write(c.Stdout)
	}
	utility, ok := driver.(drivers.DeviceUtilityDriver)
	if !ok {
		return Fail("open_url_unsupported", nil).Write(c.Stdout)
	}
	if err := utility.OpenURL(ctx, target, args[0]); err != nil {
		return Fail("open_url_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
	}
	return c.OK("openURL", map[string]string{"url": args[0], "driver": driver.ID()}).Write(c.Stdout)
}

func (c CLI) location(ctx context.Context, opts GlobalOptions, args []string) error {
	_ = opts
	if len(args) == 0 {
		return Fail("location_command_missing", map[string]string{"usage": "mav location set LAT LON | reset"}).Write(c.Stdout)
	}
	cfg, cfgErr := c.mustLoadConfig()
	if cfgErr != nil {
		return c.failTargetCommand(cfgErr)
	}
	if targetKind(cfg) != drivers.KindMac {
		action := args[0]
		if action == "reset" {
			action = "clear"
		}
		req := Automation{Command: "location", Options: map[string]any{"Action": action}}
		switch args[0] {
		case "set":
			if len(args) != 3 {
				return c.automationFailure(fmt.Errorf("location set needs latitude and longitude"))
			}
			lat, e := strconv.ParseFloat(args[1], 64)
			if e != nil {
				return c.automationFailure(e)
			}
			lon, e := strconv.ParseFloat(args[2], 64)
			if e != nil {
				return c.automationFailure(e)
			}
			req.Options["Latitude"] = lat
			req.Options["Longitude"] = lon
		case "scenario":
			if len(args) != 2 {
				return c.automationFailure(fmt.Errorf("location scenario needs a name"))
			}
			req.Options["Scenario"] = args[1]
		case "reset", "scenarios":
			if len(args) != 1 {
				return c.automationFailure(fmt.Errorf("unexpected location arguments"))
			}
		default:
			return c.automationFailure(fmt.Errorf("unknown location action %q", args[0]))
		}
		return c.automationOutput(ctx, cfg, opts, req)
	}
	target := targetFromConfig(cfg)
	if targetKind(cfg) == drivers.KindDevice && len(args) > 0 && args[0] == "reset" {
		return Fail("location_reset_unsupported_on_device", nil).Write(c.Stdout)
	}
	driver, _, err := c.router().Route(ctx, drivers.CapLocation, target, "")
	if err != nil {
		return Fail("location_unsupported", locationUnsupportedFields(cfg)).Write(c.Stdout)
	}
	utility, ok := driver.(drivers.DeviceUtilityDriver)
	if !ok {
		return Fail("location_unsupported", locationUnsupportedFields(cfg)).Write(c.Stdout)
	}
	switch args[0] {
	case "set":
		if len(args) < 3 {
			return Fail("location_invalid", nil).Write(c.Stdout)
		}
		latitude, latErr := strconv.ParseFloat(args[1], 64)
		longitude, lonErr := strconv.ParseFloat(args[2], 64)
		if latErr != nil || lonErr != nil || latitude < -90 || latitude > 90 || longitude < -180 || longitude > 180 {
			return Fail("location_invalid", nil).Write(c.Stdout)
		}
		if err := utility.SetLocation(ctx, target, latitude, longitude); err != nil {
			return Fail("location_set_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		return c.OK("location.set", map[string]string{"latitude": args[1], "longitude": args[2], "driver": driver.ID()}).Write(c.Stdout)
	case "reset":
		if err := utility.ResetLocation(ctx, target); err != nil {
			code := "location_reset_failed"
			if targetKind(cfg) == drivers.KindDevice {
				code = "location_reset_unsupported_on_device"
			}
			return Fail(code, map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		return c.OK("location.reset", map[string]string{"driver": driver.ID()}).Write(c.Stdout)
	default:
		return Fail("location_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

func (c CLI) clipboard(ctx context.Context, opts GlobalOptions, args []string) error {
	_ = opts
	// The Mac's clipboard is the system's own, and the macOS driver already
	// served it: what failed was this gate, which treated everything that
	// was not a simulator as a physical device. On a real iPhone there is
	// still no way to read it.
	kindCfg, kindErr := c.mustLoadConfig()
	if kindErr != nil {
		return c.failTargetCommand(kindErr)
	}
	if kind := targetKind(kindCfg); kind != drivers.KindSim && kind != drivers.KindMac {
		return Fail("clipboard_unsupported_on_device", nil).Write(c.Stdout)
	}
	if len(args) == 0 {
		return Fail("clipboard_command_missing", map[string]string{"usage": "mav clipboard copy TEXT | read"}).Write(c.Stdout)
	}
	cfg, cfgErr := c.mustLoadConfig()
	if cfgErr != nil {
		return c.failTargetCommand(cfgErr)
	}
	target := targetFromConfig(cfg)
	driver, _, err := c.router().Route(ctx, drivers.CapClipboard, target, "")
	if err != nil {
		return Fail("clipboard_unsupported", nil).Write(c.Stdout)
	}
	utility, ok := driver.(drivers.DeviceUtilityDriver)
	if !ok {
		return Fail("clipboard_unsupported", nil).Write(c.Stdout)
	}
	switch args[0] {
	case "copy":
		if hasFlag(args[1:], "--stdin") || hasFlag(args[1:], "--file") {
			return c.automationCommand(ctx, opts, "clipboard", args[1:])
		}
		if len(args) < 2 {
			return Fail("clipboard_text_missing", nil).Write(c.Stdout)
		}
		text := strings.Join(args[1:], " ")
		if err := utility.ClipboardWrite(ctx, target, text); err != nil {
			return Fail("clipboard_copy_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		return c.OK("clipboard.copy", map[string]string{"chars": strconv.Itoa(len(text)), "driver": driver.ID()}).Write(c.Stdout)
	case "read":
		text, err := utility.ClipboardRead(ctx, target)
		if err != nil {
			return Fail("clipboard_read_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		if opts.Raw {
			_, err = fmt.Fprint(c.Stdout, text)
			return err
		}
		return c.OK("clipboard.read", map[string]string{"value": text, "driver": driver.ID()}).Write(c.Stdout)
	default:
		return Fail("clipboard_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

func (c CLI) capture(ctx context.Context, opts GlobalOptions, args []string) error {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	c.resolveConfigTools(&cfg)
	binding, _, bindErr := splitInputContext(args)
	if bindErr != nil {
		return c.automationFailure(bindErr)
	}
	cfg.InputContext = binding
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return c.failTargetCommand(err)
	}
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		run, err = NewProjectRunState(c.Root)
		if err != nil {
			return err
		}
		_ = SaveCurrentRun(c.Root, run)
	}
	prefer, err := c.normalizePreferDriver(opts.PreferDriver)
	if err != nil {
		return Fail("prefer_driver_invalid", map[string]string{"usage": c.preferDriverUsage()}).Write(c.Stdout)
	}
	path := uniqueCapturePath(run, flagValue(args, "--name"))
	result, err := c.captureScreenshotWith(ctx, cfg, path, routerPrefer(prefer))
	if err != nil {
		var native *drivers.DriverError
		if errors.As(err, &native) {
			return c.automationFailure(err)
		}
		return Fail("tool_missing", captureToolMissingFields(cfg)).Write(c.Stdout)
	}
	if result.Err != nil {
		fields := map[string]string{"stderr": firstLine(result.Stderr)}
		addSandboxNext(fields, result.Stderr)
		addMacScreenRecordingNext(fields, cfg, result.Stderr)
		return Fail("capture_failed", fields).Write(c.Stdout)
	}
	_ = os.WriteFile(filepath.Join(run.Dir, "latest_capture.txt"), []byte(path+"\n"), 0o644)
	return c.OK("capture", map[string]string{"file": path, "run": run.ID}).Write(c.Stdout)
}

// captureToolMissingFields names each platform's capture path. axe, idb and
// xcrun are all iOS; on a mac target the capture goes through cua-driver
// (window-bounded) or the system's screencapture (whole screen).
func captureToolMissingFields(cfg Config) map[string]string {
	if targetKind(cfg) == drivers.KindMac {
		return map[string]string{"tool": "cua-driver|screencapture", "next": "mav setup --install cua-driver"}
	}
	return map[string]string{"tool": "axe|idb|xcrun"}
}

// addMacScreenRecordingNext translates CGDisplay's `could not create image`
// into what it actually means on a mac target: the process doing the capture
// has no Screen Recording permission. The raw string sends the reader to
// debug displays; the permission panel is where the fix lives.
func addMacScreenRecordingNext(fields map[string]string, cfg Config, stderr string) {
	if targetKind(cfg) != drivers.KindMac {
		return
	}
	if !strings.Contains(strings.ToLower(stderr), "could not create image") {
		return
	}
	fields["cause"] = "screen_recording_permission_missing"
	fields["next"] = "grant Screen Recording to the capturing process in System Settings > Privacy & Security > Screen Recording, or install the permission-holding driver: mav setup --install cua-driver, then cua-driver permissions grant"
}

func uniqueCapturePath(run RunState, name string) string {
	dir := filepath.Join(run.Dir, "captures")
	base := safeFileName(name)
	if base == "step" && strings.TrimSpace(name) == "" {
		base = time.Now().UTC().Format("20060102T150405.000")
	}
	path := filepath.Join(dir, base+".png")
	if !exists(path) {
		return path
	}
	for i := 2; ; i++ {
		path = filepath.Join(dir, fmt.Sprintf("%s-%d.png", base, i))
		if !exists(path) {
			return path
		}
	}
}

func (c CLI) captureScreenshot(ctx context.Context, cfg Config, path string) (CommandResult, error) {
	return c.captureScreenshotWith(ctx, cfg, path, "")
}

// captureScreenshotWith is captureScreenshot honoring --prefer-driver. The
// prefer-less version exists because most calls are internal (failure fast
// path, flow steps) and there is no user flag to respect there.
func (c CLI) captureScreenshotWith(ctx context.Context, cfg Config, path, prefer string) (CommandResult, error) {
	if err := c.requireAXe2(ctx, cfg); err != nil {
		return CommandResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return CommandResult{}, err
	}
	target := targetFromConfig(cfg)
	if e := validateOperationContext("screenshot", target.InputContext); e != nil {
		return CommandResult{}, e
	}

	driver, _, err := c.router().Route(ctx, drivers.CapScreenshot, target, prefer)
	if err != nil {
		return CommandResult{}, fmt.Errorf("capture_tool_missing")
	}
	if e := validateContextDriver(driver, target); e != nil {
		return CommandResult{}, e
	}
	sd, ok := driver.(drivers.ScreenshotDriver)
	if !ok {
		return CommandResult{}, fmt.Errorf("capture_tool_missing")
	}
	if err := sd.Screenshot(ctx, target, drivers.ScreenshotSpec{OutPath: path}); err != nil {
		return CommandResult{Stderr: err.Error(), Err: err}, nil
	}
	return CommandResult{}, nil
}

// recordTargetCommandFailure writes the on-disk evidence for a run that
// never started because target_command did not name a simulator: a
// commands.jsonl entry with a non-zero Code (the trail records Code, not
// Err, so a zero one reads as a success), a run.json marking the run
// failed, and the report. Without it the only trace of the failure is the
// stdout line, which the consumer this failure was written for redirects to
// /dev/null.
func (c CLI) recordTargetCommandFailure(ctx context.Context, run RunState, flowName string, cause error, start time.Time) {
	appendCommand(run, "mav target_command", CommandResult{Code: 1, Err: cause})
	fields := map[string]string{"code": cause.Error(), "run": run.ID}
	var tcErr *targetCommandError
	if errors.As(cause, &tcErr) {
		for key, value := range tcErr.fields() {
			fields[key] = value
		}
	}
	runData, _ := json.MarshalIndent(map[string]any{
		"id": run.ID, "name": flowName, "status": "failed", "step": 0,
		"action": "target_command", "code": cause.Error(),
		"elapsed": time.Since(start).String(),
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(run.Dir, "run.json"), runData, 0o644)
	c.cleanupFailedFlow(ctx, run, fields)
}

func (c CLI) runFlow(ctx context.Context, opts GlobalOptions, args []string) error {
	if len(args) == 0 {
		return Fail("flow_missing", map[string]string{"usage": "mav run flow.yaml"}).Write(c.Stdout)
	}
	if isSuiteInvocation(args) {
		return c.runSuite(ctx, opts, args)
	}
	flow, err := LoadFlow(args[0])
	if err != nil {
		return Fail("flow_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	if os.Getenv("MAV_MATRIX_CHILD") == "" && len(repeatedFlagValues(args[1:], "--target")) > 0 {
		return c.runFlowMatrix(ctx, opts, args)
	}
	// Set on the CLI rather than forwarded per step: --skip-build is about
	// the artifact this whole invocation runs against, so every `open` the
	// flow dispatches has to see it, including the ones that never asked.
	c = c.withSkipBuild(hasFlag(args[1:], "--skip-build"))
	recordMocks, recordMocksErr := parseRecordMocksFlag(args[1:])
	if recordMocksErr != nil {
		return Fail("network_mock_record_mode_invalid", map[string]string{
			"error": recordMocksErr.Error(),
			"next":  "use --record-mocks (or --record-mocks=all|missing|none) or MAV_RECORD_MOCKS=all|missing|none",
		}).Write(c.Stdout)
	}
	c = c.withRecordMocks(recordMocks)
	// The tree cache lives for this run. A flow declares its route, so a
	// sequence of reads on one screen is the common shape and each of them
	// costs 320 ms otherwise.
	c = c.withTreeCache()
	// runFlow never reads .mav/current-run: an explicit --run reuses that run
	// (e.g. a second flow continuing evidence collection on a run a caller
	// already opened); otherwise it always creates a fresh run, so two
	// concurrent `mav run` invocations in the same repo never adopt each
	// other's run. The run is bound to c so every step this flow dispatches
	// (including `open`) resolves against it instead of the disk pointer.
	var run RunState
	requestedRunID := flagValue(args[1:], "--run")
	if requestedRunID != "" {
		run, err = c.resolveRun(requestedRunID)
		// LoadRun never stats an explicit id: it happily returns a RunState
		// pointing at a directory that was never created (a typo'd id,
		// a --run for a run that was never opened). Left unchecked, the
		// flow would "succeed" against a directory nothing ever writes to
		// -- exit 0, zero logs, zero commands.jsonl, zero run.json -- and
		// still clobber .mav/current-run with the bogus id on the way out.
		if err == nil {
			if _, statErr := os.Stat(run.Dir); statErr != nil {
				return Fail("run_not_found", map[string]string{"run": requestedRunID}).Write(c.Stdout)
			}
		}
	} else {
		run, err = NewProjectRunState(c.Root)
	}
	if err != nil {
		return err
	}
	c = c.withRun(run)
	// Publish current-run as soon as this run exists, not only on a clean
	// exit: a flow killed mid-run (Ctrl-C, SIGKILL, a hung step) must still
	// leave a pointer manual follow-up commands (mav logs/stop without
	// --run) can find, matching the pre-M1 behavior where `open` published
	// the pointer immediately. Guarded by publishCurrentRunIfSafe so it
	// never steals the pointer from a different run that's still live (see
	// its doc comment).
	c.publishCurrentRunIfSafe(run)
	bindings := flowExecBindings{}
	if err := bindFlowParameters(flow, args[1:], bindings); err != nil {
		return Fail("flow_params_invalid", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	start := time.Now()
	cfg, cfgErr := c.mustLoadConfig()
	if cfgErr != nil {
		// A failure MAV raises itself has to leave the same evidence a
		// failed recipe command does. The commands trail records Code, not
		// Err, so without an explicit entry (and a run.json) a run killed
		// here leaves nothing on disk at all -- and the case this failure
		// exists for is a script that pipes mav to /dev/null, which then
		// has a non-zero exit and nothing to look at afterwards.
		c.recordTargetCommandFailure(ctx, run, flow.Name, cfgErr, start)
		return c.failTargetCommand(cfgErr)
	}
	bindFlowTarget(cfg, bindings)
	if claimErr := c.claimFlowSimulator(cfg, run, hasFlag(args[1:], "--force")); claimErr != nil {
		return c.failFlowSimulatorClaim(ctx, run, flow.Name, claimErr, start)
	}
	defer releaseRunSimulatorLocks(run)
	stopTargetCommandKeepAlive := c.startTargetCommandKeepAlive(run, cfg, c.targetCommandInEffectForRun())
	defer stopTargetCommandKeepAlive()
	c, stopBackgroundProcesses := c.withBackgroundProcesses(run)
	defer stopBackgroundProcesses()
	// Which steps the flow declared optional and then failed. A green run
	// that quietly did not do half of what it says is worse than a red one,
	// so the pass line and run.json name them.
	skipped := []string{}
	for index, step := range flow.Steps {
		stepStart := time.Now()
		fields, err := c.executeFlowStepBoundWithOptions(ctx, opts, run, index+1, step, bindings)
		elapsed := time.Since(stepStart)
		if err != nil {
			// Same ordering as appendFlowStep, and for the same reason: a
			// step field named after one of these keys must not replace the
			// reason the step failed.
			failFields := map[string]string{}
			for key, value := range fields {
				failFields[key] = value
			}
			failFields["step"] = strconv.Itoa(index + 1)
			failFields["action"] = step.Action
			failFields["code"] = err.Error()
			failFields["elapsed"] = elapsed.String()
			failFields["run"] = run.ID
			// `skipped` on a fail line means run-level skipped optional
			// steps, the same thing run.json records. A step field of that
			// name is a different count and must not be mistaken for it.
			if len(skipped) > 0 {
				failFields["skipped"] = strconv.Itoa(len(skipped))
				failFields["skipped_steps"] = strings.Join(skipped, ",")
			} else {
				delete(failFields, "skipped")
			}
			runData, _ := json.MarshalIndent(map[string]any{
				"id": run.ID, "name": flow.Name, "status": "failed", "step": index + 1,
				"action": step.Action, "code": err.Error(), "elapsed": time.Since(start).String(),
				"outputs": flowVariableOutputs(bindings), "skipped": skipped,
			}, "", "  ")
			_ = os.WriteFile(filepath.Join(run.Dir, "run.json"), runData, 0o644)
			mockFields, _ := c.finishNetworkMock(run, false)
			for key, value := range mockFields {
				failFields[key] = value
			}
			c.cleanupFailedFlow(ctx, run, failFields)
			return Fail(err.Error(), failFields).Write(c.Stdout)
		}
		status := "ok"
		if fields["skipped"] == "true" {
			status = "skipped"
			skipped = append(skipped, strconv.Itoa(index+1)+":"+step.Action)
		}
		appendFlowStep(run, index+1, step.Action, elapsed, status, fields)
	}
	mockFields, mockErr := c.finishNetworkMock(run, true)
	if mockErr != nil {
		return c.failFlowOnNetworkMock(ctx, run, flow, mockFields, mockErr, start)
	}
	for _, step := range flow.Steps {
		if step.Action == "open" && step.Params["timeControl"] == "true" && step.Params["preserve"] != "true" {
			_ = c.withStdout(io.Discard).timeControl(ctx, GlobalOptions{}, []string{"reset"})
			break
		}
	}
	_ = c.withStdout(io.Discard).stop(ctx, GlobalOptions{}, []string{"--run", run.ID})
	outputs := flowVariableOutputs(bindings)
	if len(outputs) > 0 {
		data, _ := json.MarshalIndent(outputs, "", "  ")
		_ = os.WriteFile(filepath.Join(run.Dir, "outputs.json"), data, 0o644)
	}
	runData, _ := json.MarshalIndent(map[string]any{
		"id": run.ID, "name": flow.Name, "status": "passed", "steps": len(flow.Steps),
		"skipped": skipped,
		"elapsed": time.Since(start).String(), "outputs": outputs,
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(run.Dir, "run.json"), runData, 0o644)
	fields := map[string]string{"name": flow.Name, "run": run.ID, "dir": run.Dir, "steps": strconv.Itoa(len(flow.Steps)), "elapsed": time.Since(start).String()}
	if len(skipped) > 0 {
		fields["skipped"] = strconv.Itoa(len(skipped))
		fields["skipped_steps"] = strings.Join(skipped, ",")
		fields["next"] = "optional steps failed and were skipped; see status=skipped in " + run.Commands + " for the reason"
	}
	if len(outputs) > 0 {
		fields["outputs"] = filepath.Join(run.Dir, "outputs.json")
	}
	for key, value := range mockFields {
		fields[key] = value
	}
	// Re-publish current-run now that the run is fully done (already
	// published on entry above; see that comment). Reasserts ownership of
	// the pointer in case whatever it named when this run started has since
	// gone quiet, without ever stealing it from a run that's still live.
	c.publishCurrentRunIfSafe(run)
	return c.OK("run", fields).Write(c.Stdout)
}

func bindFlowParameters(flow Flow, args []string, bindings flowExecBindings) error {
	values := map[string]string{}
	for name, param := range flow.Params {
		values[name] = param.Default
	}
	for i := 0; i < len(args); i++ {
		var raw string
		switch {
		case args[i] == "--param":
			if i+1 >= len(args) {
				return fmt.Errorf("param_value_missing")
			}
			i++
			raw = args[i]
		case strings.HasPrefix(args[i], "--param="):
			raw = strings.TrimPrefix(args[i], "--param=")
		default:
			continue
		}
		pair := strings.SplitN(raw, "=", 2)
		if len(pair) != 2 || pair[0] == "" {
			return fmt.Errorf("param_invalid")
		}
		if _, ok := flow.Params[pair[0]]; !ok {
			return fmt.Errorf("param_unknown name=%s", pair[0])
		}
		values[pair[0]] = pair[1]
	}
	for name, param := range flow.Params {
		if param.Required && values[name] == "" {
			return fmt.Errorf("param_required name=%s", name)
		}
		bindings["params."+name] = newFlowExecBinding(values[name])
	}
	return nil
}

func bindFlowTarget(cfg Config, bindings flowExecBindings) {
	target := targetFromConfig(cfg)
	bindings["target.udid"] = newFlowExecBinding(target.UDID)
	bindings["target.name"] = newFlowExecBinding(target.Name)
	bindings["target.runtime"] = newFlowExecBinding(target.Runtime)
	bindings["target.kind"] = newFlowExecBinding(string(target.Kind))
}

func flowVariableOutputs(bindings flowExecBindings) map[string]string {
	out := map[string]string{}
	for key, binding := range bindings {
		if strings.HasPrefix(key, "vars.") {
			out[strings.TrimPrefix(key, "vars.")] = binding.Raw
		}
	}
	return out
}

type flowExecBinding struct {
	Raw     string
	JSON    any
	HasJSON bool
}

type flowExecBindings map[string]flowExecBinding

func newFlowExecBinding(raw string) flowExecBinding {
	trimmed := strings.TrimSpace(raw)
	binding := flowExecBinding{Raw: trimmed}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
		binding.JSON = decoded
		binding.HasJSON = true
	}
	return binding
}

func substituteExecBindingsInStep(step FlowStep, bindings flowExecBindings) (FlowStep, error) {
	return substituteExecBindingsInStepFields(step, bindings, true)
}

func substituteExecBindingsInStepHeader(step FlowStep, bindings flowExecBindings) (FlowStep, error) {
	return substituteExecBindingsInStepFields(step, bindings, false)
}

func substituteExecBindingsInAfter(after *FlowAfter, bindings flowExecBindings) (*FlowAfter, error) {
	if after == nil {
		return nil, nil
	}
	prepared := *after
	var err error
	prepared.Observe, err = substituteExecBindings(after.Observe, bindings)
	if err != nil {
		return nil, err
	}
	if after.Wait != nil {
		wait := *after.Wait
		for _, field := range []*string{&wait.ID, &wait.Text, &wait.TextContains, &wait.Value, &wait.ChangedFrom, &wait.Timeout} {
			*field, err = substituteExecBindings(*field, bindings)
			if err != nil {
				return nil, err
			}
		}
		for i := range wait.Any {
			wait.Any[i], err = substituteExecBindingsInCondition(wait.Any[i], bindings)
			if err != nil {
				return nil, err
			}
		}
		for i := range wait.All {
			wait.All[i], err = substituteExecBindingsInCondition(wait.All[i], bindings)
			if err != nil {
				return nil, err
			}
		}
		if wait.Not != nil {
			value, subErr := substituteExecBindingsInCondition(*wait.Not, bindings)
			if subErr != nil {
				return nil, subErr
			}
			wait.Not = &value
		}
		prepared.Wait = &wait
	}
	return &prepared, nil
}

func substituteExecBindingsInStepFields(step FlowStep, bindings flowExecBindings, includeDo bool) (FlowStep, error) {
	prepared := step
	if step.Automation != nil {
		req, e := transformAutomationStrings(*step.Automation, func(value string) (string, error) { return substituteExecBindings(value, bindings) })
		if e != nil {
			return FlowStep{}, e
		}
		prepared.Automation = &req
	}

	var err error
	if step.Params != nil {
		prepared.Params = make(map[string]string, len(step.Params))
	}
	for key, value := range step.Params {
		prepared.Params[key], err = substituteExecBindings(value, bindings)
		if err != nil {
			return FlowStep{}, err
		}
	}
	prepared.Launch, err = mapLaunchExtras(step.Launch, func(value string) (string, error) { return substituteExecBindings(value, bindings) })
	if err != nil {
		return FlowStep{}, err
	}
	prepared.Where, err = substituteBindingsInSelector(step.Where, bindings)
	if err != nil {
		return FlowStep{}, err
	}
	prepared.After, err = substituteExecBindingsInAfter(step.After, bindings)
	if err != nil {
		return FlowStep{}, err
	}
	if step.Any != nil {
		prepared.Any = make([]FlowCondition, len(step.Any))
	}
	for i := range step.Any {
		prepared.Any[i], err = substituteExecBindingsInCondition(step.Any[i], bindings)
		if err != nil {
			return FlowStep{}, err
		}
	}
	if step.All != nil {
		prepared.All = make([]FlowCondition, len(step.All))
	}
	for i := range step.All {
		prepared.All[i], err = substituteExecBindingsInCondition(step.All[i], bindings)
		if err != nil {
			return FlowStep{}, err
		}
	}
	if step.Not != nil {
		value, subErr := substituteExecBindingsInCondition(*step.Not, bindings)
		if subErr != nil {
			return FlowStep{}, subErr
		}
		prepared.Not = &value
	}
	if prepared.Compare, err = substituteExecBindingsInComparisons(step.Compare, bindings); err != nil {
		return FlowStep{}, err
	}
	if includeDo {
		if step.Do != nil {
			prepared.Do = make([]FlowStep, len(step.Do))
		}
		for i := range step.Do {
			prepared.Do[i], err = substituteExecBindingsInStep(step.Do[i], bindings)
			if err != nil {
				return FlowStep{}, err
			}
		}
	}
	return prepared, nil
}

func substituteExecBindingsInCondition(condition FlowCondition, bindings flowExecBindings) (FlowCondition, error) {
	var err error
	if condition.Text, err = substituteExecBindings(condition.Text, bindings); err != nil {
		return FlowCondition{}, err
	}
	if condition.ID, err = substituteExecBindings(condition.ID, bindings); err != nil {
		return FlowCondition{}, err
	}
	if condition.Value, err = substituteExecBindings(condition.Value, bindings); err != nil {
		return FlowCondition{}, err
	}
	if condition.ChangedFrom, err = substituteExecBindings(condition.ChangedFrom, bindings); err != nil {
		return FlowCondition{}, err
	}
	selector, err := substituteBindingsInSelector(condition.Selector(), bindings)
	if err != nil {
		return FlowCondition{}, err
	}
	condition.ID = selector.ID
	condition.Text = selector.Text
	condition.TextContains = selector.TextContains
	condition.TextStartsWith = selector.TextStartsWith
	condition.TextRegex = selector.TextRegex
	condition.Value = selector.Value
	condition.ValueContains = selector.ValueContains
	condition.Role = selector.Role
	condition.Bounds = selector.Bounds
	condition.Near = selector.Near
	condition.ParentOf = selector.ParentOf
	condition.Inside = selector.Inside
	return condition, nil
}

func substituteBindingsInSelector(selector Selector, bindings flowExecBindings) (Selector, error) {
	var err error
	fields := []*string{
		&selector.ID, &selector.Text, &selector.TextContains, &selector.TextStartsWith,
		&selector.TextRegex, &selector.Value, &selector.ValueContains, &selector.Role,
		&selector.Bounds,
	}
	for _, field := range fields {
		*field, err = substituteExecBindings(*field, bindings)
		if err != nil {
			return Selector{}, err
		}
	}
	if selector.Near != nil {
		near := *selector.Near
		near.Where, err = substituteBindingsInSelector(near.Where, bindings)
		if err != nil {
			return Selector{}, err
		}
		selector.Near = &near
	}
	if selector.ParentOf != nil {
		parent, subErr := substituteBindingsInSelector(*selector.ParentOf, bindings)
		if subErr != nil {
			return Selector{}, subErr
		}
		selector.ParentOf = &parent
	}
	if selector.Inside != nil {
		inside, subErr := substituteBindingsInSelector(*selector.Inside, bindings)
		if subErr != nil {
			return Selector{}, subErr
		}
		selector.Inside = &inside
	}
	return selector, nil
}

func substituteExecBindings(value string, bindings flowExecBindings) (string, error) {
	out := value
	searchFrom := 0
	for {
		if searchFrom >= len(out) {
			return out, nil
		}
		start := strings.Index(out[searchFrom:], "${")
		if start < 0 {
			return out, nil
		}
		start += searchFrom
		end := strings.Index(out[start:], "}")
		if end < 0 {
			return "", fmt.Errorf("exec_binding_invalid")
		}
		end += start
		expr := out[start+len("${") : end]
		replacement, known, err := resolveFlowBinding(expr, bindings)
		if err != nil {
			return "", err
		}
		if !known {
			// Not a recognized flow binding (e.g. a shell variable meant
			// for an exec step) - leave the literal ${...} untouched.
			searchFrom = end + 1
			continue
		}
		out = out[:start] + replacement + out[end+1:]
		searchFrom = start + len(replacement)
	}
}

// resolveFlowBinding resolves ${expr} against known flow bindings. The
// second return value reports whether expr was recognized as a binding at
// all; unrecognized expressions (e.g. plain shell variables used in an exec
// step) are left untouched by the caller instead of failing the flow.
func resolveFlowBinding(expr string, bindings flowExecBindings) (string, bool, error) {
	if strings.HasPrefix(expr, "exec.") {
		value, err := resolveExecBinding(strings.TrimPrefix(expr, "exec."), bindings)
		return value, true, err
	}
	if binding, ok := bindings[expr]; ok {
		return binding.Raw, true, nil
	}
	if strings.HasPrefix(expr, "params.") || strings.HasPrefix(expr, "vars.") || strings.HasPrefix(expr, "target.") {
		return "", true, fmt.Errorf("flow_binding_missing name=%s", expr)
	}
	return "", false, nil
}

func resolveExecBinding(expr string, bindings flowExecBindings) (string, error) {
	name := expr
	path := ""
	if dot := strings.Index(expr, "."); dot >= 0 {
		name = expr[:dot]
		path = expr[dot+1:]
	}
	if name == "" {
		return "", fmt.Errorf("exec_binding_invalid")
	}
	binding, ok := bindings[name]
	if !ok {
		return "", fmt.Errorf("exec_binding_missing name=%s", name)
	}
	if path == "" {
		return binding.Raw, nil
	}
	if !binding.HasJSON {
		return "", fmt.Errorf("exec_json_path_missing name=%s path=%s", name, path)
	}
	value, ok := lookupExecJSONPath(binding.JSON, strings.Split(path, "."))
	if !ok {
		return "", fmt.Errorf("exec_json_path_missing name=%s path=%s", name, path)
	}
	return execBindingValueString(value), nil
}

func lookupExecJSONPath(value any, parts []string) (any, bool) {
	current := value
	for _, part := range parts {
		if part == "" {
			return nil, false
		}
		switch typed := current.(type) {
		case map[string]any:
			next, ok := typed[part]
			if !ok {
				return nil, false
			}
			current = next
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(typed) {
				return nil, false
			}
			current = typed[index]
		default:
			return nil, false
		}
	}
	return current, true
}

func execBindingValueString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return ""
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return fmt.Sprint(typed)
		}
		return string(data)
	}
}

func validExecBindingName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		alpha := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		digit := r >= '0' && r <= '9'
		if alpha || r == '_' || i > 0 && (digit || r == '-') {
			continue
		}
		return false
	}
	return true
}

func (c CLI) executeFlowStepBound(ctx context.Context, run RunState, index int, step FlowStep, bindings flowExecBindings) (map[string]string, error) {
	return c.executeFlowStepBoundWithOptions(ctx, GlobalOptions{}, run, index, step, bindings)
}

func (c CLI) flowStepPreferDriver(opts GlobalOptions, step FlowStep) (string, error) {
	prefer := opts.PreferDriver
	if step.Params != nil && step.Params["prefer-driver"] != "" {
		prefer = step.Params["prefer-driver"]
	}
	return c.normalizePreferDriver(prefer)
}

func (c CLI) executeFlowStepBoundWithOptions(ctx context.Context, opts GlobalOptions, run RunState, index int, step FlowStep, bindings flowExecBindings) (map[string]string, error) {
	policy := step.OnFailure
	if policy.Strategy == "" {
		if step.Params["optional"] == "true" {
			policy.Strategy = "skip"
		} else {
			policy.Strategy = "abort"
		}
	}
	attempts := 1
	if policy.Strategy == "retry" {
		attempts = policy.MaxAttempts
		if attempts <= 0 {
			attempts = 3
		}
	}
	delay := parseFlowDuration(policy.Delay, 300*time.Millisecond)
	if delay < 0 {
		delay = 0
	}
	backoff := policy.Backoff
	if backoff == 0 {
		backoff = 1
	}
	var fields map[string]string
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		fields, err = c.executeFlowStepBoundOnceWithOptions(ctx, opts, run, index, step, bindings)
		if err == nil {
			if fields == nil {
				fields = map[string]string{}
			}
			fields["attempts"] = strconv.Itoa(attempt)
			if step.After != nil {
				after, afterErr := substituteExecBindingsInAfter(step.After, bindings)
				if afterErr != nil {
					return fields, afterErr
				}
				afterFields, afterErr := c.executeFlowAfter(ctx, run, after)
				for key, value := range afterFields {
					fields["after_"+key] = value
				}
				err = afterErr
				if err != nil && !isReadOnlyFlowAction(step.Action) {
					fields["delivery"] = "sent"
					fields["retry"] = "unsafe"
				}
			}
			if err == nil {
				return fields, nil
			}
		}
		if !inputRetrySafe(err) || fields["retry"] == "unsafe" {
			break
		}
		if policy.Strategy == "skip" {
			if fields == nil {
				fields = map[string]string{}
			}
			fields["skipped"] = "true"
			fields["error"] = err.Error()
			return fields, nil
		}
		if fields["retry"] == "unsafe" || !inputRetrySafe(err) || policy.Strategy != "retry" || !retryPolicyMatches(policy, err) || attempt == attempts {
			break
		}
		appendFlowStep(run, index, step.Action+".retry", 0, "retry", map[string]string{
			"attempt": strconv.Itoa(attempt), "code": err.Error(),
		})
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fields, ctx.Err()
		case <-timer.C:
		}
		delay = time.Duration(float64(delay) * backoff)
	}
	return fields, err
}

func retryPolicyMatches(policy FailurePolicy, err error) bool {
	if err == nil || len(policy.RetryOn) == 0 {
		return err != nil
	}
	for _, code := range policy.RetryOn {
		if err.Error() == code || strings.Contains(err.Error(), code) {
			return true
		}
	}
	return false
}

func (c CLI) executeFlowStepBoundOnceWithOptions(ctx context.Context, opts GlobalOptions, run RunState, index int, step FlowStep, bindings flowExecBindings) (map[string]string, error) {
	if step.Action == "when" {
		prepared, err := substituteExecBindingsInStepHeader(step, bindings)
		if err != nil {
			return nil, err
		}
		return c.executeWhenFlowStepBoundWithOptions(ctx, opts, run, index, prepared, bindings)
	}
	if step.Action == "whileNotVisible" {
		prepared, err := substituteExecBindingsInStepHeader(step, bindings)
		if err != nil {
			return nil, err
		}
		return c.executeWhileNotVisibleFlowStepBoundWithOptions(ctx, opts, run, index, prepared, bindings)
	}
	if step.Action == "repeat" {
		prepared, err := substituteExecBindingsInStepHeader(step, bindings)
		if err != nil {
			return nil, err
		}
		return c.executeRepeatFlowStepBoundWithOptions(ctx, opts, run, index, prepared, bindings)
	}
	if step.Action == "evidence.start" && flowBoolParam(step.Params, "network") {
		args := []string{"--run", run.ID, "--network"}
		if port := step.Params["port"]; port != "" {
			args = append(args, "--port", port)
		}
		err := c.withStdout(io.Discard).evidenceStart(ctx, GlobalOptions{}, args)
		return map[string]string{"run": run.ID, "network": "true"}, outputErr(err, "evidence_start_failed")
	}
	prepared, err := substituteExecBindingsInStep(step, bindings)
	if err != nil {
		return nil, err
	}
	switch prepared.Action {
	case "exec":
		if flowBoolParam(prepared.Params, "background") {
			return c.startBackgroundExecStep(ctx, run, index, prepared.Params, bindings)
		}
		if out := prepared.Params["out"]; out != "" && !validExecBindingName(out) {
			return map[string]string{"out": out}, fmt.Errorf("exec_out_invalid")
		}
		fields, raw, err := c.execFlowShellOutput(ctx, run, index, prepared.Params)
		if err != nil {
			return fields, err
		}
		if out := prepared.Params["out"]; out != "" {
			if strings.TrimSpace(raw) == "" {
				fields["out"] = out
				return fields, fmt.Errorf("exec_output_missing")
			}
			bindings[out] = newFlowExecBinding(raw)
			fields["out"] = out
		}
		return fields, nil
	case "extract":
		fields, value, err := c.extractFlowValue(ctx, prepared)
		if err != nil {
			return fields, err
		}
		name := prepared.Params["name"]
		if !validExecBindingName(name) {
			return fields, fmt.Errorf("extract_name_invalid")
		}
		bindings["vars."+name] = newFlowExecBinding(value)
		fields["name"] = name
		return fields, nil
	default:
		return c.executeFlowStepWithOptions(ctx, opts, run, index, prepared)
	}
}

func (c CLI) extractFlowValue(ctx context.Context, step FlowStep) (map[string]string, string, error) {
	cfg, cfgErr := c.mustLoadConfig()
	if cfgErr != nil {
		return nil, "", cfgErr
	}
	described, err := c.describeUITree(ctx, cfg, "auto", false)
	if err != nil || described.Result.Err != nil {
		return nil, "", fmt.Errorf("tree_failed")
	}
	matches, err := MatchElements(ExtractElements(described.Result.Stdout), flowStepSelector(step))
	if err != nil {
		return nil, "", err
	}
	if len(matches) == 0 {
		return nil, "", fmt.Errorf("selector_not_found")
	}
	if len(matches) > 1 {
		return map[string]string{"matches": strconv.Itoa(len(matches))}, "", fmt.Errorf("selector_ambiguous")
	}
	el := matches[0]
	var value string
	switch step.Params["field"] {
	case "", "text":
		value = elementText(el)
	case "id":
		value = el.ID
	case "value":
		value = el.Value
	case "role":
		value = el.Role
	case "frame":
		value = el.Frame
	default:
		return nil, "", fmt.Errorf("extract_field_invalid")
	}
	if pattern := step.Params["regex"]; pattern != "" {
		rx, compileErr := regexp.Compile(pattern)
		if compileErr != nil {
			return nil, "", fmt.Errorf("extract_regex_invalid")
		}
		match := rx.FindStringSubmatch(value)
		if len(match) == 0 {
			return nil, "", fmt.Errorf("extract_regex_no_match")
		}
		if len(match) > 1 {
			value = match[1]
		} else {
			value = match[0]
		}
	}
	return map[string]string{"field": step.Params["field"], "value": value}, value, nil
}

func flowStepSelector(step FlowStep) Selector {
	if !step.Where.IsZero() {
		return step.Where
	}
	return selectorFromLegacy(step.Params)
}

func (c CLI) executeFlowAfter(ctx context.Context, run RunState, after *FlowAfter) (map[string]string, error) {
	fields := map[string]string{}
	if after == nil {
		return fields, nil
	}
	if after.Wait != nil {
		params := map[string]string{
			"id": after.Wait.ID, "text": after.Wait.Text,
			"value": after.Wait.Value, "changedFrom": after.Wait.ChangedFrom,
			"timeout": after.Wait.Timeout,
		}
		all := after.Wait.All
		if after.Wait.TextContains != "" {
			all = append(all, FlowCondition{TextContains: after.Wait.TextContains})
		}
		if after.Wait.Stable {
			all = append(all, FlowCondition{Stable: true})
		}
		if err := c.waitForConditionSet(ctx, params, after.Wait.Any, all, after.Wait.Not, "auto"); err != nil {
			return mergeAXTreeStuckFields(fields, err), err
		}
		fields["wait"] = "ok"
	}
	switch after.Observe {
	case "", "none":
	case "agent", "tree", "delta":
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return fields, cfgErr
		}
		described, err := c.describeUITree(ctx, cfg, "auto", false)
		if err != nil || described.Result.Err != nil {
			return fields, fmt.Errorf("tree_failed")
		}
		elements := ExtractElements(described.Result.Stdout)
		fields["observe"] = after.Observe
		fields["nodes"] = strconv.Itoa(len(elements))
		if after.Observe == "delta" {
			previous := loadFastPathTree(run)
			delta := TreeDiff(previous, elements)
			data, _ := json.Marshal(delta)
			path := filepath.Join(run.Dir, fmt.Sprintf("step-%d-delta.json", len(LoadEvidenceSteps(run))+1))
			_ = os.WriteFile(path, data, 0o644)
			fields["delta"] = path
			_ = saveFastPathTree(run, elements)
		}
	default:
		return fields, fmt.Errorf("observe_invalid")
	}
	return fields, nil
}

func (c CLI) executeFlowStep(ctx context.Context, run RunState, index int, step FlowStep) (map[string]string, error) {
	return c.executeFlowStepWithOptions(ctx, GlobalOptions{}, run, index, step)
}

// flowStepTargetFailure turns a target_command resolution error into the
// (fields, err) pair a flow step reports. err.Error() becomes the run's
// `code=`, and the fields carry the command, the timeout and fallback=none,
// so a required target_command that did not deliver is as legible inside a
// flow as it is on a standalone command.
func flowStepTargetFailure(step FlowStep, err error) (map[string]string, error) {
	fields := copyParams(step.Params)
	var tcErr *targetCommandError
	if errors.As(err, &tcErr) {
		for key, value := range tcErr.fields() {
			fields[key] = value
		}
	}
	return fields, err
}

func (c CLI) executeFlowStepWithOptions(ctx context.Context, opts GlobalOptions, run RunState, index int, step FlowStep) (map[string]string, error) {
	if step.Action == "goto" {
		return nil, fmt.Errorf("goto_removed: use a goal step and succeededWhen instead of arrivedWhen")
	}
	// Anything that is not a read dirties the tree cache, on the way in and on
	// the way out. Both, because a gesture reads the screen itself to resolve
	// what it is acting on, and that read describes the screen BEFORE the
	// gesture: without the second invalidation it would be served to the step
	// after it as if it were current.
	// Read before invalidating: this says whether anything has moved EARLIER in
	// the run, which is what decides whether there is anything to settle.
	somethingMovedEarlier := c.trees.generation() > 0
	if !isReadOnlyFlowAction(step.Action) {
		c.trees.invalidate()
		defer c.trees.invalidate()
	}
	prefer, preferErr := c.flowStepPreferDriver(opts, step)
	if preferErr != nil {
		return copyParams(step.Params), preferErr
	}
	// goal verifies fresh evidence inside its own loop and reads many times
	// between its own taps -- settling it from out here would pay for a read it
	// is about to invalidate.
	if step.Action != "goal" && somethingMovedEarlier {
		c.settleBeforeFlowStep(ctx, step, prefer)
	}
	switch step.Action {
	case "automation":
		cfg, err := c.mustLoadConfig()
		if err != nil {
			return flowStepTargetFailure(step, err)
		}
		result, driver, err := c.executeAutomation(ctx, cfg, prefer, *step.Automation)
		fields := map[string]string{"driver": driver}
		if result.Receipt != nil {
			b, _ := json.Marshal(result.Receipt)
			fields["receipt"] = string(b)
		}
		if len(result.Envelope) > 0 {
			path := filepath.Join(run.Dir, fmt.Sprintf("step-%d-automation.json", index))
			if e := os.WriteFile(path, result.Envelope, 0600); e != nil {
				fields["evidence_error"] = e.Error()
				if err == nil && !automationIsReadOnly(*step.Automation) {
					return fields, &drivers.DriverError{Code: "evidence_write_failed", Message: e.Error(), Delivery: drivers.DeliverySent}
				}
				if err == nil {
					return fields, e
				}
			}
			fields["evidence"] = path
		}
		if err != nil {
			var native *drivers.DriverError
			if errors.As(err, &native) {
				fields["delivery"] = string(native.Delivery)
				if native.Delivery != drivers.DeliveryNotSent {
					fields["retry"] = "unsafe"
				}
			}
		}
		return fields, err

	case "open":
		args := flowArgs(step.Params, "--device", "device", "--ios", "ios", "--udid", "udid", "--locale", "locale", "--language", "language", "--fixture", "fixture", "--permissions", "permissions")
		if step.Params["clearState"] == "true" {
			args = append(args, "--clear-state")
		}
		if step.Params["skipBuild"] == "true" {
			args = append(args, "--skip-build")
		}
		if step.Params["timeControl"] == "true" {
			args = append(args, "--time-control")
			if step.Params["preserve"] == "true" {
				args = append(args, "--preserve-time")
			}
		}
		var out bytes.Buffer
		err := c.withStdout(&out).withLaunchExtras(step.Launch).open(ctx, GlobalOptions{}, args)
		fields := map[string]string{"run": run.ID}
		stepErr := commandOutputErr(err, out.String(), "open_failed")
		// The step's code stays open_failed, like every other command wrapped
		// into a flow step. But open's own fail line carries the code and the
		// remedy (build_skipped_app_missing, "rerun without --skip-build"),
		// and it used to die inside this buffer, leaving an open_failed with
		// nothing behind it.
		if stepErr != nil {
			if detail := firstLine(strings.TrimSpace(out.String())); detail != "" {
				fields["detail"] = detail
			}
		}
		return fields, stepErr
	case "goal":
		return c.executeGoalFlowStep(ctx, opts, step)
	case "when":
		return c.executeWhenFlowStepBoundWithOptions(ctx, opts, run, index, step, nil)
	case "whileNotVisible":
		return c.executeWhileNotVisibleFlowStepBoundWithOptions(ctx, opts, run, index, step, nil)
	case "repeat":
		return c.executeRepeatFlowStepBoundWithOptions(ctx, opts, run, index, step, nil)
	case "tree":
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		described, err := c.describeUITree(ctx, cfg, prefer, false)
		if err != nil || described.Result.Err != nil {
			return map[string]string{"driver": prefer}, fmt.Errorf("tree_failed")
		}
		elements := ExtractElements(described.Result.Stdout)
		selector := flowStepSelector(step)
		if !selector.IsZero() {
			elements, err = MatchElements(elements, selector)
			if err != nil {
				return nil, err
			}
		}
		max := len(elements)
		if raw := step.Params["max"]; raw != "" {
			if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed >= 0 && parsed < max {
				max = parsed
			}
		}
		fields := map[string]string{"driver": described.Driver, "nodes": strconv.Itoa(max)}
		treeData, _ := json.MarshalIndent(elements[:max], "", "  ")
		treePath := filepath.Join(run.Dir, fmt.Sprintf("step-%d-tree.json", index))
		_ = os.WriteFile(treePath, treeData, 0o644)
		fields["tree"] = treePath
		if step.Params["since"] != "" {
			previous := loadFastPathTree(run)
			delta := TreeDiff(previous, elements[:max])
			data, _ := json.Marshal(delta)
			path := filepath.Join(run.Dir, fmt.Sprintf("step-%d-tree-delta.json", index))
			_ = os.WriteFile(path, data, 0o644)
			fields["delta"] = path
		}
		_ = saveFastPathTree(run, elements[:max])
		return fields, nil
	case "tap":
		args := append(selectorCLIArgs(flowStepSelector(step)), flowArgs(step.Params, "--x", "x", "--y", "y")...)
		var out bytes.Buffer
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		// The tap runs into a private buffer, so the ok line that would
		// carry the tree-fallback diagnosis is discarded. The sink threads
		// it back out; without it a flow tap on a machine with a broken
		// selector path records a plain tap and the agent never learns.
		var fallback map[string]string
		sub := c.withStdout(&out)
		sub.tapFallbackSink = &fallback
		err := sub.uiTap(ctx, GlobalOptions{PreferDriver: prefer}, cfg, args)
		fields := copyParams(step.Params)
		for _, key := range []string{"selector_via", "selector_error", "source", "next"} {
			if value := fallback[key]; value != "" && fields[key] == "" {
				fields[key] = value
			}
		}
		// An optional tap is skipped by the shared failure policy, like
		// every other optional step. Swallowing the error here instead
		// dropped the reason on the floor: the run recorded skipped=true
		// with no cause and finished green, so a flow that never tapped
		// anything read exactly like one that did.
		return fields, commandOutputErr(err, out.String(), "tap_failed")
	case "verify":
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		elements, readErr := c.readElementsForFind(ctx, cfg, prefer)
		if readErr != nil {
			return map[string]string{"ask": step.Params["ask"]}, readErr
		}
		// The verdict decides this step and nothing else. Whether the flow
		// moved on, and whether it arrived, are decided in code by
		// screenFingerprint and by the selector - never by asking.
		return c.runVerifyStep(ctx, elements, step.Params["ask"])
	case "doubleTap":
		args := append(selectorCLIArgs(flowStepSelector(step)), flowArgs(step.Params, "--x", "x", "--y", "y", "--duration", "duration")...)
		var out bytes.Buffer
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(&out).uiDoubleTap(ctx, GlobalOptions{PreferDriver: prefer}, cfg, args)
		return copyParams(step.Params), commandOutputErr(err, out.String(), "double_tap_failed")
	case "type":
		text, textFields, textErr := c.resolveFlowStepText(ctx, step)
		if textErr != nil {
			return textFields, textErr
		}
		var out bytes.Buffer
		// Only an explicit selector targets a tap before typing; the legacy
		// params fallback would resurrect "text" (the content to type) as a
		// tap target here.
		args := append([]string{text}, selectorCLIArgs(step.Where)...)
		if delay := strings.TrimSpace(step.Params["delayPerChar"]); delay != "" {
			args = append(args, typeDelayFlag, delay)
		}
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(&out).uiType(ctx, GlobalOptions{PreferDriver: prefer}, cfg, args)
		fields := map[string]string{"chars": strconv.Itoa(len(text))}
		// Which input was used, and whether a model named it. The value
		// itself never goes on the record: it is the flow author's, and a
		// step record is read by whoever reads the run.
		for key, value := range textFields {
			fields[key] = value
		}
		if prefer != "" {
			fields["driver"] = prefer
		}
		return fields, commandOutputErr(err, out.String(), "type_failed")
	case "erase":
		// A `where` carrying words replaces the legacy params rather than
		// joining them: erase reads `--text` as how much to delete and the
		// selector reads it as a predicate, and one flag cannot be both. A
		// structural `where` is still ignored here, as it always was, so no
		// existing step changes what it deletes.
		var args []string
		if step.Where.Find != "" {
			args = selectorCLIArgs(step.Where)
		} else {
			args = flowArgs(step.Params, "--id", "id", "--text", "text", "--value", "value", "--focused", "focused")
		}
		var out bytes.Buffer
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(&out).uiErase(ctx, GlobalOptions{PreferDriver: prefer}, cfg, args)
		return copyParams(step.Params), commandOutputErr(err, out.String(), "erase_failed")
	case "hideKeyboard":
		var out bytes.Buffer
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(&out).uiHideKeyboard(ctx, GlobalOptions{}, cfg, nil)
		return map[string]string{"driver": "baguette"}, commandOutputErr(err, out.String(), "hide_keyboard_failed")
	case "swipe":
		args := flowArgs(step.Params, "--direction", "direction", "--start-x", "startX", "--start-y", "startY", "--end-x", "endX", "--end-y", "endY")
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiSwipe(ctx, GlobalOptions{PreferDriver: prefer}, cfg, args)
		return copyParams(step.Params), outputErr(err, "swipe_failed")
	case "drag":
		args := flowArgs(step.Params, "--start-x", "startX", "--start-y", "startY", "--end-x", "endX", "--end-y", "endY", "--duration", "duration")
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiDrag(ctx, GlobalOptions{}, cfg, args)
		return copyParams(step.Params), outputErr(err, "drag_failed")
	case "dragPath":
		args := []string{}
		for _, point := range step.Points {
			raw := strconv.Itoa(point.X) + "," + strconv.Itoa(point.Y)
			duration := point.Duration
			if duration == "" && point.DurationMs > 0 {
				duration = strconv.Itoa(point.DurationMs) + "ms"
			}
			if duration != "" {
				raw += ":" + duration
			}
			args = append(args, "--point", raw)
		}
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiDragPath(ctx, GlobalOptions{}, cfg, args)
		return map[string]string{"points": strconv.Itoa(len(step.Points))}, outputErr(err, "drag_path_failed")
	case "toggle":
		args := append(selectorCLIArgs(flowStepSelector(step)), flowArgs(step.Params, "--state", "state")...)
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiToggle(ctx, GlobalOptions{PreferDriver: prefer}, cfg, args)
		return copyParams(step.Params), outputErr(err, "toggle_failed")
	case "press":
		args := flowArgs(step.Params, "--button", "button")
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiPress(ctx, GlobalOptions{}, cfg, args)
		return copyParams(step.Params), outputErr(err, "press_failed")
	case "longPress":
		args := append(selectorCLIArgs(flowStepSelector(step)), flowArgs(step.Params, "--x", "x", "--y", "y", "--duration", "duration")...)
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiLongPress(ctx, GlobalOptions{}, cfg, args)
		return copyParams(step.Params), outputErr(err, "long_press_failed")
	case "pinch":
		args := gestureFlowArgs(step.Params)
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiPinch(ctx, GlobalOptions{}, cfg, args)
		return copyParams(step.Params), outputErr(err, "pinch_failed")
	case "rotate":
		args := gestureFlowArgs(step.Params)
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiRotate(ctx, GlobalOptions{}, cfg, args)
		return copyParams(step.Params), outputErr(err, "rotate_failed")
	case "twoFingerPan":
		args := gestureFlowArgs(step.Params)
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiTwoFingerPan(ctx, GlobalOptions{}, cfg, args)
		return copyParams(step.Params), outputErr(err, "two_finger_pan_failed")
	case "actions":
		args := flowArgs(step.Params, "--file", "file")
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return flowStepTargetFailure(step, cfgErr)
		}
		err := c.withStdout(io.Discard).uiActions(ctx, GlobalOptions{}, cfg, args)
		return copyParams(step.Params), outputErr(err, "actions_failed")
	case "delay", "sleep":
		duration := parseFlowDuration(step.Params["duration"], 1*time.Second)
		if duration <= 0 {
			return nil, fmt.Errorf("delay_invalid")
		}
		time.Sleep(duration)
		return map[string]string{"duration": duration.String()}, nil
	case "wait", "assert":
		all := step.All
		if !step.Where.IsZero() {
			all = append(all, flowConditionFromSelector(step.Where))
		}
		var fromSystem bool
		waiter := c
		waiter.systemMatchSink = &fromSystem
		err := waiter.waitForConditionSet(ctx, step.Params, nil, all, step.Not, prefer)
		fields := mergeAXTreeStuckFields(copyParams(step.Params), err)
		if err == nil && fromSystem && step.Not == nil {
			fields["source"] = "system"
		}
		for k, v := range c.waitTimeoutWebFields(ctx, err, step.Params, all, step.Not) {
			fields[k] = v
		}
		return fields, err
	case "waitUntil":
		all := step.All
		if !step.Where.IsZero() {
			all = append(all, flowConditionFromSelector(step.Where))
		}
		err := c.waitForConditionSet(ctx, step.Params, step.Any, all, step.Not, prefer)
		return mergeAXTreeStuckFields(map[string]string{"conditions": strconv.Itoa(len(step.Any))}, err), err
	case "assertCount":
		return c.assertFlowCount(ctx, step, prefer)
	case "scrollUntil":
		return c.scrollUntilFlowConditionWithSelector(ctx, step.Params, flowStepSelector(step), prefer)
	case "capture":
		name := step.Params["name"]
		if name != "" {
			return c.captureEvidenceStep(ctx, run, name, step.Params["note"])
		}
		err := c.withStdout(io.Discard).capture(ctx, GlobalOptions{}, []string{"--run", run.ID})
		return map[string]string{"run": run.ID}, outputErr(err, "capture_failed")
	case "evidence.start":
		args := []string{"--run", run.ID}
		if flowBoolParam(step.Params, "network") {
			args = append(args, "--network")
		}
		if port := step.Params["port"]; port != "" {
			args = append(args, "--port", port)
		}
		return c.runEvidenceFlowCommand(run, "evidence_start_failed", func(inner CLI) error {
			return inner.evidenceStart(ctx, GlobalOptions{}, args)
		})
	case "video.start":
		return c.runEvidenceFlowCommand(run, "video_start_failed", func(inner CLI) error {
			return inner.evidenceStart(ctx, GlobalOptions{}, []string{"--run", run.ID})
		})
	case "evidence.step":
		name := step.Params["name"]
		if name == "" {
			return nil, fmt.Errorf("evidence_step_name_missing")
		}
		return c.captureEvidenceStep(ctx, run, name, step.Params["note"])
	case "evidence.stop":
		args := []string{"--run", run.ID}
		if note := step.Params["note"]; note != "" {
			args = append(args, "--note", note)
		}
		return c.runEvidenceFlowCommand(run, "evidence_stop_failed", func(inner CLI) error {
			return inner.evidenceStop(ctx, GlobalOptions{}, args)
		})
	case "video.stop":
		args := []string{"--run", run.ID}
		if note := step.Params["note"]; note != "" {
			args = append(args, "--note", note)
		}
		return c.runEvidenceFlowCommand(run, "video_stop_failed", func(inner CLI) error {
			return inner.evidenceStop(ctx, GlobalOptions{}, args)
		})
	case "network.start":
		args := flowArgs(step.Params, "--har", "har", "--port", "port")
		args = append(args, "--run", run.ID)
		err := c.withStdout(io.Discard).networkStart(ctx, GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "network_start_failed")
	case "network.mock":
		return c.startNetworkMock(ctx, run, step.Params)
	case "network.mock.stop":
		return c.stopNetworkMock(run, true)
	case "network.mock.assert":
		return c.assertNetworkMock(ctx, run, step.Params)
	case "network.stop":
		err := c.withStdout(io.Discard).networkStop(ctx, GlobalOptions{}, []string{"--run", run.ID})
		return map[string]string{"run": run.ID}, outputErr(err, "network_stop_failed")
	case "network.status":
		args := flowArgs(step.Params, "--har", "har")
		args = append(args, "--run", run.ID)
		err := c.withStdout(io.Discard).networkStatus(GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "network_status_failed")
	case "app.list":
		err := c.withStdout(io.Discard).app(ctx, GlobalOptions{}, []string{"list"})
		return map[string]string{}, outputErr(err, "app_list_failed")
	case "app.kill":
		args := []string{"kill"}
		if bundle := step.Params["bundle"]; bundle != "" {
			args = append(args, "--bundle", bundle)
		}
		err := c.withStdout(io.Discard).app(ctx, GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "app_kill_failed")
	case "openURL":
		err := c.withStdout(io.Discard).openURL(ctx, GlobalOptions{}, []string{step.Params["url"]})
		return copyParams(step.Params), outputErr(err, "open_url_failed")
	case "location.set":
		err := c.withStdout(io.Discard).location(ctx, GlobalOptions{}, []string{"set", step.Params["latitude"], step.Params["longitude"]})
		return copyParams(step.Params), outputErr(err, "location_set_failed")
	case "location.reset":
		err := c.withStdout(io.Discard).location(ctx, GlobalOptions{}, []string{"reset"})
		return map[string]string{}, outputErr(err, "location_reset_failed")
	case "sim.hinge":
		err := c.withStdout(io.Discard).sim(ctx, GlobalOptions{}, append([]string{"hinge"}, hingeFlowArgs(step.Params)...))
		return copyParams(step.Params), outputErr(err, "hinge_failed")
	case "sim.keychain.clear", "sim.media.add", "sim.push", "sim.memoryWarning":
		fields, _, err := c.executeSimDataFlowStep(ctx, step)
		return fields, err
	case "sim.heal":
		args := []string{"heal"}
		if step.Params["force"] == "true" {
			args = append(args, "--force")
		}
		err := c.withStdout(io.Discard).sim(ctx, GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "heal_failed")
	case "sim.appearance":
		err := c.withStdout(io.Discard).sim(ctx, GlobalOptions{}, []string{"appearance", step.Params["appearance"]})
		return copyParams(step.Params), outputErr(err, "appearance_set_failed")
	case "sim.language.set":
		args := []string{"language", "set", "--language", step.Params["language"]}
		if locale := step.Params["locale"]; locale != "" {
			args = append(args, "--locale", locale)
		}
		err := c.withStdout(io.Discard).sim(ctx, GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "sim_language_set_failed")
	case "sim.statusbar.set":
		args := append([]string{"statusbar", "set"}, statusBarFlowArgs(step.Params)...)
		err := c.withStdout(io.Discard).sim(ctx, GlobalOptions{}, args)
		// Same reason as time.status: the overridden clock is echoed under
		// statusBarTime, because "time" is the record's own wall clock.
		fields := copyParams(step.Params)
		if value, ok := fields["time"]; ok {
			delete(fields, "time")
			fields["statusBarTime"] = value
		}
		return fields, outputErr(err, "status_bar_set_failed")
	case "sim.statusbar.clear":
		err := c.withStdout(io.Discard).sim(ctx, GlobalOptions{}, []string{"statusbar", "clear"})
		return map[string]string{}, outputErr(err, "status_bar_clear_failed")
	case "clipboard.copy":
		err := c.withStdout(io.Discard).clipboard(ctx, GlobalOptions{}, []string{"copy", step.Params["text"]})
		return map[string]string{"chars": strconv.Itoa(len(step.Params["text"]))}, outputErr(err, "clipboard_copy_failed")
	case "clipboard.read":
		var out bytes.Buffer
		err := c.withStdout(&out).clipboard(ctx, GlobalOptions{Raw: true}, []string{"read"})
		return map[string]string{"value": out.String()}, outputErr(err, "clipboard_read_failed")
	case "time.freeze":
		err := c.withStdout(io.Discard).timeControl(ctx, GlobalOptions{}, []string{"freeze", "--at", step.Params["at"]})
		return copyParams(step.Params), outputErr(err, "time_freeze_failed")
	case "time.travel":
		err := c.withStdout(io.Discard).timeControl(ctx, GlobalOptions{}, []string{"travel", "--by", step.Params["by"]})
		return copyParams(step.Params), outputErr(err, "time_travel_failed")
	case "time.scale":
		err := c.withStdout(io.Discard).timeControl(ctx, GlobalOptions{}, []string{"scale", "--factor", step.Params["factor"]})
		return copyParams(step.Params), outputErr(err, "time_scale_failed")
	case "time.status":
		var out bytes.Buffer
		err := c.withStdout(&out).timeControl(ctx, GlobalOptions{}, []string{"status"})
		// Not "status": that is a reserved commands.jsonl key, so the clock
		// state this step exists to observe would be dropped from the
		// evidence bundle in favour of the step's own ok/fail.
		return map[string]string{"timeStatus": out.String()}, outputErr(err, "time_status_failed")
	case "time.reset":
		err := c.withStdout(io.Discard).timeControl(ctx, GlobalOptions{}, []string{"reset"})
		return map[string]string{"reset": "true"}, outputErr(err, "time_reset_failed")
	case "debug.attach":
		args := []string{"attach"}
		if breakpoint := step.Params["breakpoint"]; breakpoint != "" {
			args = append(args, "--breakpoint", breakpoint)
		}
		err := c.withStdout(io.Discard).debug(ctx, GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "debug_attach_failed")
	case "debug.wait":
		args := flowArgs(step.Params, "--timeout", "timeout")
		args = append([]string{"wait"}, args...)
		err := c.withStdout(io.Discard).debug(ctx, GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "debug_wait_failed")
	case "debug.break":
		err := c.withStdout(io.Discard).debug(ctx, GlobalOptions{}, []string{"break", "add", step.Params["breakpoint"]})
		return copyParams(step.Params), outputErr(err, "debug_break_failed")
	case "debug.eval":
		err := c.withStdout(io.Discard).debug(ctx, GlobalOptions{}, []string{"eval", step.Params["expression"]})
		return copyParams(step.Params), outputErr(err, "debug_eval_failed")
	case "debug.step":
		kind := firstNonEmpty(step.Params["kind"], step.Params["debugDirection"], step.Params["direction"])
		err := c.withStdout(io.Discard).debug(ctx, GlobalOptions{}, []string{"step", kind})
		return copyParams(step.Params), outputErr(err, "debug_step_failed")
	case "debug.detach":
		args := []string{"detach"}
		if step.Params["kill"] == "true" {
			args = append(args, "--kill")
		}
		err := c.withStdout(io.Discard).debug(ctx, GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "debug_detach_failed")
	case "logs":
		args := flowArgs(step.Params, "--contains", "contains", "--key", "key", "--level", "level")
		args = append(args, "--run", run.ID)
		err := c.withStdout(io.Discard).logs(GlobalOptions{}, args)
		return copyParams(step.Params), outputErr(err, "logs_failed")
	case "exec":
		if flowBoolParam(step.Params, "background") {
			return c.startBackgroundExecStep(ctx, run, index, step.Params, nil)
		}
		return c.execFlowShell(ctx, run, index, step.Params)
	case "exec.stop":
		return c.stopBackgroundExecStep(run, step.Params)
	case "crashes":
		err := c.withStdout(io.Discard).crashes(ctx, GlobalOptions{}, []string{"--run", run.ID})
		return map[string]string{"run": run.ID}, outputErr(err, "crashes_failed")
	case "report":
		err := c.withStdout(io.Discard).evidenceReport(GlobalOptions{}, []string{"--run", run.ID})
		return map[string]string{"run": run.ID, "data": filepath.Join(run.Dir, "report.json"), "file": filepath.Join(run.Dir, "report.json")}, outputErr(err, "report_failed")
	default:
		return nil, fmt.Errorf("unknown_step")
	}
}

func (c CLI) executeWhenFlowStep(ctx context.Context, run RunState, index int, step FlowStep) (map[string]string, error) {
	return c.executeWhenFlowStepBoundWithOptions(ctx, GlobalOptions{}, run, index, step, nil)
}

func (c CLI) executeWhenFlowStepBound(ctx context.Context, run RunState, index int, step FlowStep, bindings flowExecBindings) (map[string]string, error) {
	return c.executeWhenFlowStepBoundWithOptions(ctx, GlobalOptions{}, run, index, step, bindings)
}

func (c CLI) executeWhenFlowStepBoundWithOptions(ctx context.Context, opts GlobalOptions, run RunState, index int, step FlowStep, bindings flowExecBindings) (map[string]string, error) {
	if len(step.Do) == 0 {
		return nil, fmt.Errorf("when_do_missing")
	}
	prefer, preferErr := c.flowStepPreferDriver(opts, step)
	if preferErr != nil {
		return copyParams(step.Params), preferErr
	}
	matched, err := c.evaluateWhenCondition(ctx, step, prefer)
	if err != nil {
		return copyParams(step.Params), err
	}
	fields := copyParams(step.Params)
	fields["matched"] = strconv.FormatBool(matched)
	fields["steps"] = strconv.Itoa(len(step.Do))
	if !matched {
		fields["skipped"] = strconv.Itoa(len(step.Do))
		return fields, nil
	}
	executed := 0
	skippedChildren := 0
	for childIndex, child := range step.Do {
		childStart := time.Now()
		var childFields map[string]string
		var err error
		// The two child executors are not interchangeable: the bound one
		// wraps onFailure/optional-skip, retry and After around the plain
		// one, so an unbound `when` must not borrow those semantics.
		if bindings != nil {
			childFields, err = c.executeFlowStepBoundWithOptions(ctx, opts, run, childIndex+1, child, bindings)
		} else {
			childFields, err = c.executeFlowStepWithOptions(ctx, opts, run, childIndex+1, child)
		}
		elapsed := time.Since(childStart)
		if err != nil {
			fields["child_step"] = strconv.Itoa(childIndex + 1)
			fields["child_action"] = child.Action
			fields["child_code"] = err.Error()
			for key, value := range childFields {
				fields["child_"+key] = value
			}
			return fields, err
		}
		childStatus := "ok"
		if childFields["skipped"] == "true" {
			childStatus = "skipped"
			skippedChildren++
		} else {
			executed++
		}
		appendFlowStep(run, index, "when."+child.Action, elapsed, childStatus, childFields)
	}
	fields["executed"] = strconv.Itoa(executed)
	if skippedChildren > 0 {
		fields["skipped_children"] = strconv.Itoa(skippedChildren)
	}
	return fields, nil
}

func (c CLI) executeWhileNotVisibleFlowStepBoundWithOptions(ctx context.Context, opts GlobalOptions, run RunState, index int, step FlowStep, bindings flowExecBindings) (map[string]string, error) {
	if len(step.Do) == 0 {
		return nil, fmt.Errorf("while_do_missing")
	}
	prefer, preferErr := c.flowStepPreferDriver(opts, step)
	if preferErr != nil {
		return copyParams(step.Params), preferErr
	}
	timeout := parseFlowDuration(step.Params["timeout"], 30*time.Second)
	if timeout <= 0 {
		return copyParams(step.Params), fmt.Errorf("while_timeout_invalid")
	}
	start := time.Now()
	fields := copyParams(step.Params)
	iterations := 0
	executed := 0
	skippedChildren := 0
	for {
		matched, err := c.evaluateConditionSet(ctx, step.Params, step.Any, step.All, step.Not, prefer)
		if err != nil {
			return fields, err
		}
		if matched {
			fields["matched"] = "true"
			fields["iterations"] = strconv.Itoa(iterations)
			fields["executed"] = strconv.Itoa(executed)
			if skippedChildren > 0 {
				fields["skipped_children"] = strconv.Itoa(skippedChildren)
			}
			return fields, nil
		}
		if time.Since(start) >= timeout {
			fields["matched"] = "false"
			fields["iterations"] = strconv.Itoa(iterations)
			fields["executed"] = strconv.Itoa(executed)
			if skippedChildren > 0 {
				fields["skipped_children"] = strconv.Itoa(skippedChildren)
			}
			return fields, fmt.Errorf("while_timeout")
		}
		iterations++
		for childIndex, child := range step.Do {
			childStart := time.Now()
			var childFields map[string]string
			var err error
			if bindings != nil {
				childFields, err = c.executeFlowStepBoundWithOptions(ctx, opts, run, childIndex+1, child, bindings)
			} else {
				childFields, err = c.executeFlowStepWithOptions(ctx, opts, run, childIndex+1, child)
			}
			elapsed := time.Since(childStart)
			if err != nil {
				fields["child_step"] = strconv.Itoa(childIndex + 1)
				fields["child_action"] = child.Action
				fields["child_code"] = err.Error()
				for key, value := range childFields {
					fields["child_"+key] = value
				}
				return fields, err
			}
			childStatus := "ok"
			if childFields["skipped"] == "true" {
				childStatus = "skipped"
				skippedChildren++
			} else {
				executed++
			}
			appendFlowStep(run, index, "whileNotVisible."+child.Action, elapsed, childStatus, childFields)
			if time.Since(start) >= timeout {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
		c.trees.freshPoll()
	}
}

func (c CLI) currentOrNewRun() (RunState, error) {
	run, err := c.resolveRun("")
	if err == nil && run.ID != "" {
		return run, nil
	}
	run, err = NewProjectRunState(c.Root)
	if err != nil {
		return RunState{}, err
	}
	return run, SaveCurrentRun(c.Root, run)
}

// withRun binds run to this CLI value so every command it dispatches to
// resolves against it instead of the on-disk .mav/current-run pointer. Since
// CLI is passed by value, the binding is local to the copy it's called on
// and everything that copy calls transitively (withStdout, flow steps, ...).
func (c CLI) withRun(run RunState) CLI {
	c.run = &run
	return c
}

// boundRun reports the run bound via withRun, if any.
func (c CLI) boundRun() (RunState, bool) {
	if c.run == nil {
		return RunState{}, false
	}
	return *c.run, true
}

// publishCurrentRunIfSafe points .mav/current-run at run, unless it already
// names a *different* run that still has live processes recorded against it
// -- e.g. another agent's manual `mav open` session in the same repo.
// Overwriting that pointer wouldn't kill anything (M1 already stopped
// runFlow from doing that), but it would silently redirect the other
// agent's next `mav ui tap` / `mav logs` / `mav stop` (all resolveRun("")
// when called without --run) onto this run instead -- a quieter version of
// the same cross-agent corruption M1 exists to close. Safe to call
// repeatedly and a no-op once run is already published.
func (c CLI) publishCurrentRunIfSafe(run RunState) {
	if existing, err := LoadRun(c.Root, ""); err == nil && existing.ID != "" && existing.ID != run.ID {
		for _, record := range loadProcessRecords(existing) {
			if processAlive(record.PID) {
				return
			}
		}
	}
	_ = SaveCurrentRun(c.Root, run)
}

// resolveRun is the single place that decides which run a command targets.
// An explicit id (--run) always wins; otherwise a bound run is used without
// touching disk; only with neither does it fall back to the manual
// .mav/current-run pointer.
func (c CLI) resolveRun(id string) (RunState, error) {
	if id != "" {
		return LoadRun(c.Root, id)
	}
	if bound, ok := c.boundRun(); ok {
		return bound, nil
	}
	return LoadRun(c.Root, "")
}

func (c CLI) withStdout(stdout io.Writer) CLI {
	c.Stdout = stdout
	return c
}

func (c CLI) keepRunLeaseAlive(command string) func() {
	switch command {
	case "__worker", "stop":
		return func() {}
	}
	renew := func() {
		run, err := c.resolveRun("")
		if err == nil {
			_, _ = sendWorkerRequest(run, workerRequest{Command: "renew"})
		}
	}
	// Fire-and-forget: the worker may be mid-request for tens of seconds
	// (debug wait/eval, long gesture sequences), and this runs before every
	// command dispatches. Renewing synchronously here would stall unrelated
	// mav invocations behind whatever the worker happens to be doing.
	go renew()
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(workerHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				renew()
			case <-done:
				return
			}
		}
	}()
	return func() {
		close(done)
		renew()
	}
}

func outputErr(err error, code string) error {
	if err != nil {
		return fmt.Errorf("%s", code)
	}
	return nil
}

// runEvidenceFlowCommand runs one of the evidence commands as a flow step
// and, when it fails, carries the command's own fail line into the step's
// fields as detail -- the same treatment the open step already gives its
// inner failure.
//
// Without it these steps swallowed the only thing worth reading. The inner
// command writes a structured `fail code=...` line naming the real cause
// (evidence_run_not_clean, video_unsupported, a target_command failure) and
// its remedy, the step discarded that line to io.Discard, and outputErr
// flattened every one of them into the same opaque `video_start_failed`.
// A run cost three retries and forty minutes to a code that could not
// distinguish "this simulator has no recorder" from "this run already has a
// video".
func (c CLI) runEvidenceFlowCommand(run RunState, code string, invoke func(CLI) error) (map[string]string, error) {
	var out bytes.Buffer
	err := invoke(c.withStdout(&out))
	fields := map[string]string{"run": run.ID}
	stepErr := commandOutputErr(err, out.String(), code)
	if stepErr != nil {
		if detail := firstLine(strings.TrimSpace(out.String())); detail != "" {
			fields["detail"] = detail
		}
	}
	return fields, stepErr
}

type flowCommandError struct {
	code  string
	cause error
}

func (e *flowCommandError) Error() string { return e.code }
func (e *flowCommandError) Unwrap() error { return e.cause }
func commandOutputErr(err error, out, code string) error {
	if err == nil && !strings.HasPrefix(strings.TrimSpace(out), "fail code=") {
		return nil
	}
	// Preserve delivery evidence when a line-oriented command is embedded in a
	// flow. Its public step code stays stable, but retry sees the native cause.
	delivery := drivers.DeliveryNotSent
	if strings.Contains(firstLine(out), "delivery=uncertain") || strings.Contains(firstLine(out), "retry=unsafe") {
		delivery = drivers.DeliveryUncertain
	}
	if strings.Contains(firstLine(out), "delivery=sent") {
		delivery = drivers.DeliverySent
	}
	if delivery != drivers.DeliveryNotSent {
		return &flowCommandError{code: code, cause: &drivers.DriverError{Code: code, Message: firstLine(out), Delivery: delivery}}
	}
	return &flowCommandError{code: code, cause: err}
}

// writeElementLines prints every element it is given. It does not cap, and
// there is no longer a `node_more` line, because a warning is what you need
// when something is missing and nothing is missing any more. What guards
// against a cap creeping back is a test asserting printed == extracted, which
// fails the build rather than printing a line nobody reads.
func writeElementLines(w io.Writer, elements []Element) error {
	for i, el := range elements {
		fields := map[string]string{
			"index":   strconv.Itoa(i + 1),
			"id":      el.ID,
			"label":   el.Label,
			"role":    el.Role,
			"value":   el.Value,
			"enabled": el.Enabled,
			"subrole": el.Subrole,
			"title":   el.Title,
			"pid":     el.PID,
			"focused": el.Focused,
			"frame":   el.Frame,
		}
		parts := []string{"node"}
		keys := []string{"index", "id", "label", "role", "value", "enabled", "subrole", "title", "pid", "focused", "frame"}
		for _, key := range keys {
			if fields[key] != "" {
				parts = append(parts, key+"="+quoteIfNeeded(fields[key]))
			}
		}
		if _, err := fmt.Fprintln(w, strings.Join(parts, " ")); err != nil {
			return err
		}
	}
	return nil
}

// writeAgentElementLines emits the compact agent-mode form: one `node` line
// per element, fewer fields, ranked-and-capped by AgentTree. The output
// is still kv-pair shaped (not JSON) so existing line-oriented agents can
// parse it the same way as the legacy mode; only the field set differs.
//
// Each line carries `actionable=true|false` so an agent can pick a target
// without re-deriving the role-list heuristic in its own code.
func writeAgentElementLines(w io.Writer, agents []AgentElement) error {
	for i, ae := range agents {
		fields := map[string]string{
			"index":      strconv.Itoa(i + 1),
			"id":         ae.ID,
			"label":      ae.Label,
			"role":       ae.Role,
			"value":      ae.Value,
			"title":      ae.Title,
			"subrole":    ae.Subrole,
			"focused":    ae.Focused,
			"enabled":    ae.Enabled,
			"frame":      ae.Frame,
			"actionable": strconv.FormatBool(ae.Actionable),
		}
		parts := []string{"node"}
		// Order: index first; actionable second so it's prominent; then
		// identity (id, label), descriptive (role, value, title, subrole),
		// then state (focused, enabled), then frame (only present with
		// --with-frame).
		keys := []string{"index", "actionable", "id", "label", "role", "value", "title", "subrole", "focused", "enabled", "frame"}
		for _, key := range keys {
			if fields[key] != "" {
				parts = append(parts, key+"="+quoteIfNeeded(fields[key]))
			}
		}
		if _, err := fmt.Fprintln(w, strings.Join(parts, " ")); err != nil {
			return err
		}
	}
	return nil
}

func addSandboxNext(fields map[string]string, stderr string) {
	if sandboxAccessHint(stderr) != "" {
		fields["next"] = sandboxAccessHint(stderr)
	}
}

func sandboxAccessHint(text string) string {
	lower := strings.ToLower(text)
	for _, needle := range []string{
		"core simulator",
		"coresimulator",
		"operation not permitted",
		"permission denied",
		"not authorized",
		"unable to boot device",
		"idb",
	} {
		if strings.Contains(lower, needle) {
			return "requires simulator/idb access; rerun outside sandbox"
		}
	}
	return ""
}

// mustLoadConfig returns the fully resolved config, or the error from a
// required target_command that did not name a simulator. That error is not
// swallowed the way LoadConfig's is: without a target there is nothing to
// dispatch against, and the whole point of target_command_required is that
// mav says so instead of quietly picking a simulator of its own.
func (c CLI) mustLoadConfig() (Config, error) {
	cfg, _ := LoadConfig(c.Root)
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func flowArgs(params map[string]string, pairs ...string) []string {
	args := []string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		flag := pairs[i]
		key := pairs[i+1]
		if value := params[key]; value != "" {
			args = append(args, flag, value)
		}
	}
	return args
}

func statusBarFlowArgs(params map[string]string) []string {
	return flowArgs(params, statusBarFlowFlags()...)
}

// statusBarFlowFlags is the flag/param vocabulary of the status bar step, in
// one place so the linter can validate the same keys the executor forwards
// and name the offending key the way the YAML spells it.
func statusBarFlowFlags() []string {
	return []string{
		"--preset", "preset",
		"--time", "time",
		"--data-network", "dataNetwork",
		"--wifi-mode", "wifiMode",
		"--wifi-bars", "wifiBars",
		"--cellular-mode", "cellularMode",
		"--cellular-bars", "cellularBars",
		"--operator-name", "operatorName",
		"--battery-state", "batteryState",
		"--battery-level", "batteryLevel",
	}
}

func gestureFlowArgs(params map[string]string) []string {
	return flowArgs(params,
		"--x", "x",
		"--y", "y",
		"--scale", "scale",
		"--pan-x", "panX",
		"--pan-y", "panY",
		"--distance", "distance",
		"--angle", "angle",
		"--rotate", "rotate",
		"--degrees", "degrees",
		"--duration", "duration",
		"--hold", "hold",
	)
}

func copyParams(params map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range params {
		out[key] = value
	}
	return out
}

func appendFlowStep(run RunState, index int, action string, elapsed time.Duration, status string, fields map[string]string) {
	// Step fields go in first and the record's own keys overwrite them, not
	// the other way round: a step param named after one of them used to
	// silently replace it. `sim.statusBar.set: { time: "9:41" }` stamped the
	// fake status bar clock as the step's wall-clock time, in the very log
	// the evidence bundle ships.
	record := map[string]any{}
	for key, value := range fields {
		record[key] = value
	}
	record["time"] = time.Now().Format(time.RFC3339)
	record["step"] = index
	record["action"] = action
	record["status"] = status
	record["elapsed"] = elapsed.String()
	data, _ := json.Marshal(record)
	appendFile(run.Commands, string(data)+"\n")
}

// stopVideoRecording terminates a still-registered video recorder and clears
// its pid marker. stop() deliberately leaves an active recording running
// while video.pid exists, so it doesn't race a caller that's about to
// finalize it through evidenceStop's wait/validate/transcode sequence.
// Abandonment and failure cleanup call this afterward, because for them
// there is no such caller coming -- if they don't kill it here, nothing
// ever will.
func stopVideoRecording(runner Runner, run RunState) {
	pid, err := readPID(filepath.Join(run.Dir, "video.pid"))
	if err != nil {
		return
	}
	if err := stopRunProcess(runner, pid); err != nil {
		return
	}
	_ = os.Remove(filepath.Join(run.Dir, "video.pid"))
	removeProcess(run, pid)
}

// reapAbandonedRun stops every process ever registered for run, including an
// in-flight video recording that generic stop() skips (see stop and
// stopVideoRecording). Use this specifically when the run's owner is gone or
// has given up -- worker lease expiry (nobody has touched the run in a
// while) and failed-flow cleanup -- so a recorder started by `mav evidence
// start` whose caller never comes back to stop it doesn't run forever and
// hold a simulator the run's owner can no longer release.
func (c CLI) reapAbandonedRun(ctx context.Context, run RunState) {
	_ = c.withStdout(io.Discard).stop(ctx, GlobalOptions{}, []string{"--run", run.ID})
	c.stopAbandonedVideo(ctx, run)
	// The crash case the VM lease exists to survive: nobody renewed, so
	// nobody is coming back to call `mav stop`, and a machine left leased
	// here is one of the two the next run will not get.
	_ = c.releaseVMLease(ctx, c.hostRunner())
}

// ensureRunWorker best-effort starts (or confirms) the run's watchdog worker,
// so a background recorder registered without ever going through `mav open`
// -- a bare `mav evidence start`, `mav network start`, or a probe-logs
// capture on its own -- still gets a lease-expiry safety net that reaps it
// via reapAbandonedRun if its caller never comes back. Errors are swallowed:
// the caller's real job already succeeded, and the recorder was already
// meant to keep running fire-and-forget either way.
func (c CLI) ensureRunWorker(run RunState) {
	if _, ok := c.Runner.(ExecRunner); !ok {
		return
	}
	_, _ = startRunWorker(c.Root, run)
}

func (c CLI) cleanupFailedFlow(ctx context.Context, run RunState, fields map[string]string) {
	// The target is resolved before the run is reaped: reaping releases the
	// run's simulator claim, and resolving after it could point the failure
	// screenshot at a simulator the run never drove.
	cfg, cfgErr := LoadConfig(c.Root)
	targetErr := cfgErr
	if cfgErr == nil {
		c.resolveConfigTools(&cfg)
		_, targetErr = c.resolveConfigTarget(&cfg)
	}
	c.reapAbandonedRun(ctx, run)
	// Scoped to the screenshot on purpose. A failure here is most likely
	// the very target_command failure that failed the flow, and returning
	// would skip GenerateReport and publishCurrentRunIfSafe below --
	// leaving the failure this branch exists to surface as the one that
	// produces no evidence at all.
	if targetErr == nil {
		path := filepath.Join(run.Dir, "failure.png")
		if result, err := c.captureScreenshot(ctx, cfg, path); err == nil && result.Err == nil {
			fields["screenshot"] = path
		}
	}
	_, _ = GenerateReport(run)
	// Same best-effort publication as the success path (see runFlow): a
	// failed run should still be reachable by manual mav commands without
	// --run. publishCurrentRunIfSafe still won't steal the pointer from a
	// different run that's still live.
	c.publishCurrentRunIfSafe(run)
}

func (c CLI) captureEvidenceStep(ctx context.Context, run RunState, name, note string) (map[string]string, error) {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return nil, err
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return nil, err
	}
	name = safeFileName(name)
	idx := len(LoadEvidenceSteps(run)) + 1
	file := filepath.Join(run.Dir, "steps", fmt.Sprintf("%02d_%s.png", idx, name))
	result, err := c.captureScreenshot(ctx, cfg, file)
	if err != nil {
		return nil, fmt.Errorf("capture_tool_missing")
	}
	if result.Err != nil {
		fields := map[string]string{"stderr": firstLine(result.Stderr)}
		addMacScreenRecordingNext(fields, cfg, result.Stderr)
		return fields, fmt.Errorf("capture_failed")
	}

	step := EvidenceStep{Name: name, Note: note, File: file, Kind: "screenshot"}
	attachStepTimings(run, &step)
	attachStepTree(ctx, c, cfg, run, &step, idx, name)

	if err := AppendEvidenceStep(run, step); err != nil {
		return nil, err
	}

	fields := map[string]string{"name": name, "file": file}
	if step.TreePath != "" {
		fields["tree"] = step.TreePath
	}
	if step.DeltaPath != "" {
		fields["tree_delta"] = step.DeltaPath
	}
	return fields, nil
}

// attachStepTimings populates MonotonicMs and (when a video recording is
// active) VideoOffsetMs on the step. The offset is computed relative to the
// recording's start, persisted in <runDir>/video.start.ms when video.start
// runs. Best-effort: missing file -> VideoOffsetMs stays zero.
func attachStepTimings(run RunState, step *EvidenceStep) {
	now := time.Now().UnixMilli()
	step.MonotonicMs = now
	if data, err := os.ReadFile(filepath.Join(run.Dir, "video.start.ms")); err == nil {
		if start, parseErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); parseErr == nil && start > 0 {
			step.VideoOffsetMs = now - start
		}
	}
}

// attachStepTree extracts the current screen's accessibility tree via axe,
// persists the compact + full + delta JSON under <runDir>/trees/, and
// populates the tree fields on step. Best-effort: a failure to extract the
// tree leaves the step's screenshot untouched. The previous step's tree (if
// any) feeds the delta.
func attachStepTree(ctx context.Context, c CLI, cfg Config, run RunState, step *EvidenceStep, idx int, name string) {
	described, err := c.describeUITree(ctx, cfg, "auto", false)
	if err != nil || described.Result.Err != nil || described.Result.Stdout == "" {
		return
	}
	raw := ExtractElements(described.Result.Stdout)
	if len(raw) == 0 {
		return
	}
	previous := loadPreviousTree(run)
	persisted, err := PersistTree(run.Dir, idx, name, raw, previous)
	if err != nil {
		return
	}
	step.TreePath = persisted.TreePath
	step.DeltaPath = persisted.DeltaPath
	step.TreeHash = persisted.Hash
}

// loadPreviousTree returns the elements of the most recent persisted tree
// snapshot for the run, used as the baseline for the next step's delta.
// Returns nil (signalling "no previous") when there is no prior snapshot.
func loadPreviousTree(run RunState) []Element {
	steps := LoadEvidenceSteps(run)
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].TreePath == "" {
			continue
		}
		elements, err := LoadPersistedTree(steps[i].TreePath)
		if err == nil {
			return elements
		}
	}
	return nil
}

func (c CLI) waitForFlowCondition(ctx context.Context, params map[string]string, any []FlowCondition) error {
	return c.waitForFlowConditionWithPrefer(ctx, params, any, "auto")
}

func (c CLI) waitForFlowConditionWithPrefer(ctx context.Context, params map[string]string, any []FlowCondition, prefer string) error {
	return c.waitForConditionSet(ctx, params, any, nil, nil, prefer)
}

func (c CLI) waitForConditionSet(ctx context.Context, params map[string]string, any, all []FlowCondition, not *FlowCondition, prefer string) error {
	timeout := parseFlowDuration(params["timeout"], 5*time.Second)
	if timeout <= 0 {
		timeout = time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		if c.systemMatchSink != nil {
			// Only the poll that decided the wait says where it matched.
			*c.systemMatchSink = false
		}
		ok, err := c.evaluateConditionSet(ctx, params, any, all, not, prefer)
		if err != nil {
			if err.Error() != "tree_failed" && err.Error() != "ui_not_stable" {
				return err
			}
			ok = false
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return c.stuckWaitError(ctx)
		}
		time.Sleep(250 * time.Millisecond)
		// The screen may have moved while we slept: the next poll must read it
		// rather than be handed the tree this poll stored (see freshPoll).
		c.trees.freshPoll()
	}
}

func (c CLI) scrollUntilFlowCondition(ctx context.Context, params map[string]string) (map[string]string, error) {
	return c.scrollUntilFlowConditionWithPrefer(ctx, params, "auto")
}

func (c CLI) scrollUntilFlowConditionWithPrefer(ctx context.Context, params map[string]string, prefer string) (map[string]string, error) {
	return c.scrollUntilFlowConditionWithSelector(ctx, params, selectorFromLegacy(params), prefer)
}

func (c CLI) scrollUntilFlowConditionWithSelector(ctx context.Context, params map[string]string, selector Selector, prefer string) (map[string]string, error) {
	maxSwipes := 5
	if raw := params["maxSwipes"]; raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			maxSwipes = parsed
		}
	}
	direction := params["direction"]
	if direction == "" {
		direction = "up"
	}
	condition := flowConditionFromSelector(selector)
	consultations := 0
	for i := 0; i <= maxSwipes; i++ {
		var ok bool
		var err error
		if selector.Find != "" {
			if consultations >= findScrollConsultLimit {
				return map[string]string{
					"swipes": strconv.Itoa(i), "direction": direction,
					"find_consultations": strconv.Itoa(consultations),
					"find_limit":         strconv.Itoa(findScrollConsultLimit),
					"next":               "a find is asked once per swipe; lower maxSwipes, or scroll to the region with a structural scrollUntil and put the find on the step after it",
				}, fmt.Errorf("scroll_until_find_limit")
			}
			consultations++
			ok, err = c.findVisibleForScroll(ctx, selector, prefer)
		} else {
			ok, err = c.evaluateSingleConditionWithPrefer(ctx, condition, prefer)
		}
		if err != nil {
			return nil, err
		}
		if ok {
			fields := map[string]string{"swipes": strconv.Itoa(i), "direction": direction}
			if consultations > 0 {
				fields["find_consultations"] = strconv.Itoa(consultations)
			}
			return fields, nil
		}
		if i == maxSwipes {
			break
		}
		cfg, cfgErr := c.mustLoadConfig()
		if cfgErr != nil {
			return nil, cfgErr
		}
		if err := c.withStdout(io.Discard).uiSwipe(ctx, GlobalOptions{PreferDriver: prefer}, cfg, []string{"--direction", direction}); err != nil {
			return nil, fmt.Errorf("swipe_failed")
		}
		time.Sleep(500 * time.Millisecond)
		// The swipe moved the screen; the next check must read the new one.
		c.trees.freshPoll()
	}
	fields := map[string]string{"swipes": strconv.Itoa(maxSwipes), "direction": direction}
	if consultations > 0 {
		fields["find_consultations"] = strconv.Itoa(consultations)
	}
	// uiSwipe itself re-derives a rotated direction swipe's endpoints
	// (rotatedDirectionSwipe), so a rotated angle alone no longer means the
	// swipes above dragged along the wrong axis -- only that re-derivation
	// failing would mean it. Ask the same question uiSwipe answered instead
	// of re-diagnosing from the angle alone, or a scrollUntil whose swipes
	// were correctly compensated gets told to hand-supply coordinates,
	// which skills/mav/SKILL.md explicitly forbids (it compensates twice).
	if cfg, err := c.mustLoadConfig(); err == nil {
		if angle := c.directionSwipeRotationAngle(cfg); angle != 0 {
			if _, _, _, _, _, ok := c.rotatedDirectionSwipe(ctx, cfg, direction, angle); ok {
				fields["rotation"] = strconv.Itoa(angle)
				fields["direction_endpoints"] = "derived"
			} else {
				fields["rotation_unavailable"] = strconv.Itoa(angle)
				fields["next"] = directionSwipeRotationNext
			}
		}
	}
	return fields, fmt.Errorf("scroll_until_timeout")
}

func (c CLI) execFlowShell(ctx context.Context, run RunState, index int, params map[string]string) (map[string]string, error) {
	fields, _, err := c.execFlowShellOutput(ctx, run, index, params)
	return fields, err
}

func (c CLI) execFlowShellOutput(ctx context.Context, run RunState, index int, params map[string]string) (map[string]string, string, error) {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return nil, "", err
	}
	if !cfg.AllowShell {
		return map[string]string{"next": "set allow_shell: true in .mav/config.yaml for trusted project-local flows"}, "", fmt.Errorf("shell_not_allowed")
	}
	command := params["cmd"]
	if strings.TrimSpace(command) == "" {
		return nil, "", fmt.Errorf("exec_cmd_missing")
	}
	timeout := parseFlowDuration(params["timeout"], 30*time.Second)
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The watchdog's end of the pipe: the shell learns MAV is gone by reading
	// EOF on it, so it has to exist before the command string does.
	shellCommand := command
	shellEnd, mavEnd, pipeErr := os.Pipe()
	if pipeErr == nil {
		defer shellEnd.Close()
		defer mavEnd.Close()
		shellCommand = watchParentShell(command)
	}
	cmd := exec.CommandContext(stepCtx, "/bin/bash", "-lc", shellCommand)
	if pipeErr == nil {
		cmd.ExtraFiles = []*os.File{shellEnd}
	}
	// An exec step is where MAV hands control to a build (`make mav-build`
	// and its bazel client, typically), and both halves of that hand-off used
	// to leak. Without a process group of its own, CommandContext signals
	// only the shell, leaving make and bazel reparented to launchd with
	// nothing left to collect them; and without a WaitDelay, Wait reads the
	// step's pipes until EOF, which those same orphans never give up. One
	// pipeline sat that way for 6h46m against 4.46s of CPU, holding the
	// simulator lease it kept renewing the whole time.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killProcessGroup(cmd.Process) }
	cmd.WaitDelay = execShellWaitDelay
	// Both of those guards, and the step timeout that drives them, run inside
	// MAV -- so none of them survives MAV being killed mid-step, which is the
	// leak watchParentShell handles from inside the shell instead.
	cmd.Dir = c.Root
	cmd.Env = append(os.Environ(),
		"MAV_ROOT="+c.Root,
		"MAV_RUN_ID="+run.ID,
		"MAV_RUN_DIR="+run.Dir,
		"MAV_LOGS="+run.LogsPath,
	)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	reapProcessGroup(cmd.Process)
	if errors.Is(err, exec.ErrWaitDelay) {
		// The shell itself succeeded; only its orphans were still holding the
		// pipes open. Nothing about the step failed, so report it as it ran.
		err = nil
	}
	code := 0
	if err != nil {
		code = 1
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		}
	}
	stdoutPath := filepath.Join(run.Dir, fmt.Sprintf("exec_%02d.out", index))
	stderrPath := filepath.Join(run.Dir, fmt.Sprintf("exec_%02d.err", index))
	_ = os.WriteFile(stdoutPath, stdout.Bytes(), 0o644)
	_ = os.WriteFile(stderrPath, stderr.Bytes(), 0o644)
	appendCommand(run, "mav exec "+command, CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), Code: code, Err: err})

	fields := map[string]string{
		"exit_code": strconv.Itoa(code),
		"stdout":    stdoutPath,
		"stderr":    stderrPath,
	}
	if stepCtx.Err() == context.DeadlineExceeded && err != nil {
		fields["timeout"] = timeout.String()
		return fields, stdout.String(), fmt.Errorf("exec_timeout")
	}
	if contains := params["contains"]; contains != "" && !strings.Contains(stdout.String()+stderr.String(), contains) {
		fields["contains"] = contains
		return fields, stdout.String(), fmt.Errorf("exec_assert_failed")
	}
	if err != nil {
		return fields, stdout.String(), fmt.Errorf("exec_failed")
	}
	return fields, stdout.String(), nil
}

func (c CLI) evaluateFlowCondition(ctx context.Context, params map[string]string, any []FlowCondition) (bool, error) {
	return c.evaluateFlowConditionWithPrefer(ctx, params, any, "auto")
}

func (c CLI) evaluateFlowConditionWithPrefer(ctx context.Context, params map[string]string, any []FlowCondition, prefer string) (bool, error) {
	return c.evaluateConditionSet(ctx, params, any, nil, nil, prefer)
}

func (c CLI) evaluateConditionSet(ctx context.Context, params map[string]string, any, all []FlowCondition, not *FlowCondition, prefer string) (bool, error) {
	base := FlowCondition{
		Text: params["text"], ID: params["id"], Value: params["value"],
		ChangedFrom: params["changedFrom"],
	}
	if !base.Selector().IsZero() || base.ChangedFrom != "" {
		all = append(append([]FlowCondition{}, all...), base)
	}
	if len(any) > 0 {
		anyMatched := false
		for _, condition := range any {
			ok, err := c.evaluateSingleConditionWithPrefer(ctx, condition, prefer)
			if err != nil {
				return false, err
			}
			if ok {
				anyMatched = true
				break
			}
		}
		if !anyMatched {
			return false, nil
		}
	}
	if len(all) > 0 {
		for _, condition := range all {
			ok, err := c.evaluateSingleConditionWithPrefer(ctx, condition, prefer)
			if err != nil || !ok {
				return false, err
			}
		}
	}
	if not != nil {
		ok, err := c.evaluateSingleConditionWithPrefer(ctx, *not, prefer)
		if err != nil {
			return false, err
		}
		if ok {
			return false, nil
		}
	}
	if len(any) > 0 || len(all) > 0 || not != nil {
		return true, nil
	}
	// No conditions at all (base params, any, all, not are all empty).
	return false, nil
}

func (c CLI) evaluateSingleCondition(ctx context.Context, condition FlowCondition) (bool, error) {
	return c.evaluateSingleConditionWithPrefer(ctx, condition, "auto")
}

func (c CLI) evaluateSingleConditionWithPrefer(ctx context.Context, condition FlowCondition, prefer string) (bool, error) {
	if len(condition.Any) > 0 || len(condition.All) > 0 || condition.Not != nil {
		return c.evaluateConditionSet(ctx, nil, condition.Any, condition.All, condition.Not, prefer)
	}
	if condition.ChangedFrom != "" {
		return c.screenshotChangedFrom(ctx, condition.ChangedFrom)
	}
	// A condition is a CHECK, and `find` is not a way to check things.
	//
	// It is out of `assert`, `wait`, `waitUntil`, `when` and `whileNotVisible`
	// on purpose, and the reason is not that it would be hard to wire — the
	// resolution path is two lines away. It is that the three things a
	// condition has to do, a find cannot do:
	//
	//   - An assertion is the INDEPENDENT half of a step. `tap: { where: {
	//     find: ... } }` already trusts the model to pick the row; letting the
	//     same model then rule on whether the tap worked is the judge marking
	//     its own exam, and what comes out is not evidence.
	//   - `find` answers with ONE element or with an abstention. A condition
	//     has to answer true or false, and `not:` has to be able to invert
	//     it. `find_abstained` is neither: it is "I looked and I will not
	//     say", which under `not:` would read as a passing assertion.
	//   - A condition must be decidable where nothing can be asked. With no
	//     key, no network, or in CI, every find is `find_unavailable` — so a
	//     suite would stop reporting failures and start reporting errors, on
	//     exactly the machines that only read the summary.
	//
	// `assertCount` is out for a fourth reason that settles it on its own: a
	// find resolves to one element or none, so the only counts it could ever
	// assert are 0 and 1.
	//
	// So it refuses here, loudly and in one place, which is also where every
	// nested any/all/not passes through.
	if condition.Find != "" {
		return false, fmt.Errorf("selector_find_unsupported")
	}
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return false, err
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return false, err
	}
	described, err := c.describeUITree(ctx, cfg, prefer, false)
	if err != nil {
		return false, fmt.Errorf("tree_failed")
	}
	result := described.Result
	if result.Err != nil {
		return false, fmt.Errorf("tree_failed")
	}
	elements := ExtractElements(result.Stdout)
	if condition.Stable {
		first := hashElements(elements)
		time.Sleep(200 * time.Millisecond)
		// Two reads of one cache entry are equal by construction.
		c.trees.freshPoll()
		secondTree, secondErr := c.describeUITree(ctx, cfg, prefer, false)
		if secondErr != nil || secondTree.Result.Err != nil {
			return false, fmt.Errorf("tree_failed")
		}
		return first != "" && first == hashElements(ExtractElements(secondTree.Result.Stdout)), nil
	}
	if flowConditionMatchesElements(elements, condition) {
		return true, nil
	}
	// Not in the app: an alert, sheet or prompt drawn by the system is not in
	// its tree, and a wait for its button would otherwise time out while the
	// button is on screen (system_fallback.go).
	return c.systemConditionMatches(ctx, cfg, condition), nil
}

func flowConditionMatchesElements(elements []Element, condition FlowCondition) bool {
	selector := condition.Selector()
	if selector.IsZero() {
		return false
	}
	matches, err := MatchElements(elements, selector)
	return err == nil && len(matches) > 0
}

func (c CLI) assertFlowCount(ctx context.Context, step FlowStep, prefer string) (map[string]string, error) {
	expected, err := strconv.Atoi(step.Params["count"])
	if err != nil || expected < 0 {
		return nil, fmt.Errorf("assert_count_invalid")
	}
	cfg, cfgErr := c.mustLoadConfig()
	if cfgErr != nil {
		return copyParams(step.Params), cfgErr
	}
	described, err := c.describeUITree(ctx, cfg, prefer, false)
	if err != nil || described.Result.Err != nil {
		return nil, fmt.Errorf("tree_failed")
	}
	matches, err := MatchElements(ExtractElements(described.Result.Stdout), flowStepSelector(step))
	if err != nil {
		return nil, err
	}
	fields := map[string]string{"expected": strconv.Itoa(expected), "actual": strconv.Itoa(len(matches))}
	if len(matches) != expected {
		return fields, fmt.Errorf("assert_count_failed")
	}
	return fields, nil
}

func parseElementFrame(frame string) (float64, float64, float64, float64, bool) {
	frame = strings.TrimSpace(frame)
	var x, y, width, height float64
	if _, err := fmt.Sscanf(frame, "{{%f, %f}, {%f, %f}}", &x, &y, &width, &height); err == nil {
		return x, y, width, height, true
	}
	if _, err := fmt.Sscanf(frame, "{{%f,%f},{%f,%f}}", &x, &y, &width, &height); err == nil {
		return x, y, width, height, true
	}
	// baguette's system tree carries its frame as an object, which the tree
	// walk prints as Go formats a map: "map[height:48 width:140 x:205 y:495]".
	if inner, ok := strings.CutPrefix(frame, "map["); ok && strings.HasSuffix(inner, "]") {
		values := map[string]float64{}
		for _, pair := range strings.Fields(strings.TrimSuffix(inner, "]")) {
			key, raw, found := strings.Cut(pair, ":")
			if !found {
				continue
			}
			if v, err := strconv.ParseFloat(raw, 64); err == nil {
				values[key] = v
			}
		}
		xv, okX := values["x"]
		yv, okY := values["y"]
		wv, okW := values["width"]
		hv, okH := values["height"]
		if okX && okY && okW && okH {
			return xv, yv, wv, hv, true
		}
	}
	return 0, 0, 0, 0, false
}

func (c CLI) screenshotChangedFrom(ctx context.Context, name string) (bool, error) {
	run, err := c.resolveRun("")
	if err != nil {
		return false, fmt.Errorf("run_not_found")
	}
	var baseline string
	for _, step := range LoadEvidenceSteps(run) {
		if step.Name == safeFileName(name) || step.Name == name {
			baseline = step.File
		}
	}
	if baseline == "" {
		return false, fmt.Errorf("baseline_not_found")
	}
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return false, err
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return false, err
	}
	current := filepath.Join(run.Dir, "wait-current.png")
	result, err := c.captureScreenshot(ctx, cfg, current)
	if err != nil || result.Err != nil {
		return false, fmt.Errorf("capture_failed")
	}
	a, err := os.ReadFile(baseline)
	if err != nil {
		return false, fmt.Errorf("baseline_not_found")
	}
	b, err := os.ReadFile(current)
	if err != nil {
		return false, fmt.Errorf("capture_failed")
	}
	return string(a) != string(b), nil
}

func (c CLI) logs(opts GlobalOptions, args []string) error {
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	data, err := os.ReadFile(run.LogsPath)
	if err != nil {
		return Fail("logs_not_found", map[string]string{"run": run.ID, "file": run.LogsPath}).Write(c.Stdout)
	}
	contains := flagValue(args, "--contains")
	key := flagValue(args, "--key")
	level := flagValue(args, "--level")
	lines := filterLines(strings.Split(string(data), "\n"), contains, level)
	if key != "" {
		lines = filterLogKey(lines, key)
	}
	if opts.Raw {
		for _, line := range lines {
			fmt.Fprintln(c.Stdout, line)
		}
		return nil
	}
	fields := map[string]string{"run": run.ID, "file": run.LogsPath, "matches": strconv.Itoa(len(lines))}
	if key != "" {
		fields["key"] = key
	}
	return c.OK("logs", fields).Write(c.Stdout)
}

func (c CLI) stop(ctx context.Context, opts GlobalOptions, args []string) error {
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	if exists(filepath.Join(run.Dir, "time-control.enabled")) && !exists(filepath.Join(run.Dir, "time-control.preserve")) {
		_ = c.withStdout(io.Discard).timeControl(ctx, GlobalOptions{}, []string{"reset"})
		_ = os.Remove(filepath.Join(run.Dir, "time-control.enabled"))
	}
	records := loadProcessRecords(run)
	if workerPing(run) {
		_, _ = sendWorkerRequest(run, workerRequest{Command: "stop"})
	}
	stopped := 0
	failed := 0
	for _, record := range records {
		if record.PID <= 0 {
			continue
		}
		if record.PID == os.Getpid() {
			continue
		}
		if record.Kind == "video" && fileExists(filepath.Join(run.Dir, "video.pid")) {
			continue
		}
		if err := c.stopRecordedProcess(record); err != nil {
			failed++
			appendCommand(run, "mav stop "+strconv.Itoa(record.PID), CommandResult{Stderr: err.Error(), Code: 1, Err: err})
			continue
		}
		stopped++
		appendCommand(run, "mav stop "+strconv.Itoa(record.PID), CommandResult{})
	}
	fields := map[string]string{"run": run.ID, "stopped": strconv.Itoa(stopped), "failed": strconv.Itoa(failed)}
	// Every lock this run took, however its simulator was chosen -- not
	// only the one pinned in .mav/config.yaml, which left a target_command
	// or booted-fallback run's lock behind.
	releaseRunSimulatorLocks(run)
	// Here too, not only in `network stop`: if the run dies along the way,
	// leaving the machine pointing at a proxy that no longer exists leaves
	// it without network.
	if c.restoreMacProxy(ctx, run) {
		fields["system_proxy"] = "restored"
	}
	// The machine goes back here and not only on an idle timeout: `mav
	// stop` is the agent saying it is done, and two concurrent macOS VMs is
	// the whole budget -- waiting out a timeout would block the next run
	// for no reason.
	if !c.keepVM && c.releaseVM(ctx) {
		fields["vm"] = "released"
	}
	if failed > 0 {
		return Fail("stop_failed", fields).Write(c.Stdout)
	}
	return c.OK("stop", fields).Write(c.Stdout)
}

func filterLogKey(lines []string, key string) []string {
	if key == "" {
		return lines
	}
	needle := "key=" + key
	filtered := []string{}
	for _, line := range lines {
		if strings.Contains(line, "MAV_LOG") && strings.Contains(line, needle) {
			filtered = append(filtered, line)
		}
	}
	return filtered
}

type processRecord struct {
	Kind    string `json:"kind"`
	PID     int    `json:"pid"`
	Command string `json:"command"`

	// Host marks a process that runs on THIS machine even when the run's
	// target is elsewhere. In VM mode the two are different machines and a
	// pid only means something on one of them: signalling a host pid inside
	// the guest does not fail loudly, it hits whatever process happens to
	// hold that number over there while the real one keeps running here.
	Host bool `json:"host,omitempty"`
}

// appendProcess records a process living wherever the run's target does:
// the guest in VM mode, this machine otherwise.
func appendProcess(run RunState, kind string, pid int, command string) {
	appendProcessRecord(run, processRecord{Kind: kind, PID: pid, Command: command})
}

// appendHostProcess records a process that runs on this machine regardless
// of where the target is. The run worker is the one that does: it watches
// the run's lease from here and reaps it when nobody renews.
func appendHostProcess(run RunState, kind string, pid int, command string) {
	appendProcessRecord(run, processRecord{Kind: kind, PID: pid, Command: command, Host: true})
}

func appendProcessRecord(run RunState, record processRecord) {
	if record.PID <= 0 {
		return
	}
	data, err := json.Marshal(record)
	if err != nil {
		return
	}
	appendFile(run.Processes, string(data)+"\n")
}

func loadProcessRecords(run RunState) []processRecord {
	data, err := os.ReadFile(run.Processes)
	if err != nil {
		return nil
	}
	records := []processRecord{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var record processRecord
		if err := json.Unmarshal([]byte(line), &record); err == nil && record.PID > 0 {
			records = append(records, record)
		}
	}
	return records
}

func removeProcess(run RunState, pid int) {
	records := loadProcessRecords(run)
	var b strings.Builder
	for _, record := range records {
		if record.PID == pid {
			continue
		}
		data, err := json.Marshal(record)
		if err == nil {
			b.Write(data)
			b.WriteByte('\n')
		}
	}
	_ = os.WriteFile(run.Processes, []byte(b.String()), 0o644)
}

// stopProbeLogs kills only the "probe-logs" log-stream processes recorded
// for run. Used by open when it's about to start a fresh probe-logs capture
// on a run it's reusing (a flow's second open step), so the previous log
// stream doesn't keep writing into the same logs.txt forever.
func stopProbeLogs(runner Runner, run RunState) {
	for _, record := range loadProcessRecords(run) {
		if record.Kind != "probe-logs" || record.PID <= 0 {
			continue
		}
		_ = stopRecorded(runner, record)
		removeProcess(run, record.PID)
	}
}

func (c CLI) crashes(ctx context.Context, opts GlobalOptions, args []string) error {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return c.failTargetCommand(err)
	}
	if targetKind(cfg) == drivers.KindSim && !opts.Raw {
		return c.crashesFromDiagnosticReports("")
	}
	if targetKind(cfg) == drivers.KindMac {
		// On the Mac the .ips files are on the local disk and are the SAME
		// JSON format iOS 15 and macOS 12 introduced, so ParseIPS works
		// untouched. There is no idb in between and nothing that can fail
		// besides the filesystem itself, so there is no --raw mode to offer
		// either.
		return c.crashesFromDiagnosticReports("")
	}
	if !hasTool(cfg, "idb") {
		return Fail("tool_missing", map[string]string{"tool": "idb"}).Write(c.Stdout)
	}
	idbArgs := idbTargetArgs(cfg, "crash", "list")
	if cfg.BundleID != "" {
		idbArgs = append(idbArgs, "--bundle-id", cfg.BundleID)
	}
	result := c.runIDBCommand(ctx, idbArgs...)
	if opts.Raw {
		fmt.Fprint(c.Stdout, result.Stdout)
		return nil
	}
	if result.Err != nil {
		if targetKind(cfg) == drivers.KindSim {
			return c.crashesFromDiagnosticReports(firstLine(result.Stderr))
		}
		fields := map[string]string{"stderr": firstLine(result.Stderr)}
		addSandboxNext(fields, result.Stderr)
		return Fail("crashes_failed", fields).Write(c.Stdout)
	}
	names := parseCrashNames(result.Stdout)
	fields := map[string]string{"count": strconv.Itoa(len(names))}
	if result.IDBCompanionRefreshed {
		fields["idb_repaired"] = "true"
	}

	if len(names) == 0 {
		return c.OK("crashes", fields).Write(c.Stdout)
	}

	if run, err := c.resolveRun(""); err == nil {
		crashDir := filepath.Join(run.Dir, "crashes")
		driver, _, err := c.router().Route(ctx, drivers.CapCrashFetch, targetFromConfig(cfg), "")
		if err != nil {
			return Fail("tool_missing", map[string]string{"tool": "idb"}).Write(c.Stdout)
		}
		cd, ok := driver.(drivers.CrashDriver)
		if !ok {
			return Fail("tool_missing", map[string]string{"tool": "idb"}).Write(c.Stdout)
		}
		entries, err := cd.CrashFetch(ctx, targetFromConfig(cfg), drivers.CrashSpec{BundleID: cfg.BundleID, OutDir: crashDir})
		if err != nil {
			return Fail("crashes_failed", map[string]string{"stderr": firstLine(err.Error())}).Write(c.Stdout)
		}
		summarised := 0
		for idx, entry := range entries {
			summary, err := ParseIPS(entry.Body)
			if err != nil {
				continue
			}
			txtPath := filepath.Join(crashDir, fmt.Sprintf("%02d.txt", idx+1))
			_ = os.WriteFile(txtPath, []byte(summary.OneLiner()+"\n"), 0o644)
			summarised++
		}
		fields["fetched"] = strconv.Itoa(len(entries))
		fields["summarised"] = strconv.Itoa(summarised)
		fields["dir"] = crashDir
	}

	return c.OK("crashes", fields).Write(c.Stdout)
}

func (c CLI) crashesFromDiagnosticReports(idbError string) error {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	// crashes() already resolved its own cfg before calling here, but this
	// reloads a fresh copy straight off disk -- re-resolve it too, or
	// diagnosticCrashRoots below silently narrows its search whenever
	// target_command is configured (cfg.SimulatorUDID would read empty
	// instead of falling back like every other caller now does).
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return c.failTargetCommand(err)
	}
	since := time.Now().Add(-15 * time.Minute)
	var crashDir string
	if run, err := c.resolveRun(""); err == nil {
		if info, statErr := os.Stat(run.Dir); statErr == nil {
			since = info.ModTime()
		}
		crashDir = filepath.Join(run.Dir, "crashes")
	}
	matches := findRecentIPSFiles(diagnosticCrashRoots(cfg), crashNameNeedles(cfg), since)
	fields := map[string]string{
		"count":  strconv.Itoa(len(matches)),
		"source": "diagnostic_reports",
		"since":  since.Format(time.RFC3339),
	}
	if idbError != "" {
		fields["idb_error"] = idbError
		fields["degraded"] = "true"
		fields["next"] = "idb companion unavailable; run idb list-targets to refresh stale companions, or restart idb_companion"
	}
	if crashDir != "" && len(matches) > 0 {
		copied, summarised := copyDiagnosticCrashes(matches, crashDir)
		fields["fetched"] = strconv.Itoa(copied)
		fields["summarised"] = strconv.Itoa(summarised)
		fields["dir"] = crashDir
	}
	return c.OK("crashes", fields).Write(c.Stdout)
}

// parseCrashNames extracts crash report names from `idb crash list` stdout.
// idb emits one report identifier per line (the file name without the
// trailing `.ips`). Whitespace-only lines and ANSI-styled rows are
// tolerated.
func parseCrashNames(stdout string) []string {
	var names []string
	for _, line := range strings.Split(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Some idb versions include a leading bullet/dash; strip it.
		trimmed = strings.TrimLeft(trimmed, "-* ")
		if trimmed == "" {
			continue
		}
		// idb's `crash list` includes a header line on some versions; skip
		// anything obviously not a crash identifier (starts with whitespace,
		// uppercase keyword we don't expect).
		if strings.EqualFold(trimmed, "no crashes") {
			continue
		}
		names = append(names, trimmed)
	}
	return names
}

func (c CLI) evidence(opts GlobalOptions, args []string) error {
	if len(args) == 0 {
		return Fail("evidence_command_missing", map[string]string{"usage": "mav evidence start|step|stop|report"}).Write(c.Stdout)
	}
	switch args[0] {
	case "start":
		return c.evidenceStart(context.Background(), opts, args[1:])
	case "step":
		return c.evidenceStep(context.Background(), opts, args[1:])
	case "stop":
		return c.evidenceStop(context.Background(), opts, args[1:])
	case "report":
		return c.evidenceReport(opts, args[1:])
	default:
		return Fail("evidence_unknown_command", map[string]string{"command": args[0]}).Write(c.Stdout)
	}
}

func (c CLI) evidenceReport(opts GlobalOptions, args []string) error {
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	path, err := GenerateReport(run)
	if err != nil {
		return Fail("report_failed", map[string]string{"error": err.Error()}).Write(c.Stdout)
	}
	fields := map[string]string{"run": run.ID, "data": path, "file": path, "video": "missing"}
	if video, validation := reportVideo(run); video != "" {
		if validation.OK {
			fields["video"] = video
			fields["video_duration"] = validation.Duration.String()
			if mp4 := reportVideoMP4(run); mp4 != "" {
				fields["video_mp4"] = mp4
			}
		} else {
			fields["video"] = "invalid"
			fields["video_file"] = video
			fields["video_issue"] = validation.Issue
		}
	}
	if network := reportNetwork(run); network.HAR != "" {
		fields["network"] = network.HAR
		fields["network_requests"] = strconv.Itoa(network.Requests)
		fields["network_responses"] = strconv.Itoa(network.Responses)
		if network.Issue != "" {
			fields["network_issue"] = network.Issue
		}
	}
	fields["next"] = "author " + filepath.Join(run.Dir, "report.html") + " from report.json; the JSON manifest is not the deliverable"
	return c.OK("evidence.report", fields).Write(c.Stdout)
}

func (c CLI) evidenceStart(ctx context.Context, opts GlobalOptions, args []string) error {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return c.failTargetCommand(err)
	}
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	if issue := existingEvidenceIssue(run); issue != "" {
		return Fail("evidence_run_not_clean", map[string]string{"run": run.ID, "issue": issue, "next": "start a new run with mav open, or remove old evidence from the run directory"}).Write(c.Stdout)
	}
	path, pid, err := c.startVideoRecording(ctx, cfg, run)
	if err != nil {
		if err.Error() == "video_unsupported" {
			// The target is reported from the config and not hardcoded:
			// this used to answer target=device on a macOS run, which sent
			// whoever read it looking in the wrong place.
			return Fail("video_unsupported", map[string]string{
				"target": targetKindLabel(targetKind(cfg)),
				"next":   "capture screenshots with mav evidence step; this target has no recorder",
			}).Write(c.Stdout)
		}
		return Fail("evidence_start_failed", map[string]string{"run": run.ID, "error": err.Error()}).Write(c.Stdout)
	}
	if err := os.WriteFile(filepath.Join(run.Dir, "video.pid"), []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		return err
	}
	// Persist the wall-clock start so subsequent evidence steps can compute
	// video_offset_ms (P4.4 PTS sync). Best-effort; failure here only loses
	// the offset calibration, not the recording.
	_ = os.WriteFile(filepath.Join(run.Dir, "video.start.ms"), []byte(strconv.FormatInt(time.Now().UnixMilli(), 10)+"\n"), 0o644)
	appendCommand(run, "mav evidence start", CommandResult{})
	fields := map[string]string{"run": run.ID, "file": path, "pid": strconv.Itoa(pid)}
	if hasFlag(args, "--network") {
		var out bytes.Buffer
		networkArgs := []string{"--run", run.ID}
		if port := flagValue(args, "--port"); port != "" {
			networkArgs = append(networkArgs, "--port", port)
		}
		if err := commandOutputErr(c.withStdout(&out).networkStart(ctx, GlobalOptions{}, networkArgs), out.String(), "network_start_failed"); err != nil {
			_ = stopRunProcess(c.Runner, pid)
			_ = os.Remove(filepath.Join(run.Dir, "video.pid"))
			removeProcess(run, pid)
			return Fail("evidence_network_start_failed", map[string]string{
				"run":   run.ID,
				"video": path,
				"error": firstLine(out.String()),
			}).Write(c.Stdout)
		}
		fields["network"] = filepath.Join(run.Dir, "network.har")
	}
	return c.OK("evidence.start", fields).Write(c.Stdout)
}

func (c CLI) evidenceStep(ctx context.Context, opts GlobalOptions, args []string) error {
	cfg, err := LoadConfig(c.Root)
	if err != nil {
		return c.failConfig(err)
	}
	c.resolveConfigTools(&cfg)
	if _, err := c.resolveConfigTarget(&cfg); err != nil {
		return c.failTargetCommand(err)
	}
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	name := flagValue(args, "--name")
	if name == "" {
		name = "step"
	}
	name = safeFileName(name)
	steps := LoadEvidenceSteps(run)
	idx := len(steps) + 1
	file := filepath.Join(run.Dir, "steps", fmt.Sprintf("%02d_%s.png", idx, name))
	result, err := c.captureScreenshot(ctx, cfg, file)
	if err != nil {
		return Fail("tool_missing", captureToolMissingFields(cfg)).Write(c.Stdout)
	}
	if result.Err != nil {
		fields := map[string]string{"stderr": firstLine(result.Stderr)}
		addMacScreenRecordingNext(fields, cfg, result.Stderr)
		return Fail("evidence_step_failed", fields).Write(c.Stdout)
	}
	step := EvidenceStep{Name: name, Note: flagValue(args, "--note"), File: file, Kind: "screenshot"}
	attachStepTimings(run, &step)
	attachStepTree(ctx, c, cfg, run, &step, idx, name)
	if err := AppendEvidenceStep(run, step); err != nil {
		return err
	}
	appendCommand(run, "mav evidence step --name "+name, result)
	fields := map[string]string{"run": run.ID, "name": name, "file": file}
	if step.TreePath != "" {
		fields["tree"] = step.TreePath
	}
	if step.DeltaPath != "" {
		fields["tree_delta"] = step.DeltaPath
	}
	return c.OK("evidence.step", fields).Write(c.Stdout)
}

func (c CLI) evidenceStop(ctx context.Context, opts GlobalOptions, args []string) error {
	run, err := c.resolveRun(flagValue(args, "--run"))
	if err != nil {
		return Fail("run_not_found", nil).Write(c.Stdout)
	}
	pid, err := readPID(filepath.Join(run.Dir, "video.pid"))
	if err != nil {
		return Fail("video_not_running", map[string]string{"run": run.ID}).Write(c.Stdout)
	}
	cfg, cfgErr := LoadConfig(c.Root)
	targetWarn := ""
	if cfgErr == nil {
		c.resolveConfigTools(&cfg)
		// Reported, never fatal. Everything below this point is teardown --
		// stopping the recorder so the mp4 index gets written, signalling
		// the process, clearing video.pid, the commands trail -- and none
		// of it can be retried later, because a required target_command
		// failure is deliberately not cached, so every retry of `mav
		// evidence stop` would fail the same way and the recording would
		// never be finalised. This function already tolerates a missing
		// config for the same reason.
		if _, err := c.resolveConfigTarget(&cfg); err != nil {
			targetWarn = targetCommandWarnText(err)
		}
	}
	// The recorder is asked to stop BEFORE the process holding it is
	// signalled. On macOS only the daemon can write the mp4's index, and a
	// file cut off without one is a plausible-looking video no player will
	// open, which is worse than no video at all.
	videoStopWarn := c.stopVideoThroughDriver(ctx, cfg, run, pid)
	if videoStopWarn != "" && fileExists(filepath.Join(run.Dir, "video-driver.json")) {
		return Fail("video_stop_failed", map[string]string{"run": run.ID, "error": videoStopWarn, "next": "the recorder remains tracked; retry mav evidence stop"}).Write(c.Stdout)
	}

	if !fileExists(filepath.Join(run.Dir, "video-driver.json")) {
		_ = stopRunProcess(c.Runner, pid)
	}
	_ = os.Remove(filepath.Join(run.Dir, "video.pid"))
	removeProcess(run, pid)
	// Everything below reads the video off this machine's disk, and when the
	// run happened in a VM the recorder wrote it on the other one. Without
	// this the checks fail on a video that exists, and the run reports
	// video_not_written about a file that arrives seconds later with the
	// normal evidence sync.
	c.syncVMEvidence(ctx)
	c.pruneMacVideoLeftovers(cfg, run)
	fields := map[string]string{"run": run.ID, "file": evidenceVideoPath(cfg, run)}
	if videoStopWarn != "" {
		fields["video_warn"] = videoStopWarn
	}
	if issue := videoLogIssue(filepath.Join(run.Dir, "video.log")); issue != "" {
		return Fail("video_recording_failed", map[string]string{"run": run.ID, "file": fields["file"], "log": filepath.Join(run.Dir, "video.log"), "error": issue}).Write(c.Stdout)
	}
	if !waitForFile(fields["file"], 6*time.Second) {
		return Fail("video_not_written", map[string]string{"run": run.ID, "file": fields["file"], "log": filepath.Join(run.Dir, "video.log")}).Write(c.Stdout)
	}
	validation, err := waitForEvidenceVideo(fields["file"], 6*time.Second)
	if err != nil || !validation.OK {
		if validation.Issue == "" {
			validation.Issue = "video_invalid"
		}
		duration := "0s"
		if validation.Duration > 0 {
			duration = validation.Duration.String()
		}
		return Fail("video_invalid", map[string]string{"run": run.ID, "file": fields["file"], "duration": duration, "issue": validation.Issue, "log": filepath.Join(run.Dir, "video.log")}).Write(c.Stdout)
	}
	fields["duration"] = validation.Duration.String()
	if filepath.Ext(fields["file"]) == ".mp4" {
		// Already H.264: transcoding it would spend ffmpeg on producing the
		// same thing under a different name.
		fields["video_mp4"] = fields["file"]
	} else if mp4, err := c.transcodeEvidenceVideo(ctx, fields["file"]); err == nil {
		fields["video_mp4"] = mp4
	} else {
		fields["video_mp4_warn"] = err.Error()
	}
	if findRunningNetworkPID(run) > 0 {
		var out bytes.Buffer
		if err := c.withStdout(&out).networkStop(ctx, GlobalOptions{}, []string{"--run", run.ID}); err == nil {
			fields["network"] = filepath.Join(run.Dir, "network.har")
		} else {
			fields["network_warn"] = firstLine(out.String())
		}
	}
	if !hasFlag(args, "--no-capture") {
		cfg, cfgErr := LoadConfig(c.Root)
		if cfgErr == nil {
			c.resolveConfigTools(&cfg)
			// Same reasoning as above: the final screenshot is best-effort
			// and must not cost the run its teardown or its trail entry.
			if _, err := c.resolveConfigTarget(&cfg); err == nil {
				file := filepath.Join(run.Dir, "steps", fmt.Sprintf("%02d_final.png", len(LoadEvidenceSteps(run))+1))
				if result, err := c.captureScreenshot(ctx, cfg, file); err == nil && result.Err == nil {
					_ = AppendEvidenceStep(run, EvidenceStep{Name: "final", Note: flagValue(args, "--note"), File: file, Kind: "screenshot"})
					fields["screenshot"] = file
				}
			} else if targetWarn == "" {
				targetWarn = targetCommandWarnText(err)
			}
		}
	}
	if targetWarn != "" {
		fields["target_command_warn"] = targetWarn
	}
	appendCommand(run, "mav evidence stop", CommandResult{})
	return c.OK("evidence.stop", fields).Write(c.Stdout)
}

func (c CLI) transcodeEvidenceVideo(ctx context.Context, source string) (string, error) {
	if source == "" {
		return "", fmt.Errorf("video_source_missing")
	}
	out := strings.TrimSuffix(source, filepath.Ext(source)) + ".mp4"
	result := c.Runner.Run(ctx, "/usr/bin/avconvert",
		"-p", "PresetHighestQuality",
		"-s", source,
		"-o", out,
		"--replace",
	)
	if result.Err != nil || result.Code != 0 {
		issue := firstLine(result.Stderr)
		if issue == "" {
			issue = firstLine(result.Stdout)
		}
		if issue == "" && result.Err != nil {
			issue = result.Err.Error()
		}
		if issue == "" {
			issue = "avconvert_failed"
		}
		return "", fmt.Errorf("%s", issue)
	}
	if !fileExists(out) {
		return "", fmt.Errorf("video_mp4_not_written")
	}
	return out, nil
}

func videoDuration(path string) (time.Duration, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return mp4Duration(data)
}

type VideoValidation struct {
	OK       bool
	Duration time.Duration
	Frames   int
	Issue    string
}

const minEvidenceVideoDuration = 500 * time.Millisecond
const minEvidenceVideoFrames = 2

func ValidateEvidenceVideo(path string) VideoValidation {
	data, err := os.ReadFile(path)
	if err != nil {
		return VideoValidation{Issue: err.Error()}
	}
	duration, err := mp4Duration(data)
	if err != nil || duration <= 0 {
		return VideoValidation{Issue: "duration_missing"}
	}
	frames := mp4VideoFrameCount(data)
	if duration < minEvidenceVideoDuration {
		return VideoValidation{Duration: duration, Frames: frames, Issue: "duration_too_short"}
	}
	if frames > 0 && frames < minEvidenceVideoFrames {
		return VideoValidation{Duration: duration, Frames: frames, Issue: "frame_count_too_low"}
	}
	return VideoValidation{OK: true, Duration: duration, Frames: frames}
}

func waitForEvidenceVideo(path string, timeout time.Duration) (VideoValidation, error) {
	deadline := time.Now().Add(timeout)
	var last VideoValidation
	for {
		validation := ValidateEvidenceVideo(path)
		if validation.OK {
			return validation, nil
		}
		last = validation
		if time.Now().After(deadline) {
			if last.Issue == "" {
				last.Issue = "video_invalid"
			}
			return last, fmt.Errorf("%s", last.Issue)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func waitForVideoDuration(path string, timeout time.Duration) (time.Duration, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		duration, err := videoDuration(path)
		if err == nil && duration > 0 {
			return duration, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = fmt.Errorf("video_duration_missing")
			}
			return 0, lastErr
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func mp4Duration(data []byte) (time.Duration, error) {
	timescale, duration, ok := findMVHDDuration(data)
	if !ok || timescale == 0 || duration == 0 {
		return 0, fmt.Errorf("video_duration_missing")
	}
	return time.Duration(duration) * time.Second / time.Duration(timescale), nil
}

func findMVHDDuration(data []byte) (uint64, uint64, bool) {
	for offset := 0; offset+8 <= len(data); {
		size := int(binary.BigEndian.Uint32(data[offset : offset+4]))
		kind := string(data[offset+4 : offset+8])
		header := 8
		if size == 1 {
			if offset+16 > len(data) {
				return 0, 0, false
			}
			wide := binary.BigEndian.Uint64(data[offset+8 : offset+16])
			if wide > uint64(len(data)-offset) {
				return 0, 0, false
			}
			size = int(wide)
			header = 16
		} else if size == 0 {
			size = len(data) - offset
		}
		if size < header || offset+size > len(data) {
			return 0, 0, false
		}
		payload := data[offset+header : offset+size]
		if kind == "mvhd" {
			return parseMVHD(payload)
		}
		if isContainerAtom(kind) {
			if scale, dur, ok := findMVHDDuration(payload); ok {
				return scale, dur, true
			}
		}
		offset += size
	}
	return 0, 0, false
}

func mp4VideoFrameCount(data []byte) int {
	frames, _ := findSTSZSampleCount(data)
	return frames
}

func findSTSZSampleCount(data []byte) (int, bool) {
	for offset := 0; offset+8 <= len(data); {
		size := int(binary.BigEndian.Uint32(data[offset : offset+4]))
		kind := string(data[offset+4 : offset+8])
		header := 8
		if size == 1 {
			if offset+16 > len(data) {
				return 0, false
			}
			wide := binary.BigEndian.Uint64(data[offset+8 : offset+16])
			if wide > uint64(len(data)-offset) {
				return 0, false
			}
			size = int(wide)
			header = 16
		} else if size == 0 {
			size = len(data) - offset
		}
		if size < header || offset+size > len(data) {
			return 0, false
		}
		payload := data[offset+header : offset+size]
		if kind == "stsz" {
			if len(payload) < 12 {
				return 0, false
			}
			return int(binary.BigEndian.Uint32(payload[8:12])), true
		}
		if isContainerAtom(kind) {
			if frames, ok := findSTSZSampleCount(payload); ok {
				return frames, true
			}
		}
		offset += size
	}
	return 0, false
}

func parseMVHD(payload []byte) (uint64, uint64, bool) {
	if len(payload) < 20 {
		return 0, 0, false
	}
	version := payload[0]
	switch version {
	case 0:
		if len(payload) < 20 {
			return 0, 0, false
		}
		return uint64(binary.BigEndian.Uint32(payload[12:16])), uint64(binary.BigEndian.Uint32(payload[16:20])), true
	case 1:
		if len(payload) < 32 {
			return 0, 0, false
		}
		return uint64(binary.BigEndian.Uint32(payload[20:24])), binary.BigEndian.Uint64(payload[24:32]), true
	default:
		return 0, 0, false
	}
}

func isContainerAtom(kind string) bool {
	switch kind {
	case "moov", "trak", "mdia", "minf", "stbl", "edts", "udta", "meta":
		return true
	default:
		return false
	}
}

func idbTargetArgs(cfg Config, args ...string) []string {
	out := append([]string{}, args...)
	if udid := targetUDID(cfg); udid != "" {
		out = append(out, "--udid", udid)
	}
	return out
}

func swipeCoordinates(direction string) (string, string, string, string) {
	switch strings.ToLower(direction) {
	case "down":
		return "220", "260", "220", "760"
	case "left":
		return "360", "500", "80", "500"
	case "right":
		return "80", "500", "360", "500"
	default:
		return "220", "760", "220", "260"
	}
}

func isSwipeDirection(direction string) bool {
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case "up", "down", "left", "right":
		return true
	default:
		return false
	}
}

// evidenceVideoPath is where this target's recorder writes. The extension
// is not cosmetic: the simulator's recorder produces QuickTime and the
// Mac's produces H.264, and reportVideo/transcodeEvidenceVideo both branch
// on which one they are looking at.
func evidenceVideoPath(cfg Config, run RunState) string {
	legacy := filepath.Join(run.Dir, "video.mov")
	if fileExists(legacy) {
		return legacy
	}
	return filepath.Join(run.Dir, "video.mp4")
}

// startMacVideoRecording routes CapVideo instead of naming a tool, which is
// the whole reason macOS gets video at all now: the drivers have recorded
// video since v0.12.0 and nothing ever reached them, because this function
// went straight to simctl and refused anything that was not a simulator.
func (c CLI) startMacVideoRecording(ctx context.Context, cfg Config, run RunState) (string, int, error) {
	target := targetFromConfig(cfg)
	driver, _, err := c.router().Route(ctx, drivers.CapVideo, target, "")
	if err != nil {
		return "", 0, fmt.Errorf("video_unsupported")
	}
	recorder, ok := driver.(drivers.VideoDriver)
	if !ok {
		return "", 0, fmt.Errorf("video_unsupported")
	}
	path := evidenceVideoPath(cfg, run)
	result, err := recorder.VideoStart(ctx, target, drivers.VideoSpec{OutPath: path})
	if err != nil {
		return "", 0, err
	}
	appendProcess(run, "video", result.PID, "video."+driver.ID())
	c.ensureRunWorker(run)
	return path, result.PID, nil
}

func (c CLI) startVideoRecording(ctx context.Context, cfg Config, run RunState) (string, int, error) {
	if targetKind(cfg) == drivers.KindMac {
		return c.startMacVideoRecording(ctx, cfg, run)
	}
	if err := c.requireAXe2(ctx, cfg); err != nil {
		return "", 0, err
	}
	target := targetFromConfig(cfg)
	d, _, err := c.router().Route(ctx, drivers.CapVideo, target, "")
	if err != nil {
		return "", 0, err
	}
	recorder, ok := d.(drivers.VideoDriver)
	if !ok {
		return "", 0, fmt.Errorf("video_unsupported")
	}
	path := evidenceVideoPath(cfg, run)
	result, err := recorder.VideoStart(ctx, target, drivers.VideoSpec{OutPath: path, LogPath: filepath.Join(run.Dir, "video.log"), FollowActiveDisplay: false})
	if result.PID > 0 {
		appendProcess(run, "video", result.PID, "video."+d.ID())
		c.ensureRunWorker(run)
	}
	if err != nil {
		return path, result.PID, err
	}
	// Capture identity is retained independently of later config/target changes.
	state := recordingIdentity{Driver: d.ID(), Target: target, Path: path}
	data, _ := json.Marshal(state)
	if err = os.WriteFile(filepath.Join(run.Dir, "video-driver.json"), data, 0600); err != nil {
		_ = recorder.VideoStop(ctx, target, result.PID)
		return path, result.PID, err
	}
	return path, result.PID, nil
}

// awaitVideoRecording blocks until `xcrun simctl io ... recordVideo` has
// actually started recording, or explains why it never will.
//
// Start() only reports that the process was forked, and xcrun reaches
// simctl through a shell wrapper that resolves the active developer
// directory first -- measured at over four seconds on a machine busy with
// builds. Everything a flow did in that window was recorded by nobody: a
// video.start followed by a short interaction produced an empty video.log
// and no file at all, and a longer one produced a fragment (measured:
// 658ms of video across a 5s step). Standalone use hid it because whoever
// types the next command spends those seconds anyway. It also turns an
// occupied recording slot into a failure at video.start, where it is
// actionable, instead of a video_not_written at the end of a run whose
// evidence is already gone.
//
// The wait reads the recorder's log off THIS machine's disk, so it applies
// only to a recorder running here: the fake runners the tests drive, and
// vmRunner, whose recorder writes its log on the guest, are skipped. A VM run
// therefore keeps the start race described above rather than timing out
// against a local file that will never appear; closing it there means
// reading the log through the Runner, which is a separate change.
func (c CLI) awaitVideoRecording(ctx context.Context, logPath string) error {
	if _, ok := c.Runner.(ExecRunner); !ok {
		return nil
	}
	deadline := time.Now().Add(videoRecorderStartTimeout)
	for {
		data, _ := os.ReadFile(logPath)
		if failure := videoLogFailure(string(data)); failure != "" {
			return fmt.Errorf("%s", failure)
		}
		if strings.Contains(strings.ToLower(string(data)), videoRecordingStartedMarker) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("video_recorder_not_ready after %s", videoRecorderStartTimeout)
		}
		// ctx is what started the recorder (ExecRunner.Start uses
		// CommandContext), so a cancelled ctx means the process this loop is
		// waiting on is already dead. Waiting out the rest of the timeout
		// after that is 30 seconds spent watching a log nobody will write.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// videoRecorderStartTimeout bounds the wait above: well past the worst
// wrapper resolution measured on a loaded machine, and still bounded, so a
// simulator that will never record fails one step instead of hanging the
// run.
const videoRecorderStartTimeout = 30 * time.Second

// videoRecordingStartedMarker is what simctl prints once frames are
// actually being captured. Matched lowercase, like every other read of this
// log.
const videoRecordingStartedMarker = "recording started"

// existingEvidenceIssue names the state that would make starting a
// recording produce a broken or ambiguous artifact, and nothing else.
//
// Both conditions are about the recorder, because the recorder is what
// cannot be shared: `simctl io <udid> recordVideo` refuses a second
// concurrent recording on a simulator ("Host recording is already in
// progress") and refuses to write over an existing file ("cannot save
// recorded video output into a file that already exists"). Starting anyway
// leaves a run whose video.pid points at a process that died on arrival.
//
// Screenshot evidence deliberately does NOT count. A run that already has
// named steps is the normal shape of a flow, not a dirty run: the
// documented pattern is to capture the navigation that gets the app into
// position, then start recording the behaviour actually under test
// (`capture: {name: ...}` steps, then `video.start`). Treating those steps
// as leftovers failed that flow at the recording step with
// evidence_run_not_clean -- surfacing through the flow runner as a bare
// video_start_failed in under a millisecond -- which meant no agent could
// record video inside a flow that captured anything first. Steps taken
// before the recording keep VideoOffsetMs zero (attachStepTimings only
// computes an offset once video.start.ms exists), which is exactly what
// "this happened before the video" should render as.
func existingEvidenceIssue(run RunState) string {
	if fileExists(filepath.Join(run.Dir, "video.pid")) {
		return "video_already_running"
	}
	if fileExists(filepath.Join(run.Dir, "video.mov")) || fileExists(filepath.Join(run.Dir, "video.mp4")) {
		return "video_exists"
	}
	return ""
}

func videoLogIssue(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return videoLogFailure(string(data))
}

// videoLogFailure names the recorder's own complaint, or "" if it has none.
//
// It reports the offending LINE, not the first line of the log. simctl
// always opens with a "Note: No display specified. Defaulting to display:
// ..." preamble, so returning firstLine meant a recording that died on an
// occupied slot reported that note as its error -- a message that says
// nothing is wrong, attached to a failure, which sends the reader looking
// at displays instead of at the process holding the slot.
func videoLogFailure(log string) string {
	if strings.Contains(strings.ToLower(log), "cannot save recorded video output into a file that already exists") {
		return "video_file_exists"
	}
	for _, line := range strings.Split(log, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "note:") {
			continue
		}
		if strings.Contains(lower, "error") || strings.Contains(lower, "failed") {
			return trimmed
		}
	}
	return ""
}

func readPID(path string) (int, error) {
	pidData, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(pidData)))
}

// execShellWaitDelay bounds how long an exec step's Wait keeps reading its
// pipes once the shell it started is gone. Zero — the default — means "until
// EOF", and EOF only arrives when every process holding the write end has
// closed it, orphaned grandchildren included. Long enough that a shell
// flushing a large build log on its way out is never truncated, short enough
// that a run is never held hostage by a process it no longer owns.
const execShellWaitDelay = 5 * time.Second

// watchParentShell prefixes an exec step's command with a watchdog that ends
// the step's process group the moment MAV itself is gone.
//
// The step's timeout, its Cancel and its WaitDelay all run inside MAV, so all
// three die with it: kill -9 the `mav run` process (a test harness reaping a
// child, a CI runner tearing down a job, a person out of patience) and the
// shell it had mid-step is reparented to launchd and keeps going. An exec
// step that waits on something -- `until [ -f ... ]` is the shape that bit us
// -- then waits forever, at whatever rate it polls. 348 of those, polling at
// 20Hz, put this machine at load average 124 with no single process above 15%
// CPU. Nothing collects them short of a reboot, and every `go test ./...` in
// this repo minted a fresh batch.
//
// macOS has no PR_SET_PDEATHSIG, so the death signal is a pipe: MAV holds the
// write end and never writes to it, the shell gets the read end as fd 3
// (ExtraFiles), and reading it blocks for exactly as long as MAV lives. The
// kernel closes MAV's descriptors however MAV dies, SIGKILL included, and the
// read returns EOF immediately. The watchdog then SIGKILLs the step's process
// group -- which Setpgid made the step's alone, so this can never reach MAV or
// anything else.
//
// It keeps sending that SIGKILL until the group is empty, because one is not
// enough: macOS can skip a member that is in the middle of fork() when a
// signal goes to its whole group. A shell polling with `sleep 0.05` forks
// twenty times a second, and so does a make starting compilers. Measured with
// one kill against TestExecStepShellDoesNotSurviveMav: 16 of 150 shells
// outlived MAV that way, against 0 of 150 with the same shell sitting in one
// long sleep, which never forks. That is also why the watchdog is no longer a
// member of the group it kills: the first kill would end it along with
// everything it reached, and nobody would be left to send the second. `set
// -m` starts it in a process group of its own, and `set +m` turns job control
// off again before the step's command runs, so whatever the command starts
// stays in the step's group as before. The loop stops when `kill` fails, which
// is when nothing is left in the group: the pgid cannot be handed to anyone
// else while a member still holds it, so the loop never signals a stranger.
//
// The same loop backs up reapProcessGroup when the step ends normally: MAV
// closes its end of the pipe right after reaping, so a member that the reap
// missed in the middle of fork() still gets killed, and on an empty group the
// first kill fails and the watchdog just exits.
//
// A pipe rather than polling `kill -0 $PPID`, which was the first shape of
// this fix and does not hold: `kill -0` succeeds on a zombie, and a parent
// SIGKILLed by a harness that never reaps it stays a zombie for as long as
// that harness lives. Measured, with that version in: one `go test ./...`
// left 205 shells polling a dead parent that still answered. Pid reuse is the
// same class of hole. EOF has neither failure mode, and no poll interval to
// lose a second to.
//
// The watchdog's own output goes to /dev/null so it never holds the step's
// pipes open (that would make every step pay WaitDelay), and `disown` keeps
// it out of the job table, so a command ending in a bare `wait` does not wait
// for a watchdog that outlives it by design.
func watchParentShell(command string) string {
	return "set -m\n" +
		`{ read -r -u 3 _; while kill -KILL -$$; do sleep 0.1; done; } >/dev/null 2>&1 &` + "\n" +
		"set +m; disown\n" +
		command
}

// killProcessGroup asks a process group started with Setpgid to stop. Signals
// the group (negative pid) rather than the leader alone, which is the whole
// point: the leader is a shell, and what actually needs stopping are the make
// and build processes underneath it.
func killProcessGroup(process *os.Process) error {
	if process == nil {
		return nil
	}
	if err := syscall.Kill(-process.Pid, syscall.SIGTERM); err != nil {
		return process.Signal(syscall.SIGTERM)
	}
	return nil
}

// reapProcessGroup removes whatever is left of an exec step's process group
// once the step is over, so a flow step can never hand a live process back to
// launchd. Unconditional and after the fact rather than only on the timeout
// path: a shell that exits cleanly while a backgrounded grandchild keeps
// running leaks exactly the same way, and it exits with status 0 while doing
// it. SIGKILL, because the step is already finished — there is nothing left
// to shut down gracefully, and a grandchild ignoring SIGTERM is precisely the
// case this exists to end.
//
// Wait has already reaped the leader by the time this runs, so its pid is
// free for the kernel to recycle — as a new group leader, in the worst case,
// which this would then kill along with its group. The signal-0 probe first
// is what keeps that out of the common path: a step whose group exited
// cleanly (nearly all of them) sends no signal at all. It narrows the window
// rather than closing it, since the probe and the kill are not atomic; that
// residue is accepted deliberately, because the alternative is leaving the
// orphans this whole change exists to collect. It can never reach MAV itself:
// Setpgid put the child in a group of its own, so -pid names that group or
// nothing.
func reapProcessGroup(process *os.Process) {
	if process == nil {
		return
	}
	if syscall.Kill(-process.Pid, 0) != nil {
		return
	}
	_ = syscall.Kill(-process.Pid, syscall.SIGKILL)
}

func stopProcess(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGINT); err == nil {
		time.Sleep(1500 * time.Millisecond)
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	_ = proc.Signal(syscall.SIGINT)
	time.Sleep(1500 * time.Millisecond)
	return nil
}

func waitForFile(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			return true
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func safeFileName(value string) string {
	value = strings.TrimSpace(transliterateLatin(strings.ToLower(value)))
	if value == "" {
		return "step"
	}
	var b strings.Builder
	lastDash := false
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "step"
	}
	return out
}

func transliterateLatin(value string) string {
	var b strings.Builder
	for _, r := range value {
		if repl, ok := latinASCII[r]; ok {
			b.WriteString(repl)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

var latinASCII = map[rune]string{
	'á': "a", 'à': "a", 'â': "a", 'ä': "a", 'ã': "a", 'å': "a", 'ā': "a", 'ă': "a", 'ą': "a",
	'ç': "c", 'ć': "c", 'č': "c",
	'ď': "d", 'đ': "d",
	'é': "e", 'è': "e", 'ê': "e", 'ë': "e", 'ē': "e", 'ė': "e", 'ę': "e",
	'í': "i", 'ì': "i", 'î': "i", 'ï': "i", 'ī': "i", 'į': "i",
	'ñ': "n", 'ń': "n",
	'ó': "o", 'ò': "o", 'ô': "o", 'ö': "o", 'õ': "o", 'ø': "o", 'ō': "o", 'ő': "o",
	'ú': "u", 'ù': "u", 'û': "u", 'ü': "u", 'ū': "u", 'ů': "u", 'ű': "u", 'ų': "u",
	'ý': "y", 'ÿ': "y",
	'ř': "r", 'ŕ': "r",
	'š': "s", 'ś': "s",
	'ť': "t",
	'ž': "z", 'ź': "z", 'ż': "z",
	'æ': "ae", 'œ': "oe", 'ß': "ss",
}

func withoutFlagValues(args []string, names ...string) []string {
	kept := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		matched := false
		for _, name := range names {
			if args[i] == name {
				i++
				matched = true
				break
			}
			if strings.HasPrefix(args[i], name+"=") {
				matched = true
				break
			}
		}
		if !matched {
			kept = append(kept, args[i])
		}
	}
	return kept
}

func flagValue(args []string, name string) string {
	for i, arg := range args {
		if arg == name && i+1 < len(args) {
			if name == "--install" {
				return strings.Join(args[i+1:], " ")
			}
			return args[i+1]
		}
		if strings.HasPrefix(arg, name+"=") {
			return strings.TrimPrefix(arg, name+"=")
		}
	}
	return ""
}

func hasFlag(args []string, name string) bool {
	for _, arg := range args {
		if arg == name {
			return true
		}
	}
	return false
}

// hasTargetFlag spots `--target` and `--target=...` anywhere in a command's
// arguments. It is a scan, not a parse: mav has no central flag parser, so a
// literal `--target` passed as some other flag's VALUE (`mav ui type --text
// --target`) is read as the flag and refused. That is the one false positive
// this accepts, and it fails loudly with the reason on screen, which is the
// trade the silent-acceptance defect was not offering.
func hasTargetFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--target" || strings.HasPrefix(arg, "--target=") {
			return true
		}
	}
	return false
}

func hasTool(cfg Config, tool string) bool {
	if cfg.Tools == nil {
		return false
	}
	return cfg.Tools[tool]
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}
	return ""
}

func appendFile(path, text string) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = file.WriteString(text)
}

func appendCommand(run RunState, command string, result CommandResult) {
	record := map[string]any{
		"time":    time.Now().Format(time.RFC3339),
		"command": command,
		"code":    result.Code,
	}
	if result.IDBCompanionRefreshed {
		record["idb_repaired"] = true
	}
	data, _ := json.Marshal(record)
	appendFile(run.Commands, string(data)+"\n")
}

func filterLines(lines []string, contains, level string) []string {
	out := []string{}
	for _, line := range lines {
		if line == "" {
			continue
		}
		if contains != "" && !strings.Contains(line, contains) {
			continue
		}
		if level != "" && !strings.Contains(strings.ToLower(line), strings.ToLower(level)) {
			continue
		}
		out = append(out, line)
	}
	return out
}

func countTreeNodes(raw string) int {
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return 0
	}
	var walk func(any) int
	walk = func(v any) int {
		switch t := v.(type) {
		case []any:
			total := 0
			for _, item := range t {
				total += walk(item)
			}
			return total
		case map[string]any:
			total := 1
			if children, ok := t["children"]; ok {
				total += walk(children)
			}
			return total
		default:
			return 0
		}
	}
	return walk(parsed)
}

func isEmptyAXTree(raw string) bool {
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return false
	}
	roots := []any{}
	switch value := parsed.(type) {
	case []any:
		roots = value
	case map[string]any:
		roots = []any{value}
	default:
		return false
	}
	if len(roots) != 1 {
		return false
	}
	root, ok := roots[0].(map[string]any)
	if !ok {
		return false
	}
	role := stringField(root, "role", "type")
	if role != "AXApplication" && !strings.EqualFold(role, "application") {
		return false
	}
	if children, ok := root["children"].([]any); ok && len(children) > 0 {
		return false
	}
	frame := stringField(root, "AXFrame")
	if strings.Contains(frame, "{0, 0}, {0, 0}") || strings.Contains(frame, "0,0,0,0") {
		return true
	}
	if frameMap, ok := root["frame"].(map[string]any); ok {
		width := fmt.Sprint(frameMap["width"])
		height := fmt.Sprint(frameMap["height"])
		return (width == "0" || width == "0.0") && (height == "0" || height == "0.0")
	}
	return countTreeNodes(raw) <= 1 && len(ExtractElements(raw)) == 0
}

func sameTreeForRoute(a, b string) bool {
	left := ExtractElements(a)
	right := ExtractElements(b)
	if len(left) == 0 || len(right) == 0 || len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
