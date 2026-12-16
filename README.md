<p align="left">
  <img src="assets/logo.png" alt="mav logo" width="120">
</p>

# MAV

[![CI](https://github.com/bitomule/mav/actions/workflows/ci.yml/badge.svg)](https://github.com/bitomule/mav/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/bitomule/mav?display_name=tag)](https://github.com/bitomule/mav/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

The iOS and macOS control plane for AI coding agents: one command surface, native
drivers underneath, and evidence your agent can hand back to a human.

<p align="center">
  <img src="assets/hero.png" alt="A split screen showing an iOS simulator on the left and a terminal on the right running mav ui tap, mav ui tree, and mav capture, with compact agent-readable output" width="820">
</p>

Mobile Agent Verifier (`mav`) is the interface between an agent and Apple platforms:
iOS simulators, physical devices, and macOS apps. The
agent asks for intent-level operations like `ui tree`, `tap`, `pinch`,
`network start`, or `evidence report`; MAV routes each operation to the best
native backend available on that target, records what happened, and returns a
compact result the next turn can act on.

Most MAV commands execute one concrete operation. For a bounded objective,
`mav goal "<objective>"` can observe, choose one operation and target at a time,
act, and verify a caller-declared success condition.

```sh
mav goal "open the project details" --mode navigation --succeeded-when 'title:"Project details"'
mav goal 'Enter "Sample" in the Name field' --succeeded-when 'value:"name=Sample"'
```

Goal distinguishes `succeeded=true|false|unverified` from the model's
`reported_success` and each input's delivery receipt. A model saying `done`
does not verify success. An initially satisfied condition reports
`already_satisfied` with zero actions. YAML `goal` steps require
`succeededWhen`; typed text comes only from quoted literals or declared inputs.
The cap remains 12 goal actions and 90 seconds. Partial or unknown input is
never replayed. See the [goal contract](docs/design/goal-engine.md) and
[comparison harness](tools/goal-bench/README.md). `goto` is retired in 0.35.0;
the [migration guide](docs/goal-migration.md) covers CLI and YAML replacements.

## Why MAV?

MAV gives agents one stable API over the messy Apple toolchain. Agents ask for a
capability; MAV picks the driver for the selected simulator or device and
returns compact output the next turn can parse:

- AXe 2 provides iOS trees, semantic and coordinate input, keyboard input,
  gestures, screenshots and video on simulators and real iPhones/iPads.
- CoreDevice installs, launches and terminates apps on physical devices.
- Baguette serves the simulator system tree, keyboard dismissal, W3C input and
  input healing. idb serves device logs and crash retrieval. `mav setup
  --install deps` installs both next to AXe 2.
- Simulator lifecycle and logs use simctl; crash checks read DiagnosticReports.
- Simulator and macOS network evidence goes through mitmproxy HAR capture.
- macOS accessibility tree, window capture, taps, and typing go through cua-driver;
  axcli delivers input to accessory windows cua-driver cannot resolve.
- macOS lifecycle, video, logs, and crashes go through the system: `screencapture`,
  `log stream`, and the same `.ips` crash format iOS uses.

Runs can record accepted video, named screenshots, accessibility tree snapshots,
log tails, crash reports, command trails, and optional HAR network traffic.
`mav evidence report` writes a verified manifest for those artifacts; the MAV
skill turns the manifest into a visual HTML report for humans.

Native MAV YAML flows compose setup, UI actions, waits, assertions, logs,
crashes, network capture, and report generation without hiding the underlying
command trail.

MAV uses a project-local launch recipe to build, locate, install, and launch
the app. Bazel, Xcode, Tuist, Make, Just, and project scripts are setup-time
templates only; runtime executes the configured recipe.

## How an agent uses MAV

<p align="center">
  <img src="assets/loop.png" alt="The mav loop: agent decides next action, mav executes a deterministic command, agent reads the compact output, loops" width="720">
</p>

Each call is one verb. The agent picks the next verb based on the previous
output. The commands that cover most flows are `mav ui tree`, `mav ui tap`,
`mav capture`, and `mav logs`. Use `mav --help` and nested help such as
`mav ui tap --help` or `mav evidence report --help` for the full command
surface.

## Used at

`mav` runs in development on these production iOS apps:

- [Undolly](https://undolly.app) — finding duplicate photos
- [Boxy](https://boxy-app.com/) — organising physical items
- [HiddenFace](https://hiddenface.app) — privacy-first face blur

## Status

MAV is early and evolving. The current stable pieces are:

- Configurable project launch recipes.
- Setup-time detection for common project launch commands.
- Simulator selection, boot, install, launch, screenshot, and video.
- Physical device selection, install, launch, logs, screenshots, UI actions,
  crashes, and evidence screenshots.
- AXe-first accessibility tree inspection and semantic interactions.
- AXe 2 coordinate taps, physical-device input, video and settings.
- Optional Baguette system UI tree and keyboard helpers on simulator.
- Native MAV YAML flows through `mav run`.
- Verified evidence manifests in `.mav/runs/<run-id>/report.json`; the MAV
  skill authors the visual HTML report from that data.
- Filtered unified log capture for explicit MAV probes.
- macOS targets: launch, quit, openURL, clipboard, clear-state, accessibility tree,
  window capture, taps, and typing through cua-driver, with axcli as the
  accessory-window input hatch.
- macOS network capture through mitmproxy, with automatic system-proxy setup and
  restore, and VM-gated system-clock time travel.
- Platform profiles and named fixtures in `.mav/config.yaml`.

![MAV driver router](assets/router.svg)

## Platforms

`mav` drives iOS simulators, physical iOS devices, and macOS apps. `target_kind` in
`.mav/config.yaml` picks one: `simulator`, `device` or `macos`.

## macOS

`target_kind: macos` is a first-class target. A macOS app has no UDID: its identity is
its bundle id plus the `.app` path the launch recipe resolves at runtime. Everything in
the core loop — `ui tree`, `ui tap`, `ui type`, `capture`, `logs`, `crashes`,
`evidence` — works. `ui swipe` translates to a scroll with the direction inverted, so a
flow written once means the same motion on both platforms. Multitouch gestures,
hardware buttons and `hideKeyboard` do not exist on macOS and return structured errors.

### Drivers

The canonical driver is [cua-driver](https://github.com/trycua/cua) (MIT). The reason
is structural, not preference: macOS grants Accessibility and Screen Recording **only
to interactive GUI processes**, so a CLI cannot hold them no matter how many times you
grant them to your terminal. The only architecture that works is a broker — an app that
owns the permissions, plus a socket — and cua-driver ships one: the binary mav invokes
lives inside `/Applications/CuaDriver.app`. It provides the accessibility tree with
geometry, window capture, and background input in one tool, and tree and capture come
out of the same call, so both describe the same instant.

mav starts the CuaDriver daemon itself when it is not running, with `open -g` so it
does not steal focus. Nobody has to know the launch command.

[axcli](https://github.com/andelf/axcli) stays installed as an escape hatch, input
only, for one case: cua-driver resolves the window through `list_windows`, and an app
whose entire UI lives in an accessory window — a floating panel, a HUD, a popover, a
SwiftUI onboarding — needs to be addressed by pid. axcli targets by `--app` and needs
no window id. When cua-driver hits this it fails with `no on-screen window for pid`,
which is not "the app is not open"; retry the interaction with `--prefer-driver axcli`.

Video and full-screen capture fall back to the system `screencapture`. A full-screen
shot is worse evidence than a window-scoped one, so it only wins when nothing better
can resolve the window.

### Putting a macOS app under control

```bash
mav setup --install cua-driver axcli
cua-driver permissions grant
mav doctor
mav --profile mac open
mav --profile mac ui tree
```

`mav setup --install cua-driver` runs the upstream install script
(`curl -fsSL https://cua.ai/driver/install.sh | bash`). `cua-driver permissions grant`
is the only tested flow that registers the app in the System Settings panes by itself;
every other tool has to be added by hand through the panel's "+". `mav doctor` reports
Accessibility and Screen Recording by asking the daemon — the process that actually
holds the permissions — not the process running `mav`, and answers `unknown` instead of
lying with your terminal's permissions when the daemon is down.

### Network capture

`mav network start` works end to end on macOS: it starts mitmproxy, sets the system
proxy itself with `networksetup` — no sudo — on the network service the default route
leaves through, and `mav network stop`, and `mav stop`, restore it. The previous proxy
state is saved in the run directory, because start and stop are separate invocations
and a run that dies must not leave the machine pointing at a dead proxy. Verified:
`GET https://example.com/ -> 200` decrypted in the HAR.

If the mitmproxy CA is not trusted, the command says so with the exact
`security add-trusted-cert` command in a `ca_next` field. Without that trust, HTTPS
comes out as CONNECT tunnels with no content: a capture that looks like it works and
proves nothing.

### Time and location

`mav time travel --to <RFC3339>` and `mav time reset` work on macOS. `freeze` and
`scale` do not: on macOS the clock is the **system's**, not the app's, and a system
clock runs — it cannot be stopped or accelerated. On iOS, simtime interposes the
clock the app sees; on macOS the only per-process route is libfaketime through
`DYLD_INSERT_LIBRARIES`, which the hardened runtime blocks in any app signed for
distribution. Because travel moves the whole machine's clock, it is closed by default
outside a VM (detected through `kern.hv_vmm_present`); pass `--system-clock` to force
it on a host on purpose.

Location cannot be faked on macOS, and knowing why saves an afternoon: Xcode's
"Simulate Location" is not a debugger feature — it travels over the DVT channel, which
serves iOS devices, and does nothing against a macOS app. lldb has no equivalent
command. The tools that exist fake a connected iPhone, not the Mac. CoreLocationCLI
only reads. What remains is private locationd API or disabling SIP, and mav takes
neither road.

### Profiles

An app that ships iOS and macOS variants from one repo usually shares the debug bundle
id between them, so the bundle id cannot tell them apart. **Profiles** are a
per-platform overlay on the flat config: a block that overrides `target_kind`,
`app_target`, `process_name`, `target_command`, the log fields, and the launch recipe.
Selection order is `--profile`, then `MAV_PROFILE`, then `default_profile`; a requested
profile that does not exist fails naming the valid ones instead of silently falling
back to the base. A repo with one platform writes no profiles and nothing changes.

```yaml
bundle_id: com.example.app
target_kind: simulator

launch:
  mode: custom
  commands:
    build: bazelisk build //App:ExampleiOS
    app_path: ./scripts/mav-app-path.sh
    install: xcrun simctl install "$MAV_UDID" "$MAV_APP_PATH"
    launch: xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"

profiles:
  mac:
    target_kind: macos
    app_target: "//App:ExampleMac"
    process_name: Example
    launch:
      commands:
        build: bazelisk build //App:ExampleMac
        app_path: ./scripts/mav-app-path-mac.sh
        install: ""
        launch: ""

fixtures:
  empty:
    - ./scripts/wipe-demo-data.sh
  seeded:
    - ./scripts/seed-demo-data.sh
```

An absent profile key inherits from the base; an explicit empty string annuls it, and
the distinction matters: `install: ""` and `launch: ""` are how the mac profile cancels
the inherited simctl commands. On macOS there is nothing to install — the app runs from
wherever it was built — and an empty launch routes to the driver, which executes
`Contents/MacOS/<binary>` directly because `open` does not propagate environment
variables, and the environment is how mav injects its configuration.

### Running the app in a disposable VM

A macOS target can run inside a throwaway VM instead of on your machine. The whole
config surface is one key:

```yaml
target_kind: macos
vm: true
```

There is no host, no IP, no job name and no tool name to configure, and that is
deliberate: which hypervisor mav leases the machine from is mav's business, and the
day it changes no `config.yaml` on anybody's disk should have to. `vm` also works
inside a profile, so one repo can carry a `mac` profile that runs here and a `mac-vm`
profile that does not.

Nothing else changes. `mav open`, `mav ui tree`, `mav ui tap`, `mav capture`,
`mav logs`, `mav crashes`, `mav network` and `mav evidence` take the same arguments and
answer the same way; only `vm=true` appears in their output so an agent chaining loose
commands can tell what it just drove. Evidence lands in the local `.mav/runs/<id>/`,
same as always — captures, trees, logs, HAR and `report.json` are pulled back out of
the guest after every command, because evidence that stays inside a machine that is
then handed back is not evidence.

The launch recipe splits across the two machines: `healthcheck`, `build` and `app_path`
run here, because a VM image carrying every project's build dependencies is not an
image anybody can share; `install`, the fixture, `launch` and `cleanup` run there,
because that is where the app runs. mav ships the checkout and the built bundle across
in between, at the same absolute paths they have here.

The machine is handed back on `mav stop`, at the end of a flow, and on an idle timeout
so an agent that crashes does not leave one running. That last one is not tidiness:
Virtualization.framework **and** the macOS EULA cap you at two concurrent macOS VMs, so
a leaked lease blocks the next run.

Two commands set it up:

```sh
mav setup --install vm            # installs the VM tooling
./scripts/build-mav-vm-image.sh   # builds the image, once
```

`mav doctor` reports `vm_tooling`, `vm_image`, the current lease and, once one is held,
`vm_guest`. Failures name the command that fixes them rather than dying deep inside a
run: tooling problems point at `mav setup --install vm`, image problems at
`scripts/build-mav-vm-image.sh`.

The machine itself is verified when mav takes it, once. An image missing a driver, or one
whose permission switches were never flipped, is caught before the run starts and handed
straight back instead of holding one of your two slots. The image build ends with
two switches you flip by hand — macOS 26 has no scriptable way to grant Accessibility
or Screen Recording — and after that they live on the disk that becomes the image.

One thing worth knowing before you rely on it: a development-signed bundle does not
launch in a clean VM. The entitlements tied to your team and device list get it killed on
sight, so mav re-signs the guest's copy ad-hoc and reports `resigned=adhoc` on `open`. You
are no longer running the exact binary you ship, and iCloud and push go with it.

The measured findings behind all of this, including four ways of seeding `TCC.db` that
do not work on macOS 26, live in [`examples/macos-vm/`](examples/macos-vm/).

### Fixtures

**Fixtures** are named states: lists of commands that leave the app in a known
situation before launch. mav does not know what a fixture does internally — it only
runs the commands — because how to seed is specific to each app. Pick one per run with
`--fixture <name>` on `mav open`, or `fixture:` on a flow's `open` step.

They run between the `install` and `launch` steps, and that placement is the point: it
is the only window where the app container already exists and nothing holds the app's
database open. mav quits a live instance from an earlier run before seeding, for the
same reason. Fixtures complement `launch.commands`, they do not replace them.
`--clear-state` composes: the container is wiped first, then the fixture seeds on top.
The applied fixture is recorded in the run's `report.json` — a run whose evidence does
not say which state it started from is not reproducible.

Fixtures work the same on iOS (the simulator's app container) and on macOS
(`~/Library/Containers/<bundle-id>/Data/`). `--fixture` is rejected together with
`--no-relaunch`, like `--clear-state` and for the same reason: `--no-relaunch` skips
the whole recipe, so the fixture would never run and the agent would validate against
data nobody seeded.

On macOS, `--clear-state` is the honest equivalent of an uninstall: it deletes the
app's container and preferences, not the app.

### What does not carry over from iOS

- cua-driver elements do **not** expose `AXIdentifier`. The `id` mav reports is the
  element's `element_token`, valid within the current snapshot — so `mav ui tap --id`
  on macOS does not have the across-runs stability that axe accessibility ids give on
  iOS. Read the tree first and target what it reports, or use `--text`.
- There is no menu-bar interaction and no window management: `mav` reads and drives an app's
  own UI, not the desktop around it.
- Running `mav` over SSH leaves it outside the Aqua session, where `screencapture`
  fails with `could not create image from display`. This is why the VM recipe needs
  the broker — see [`examples/macos-vm/`](examples/macos-vm/).

See the [historical macOS scope evaluation](docs/macos-scope-evaluation.md) for how this was
decided and what was deliberately left out.

## Requirements

- macOS.
- Xcode command line tools.
- Go, for development builds.
- AXe **2.0.4 or newer**, required for iOS targets. AXe 1 is rejected with an
  upgrade command; there is no compatibility layer. Homebrew installs AXe as a
  dependency of mav. AXe 2 stays the driver for the tree, taps, typing and
  gestures.
- Baguette **0.2.1 or newer**, for the simulator system UI tree, keyboard
  dismissal, W3C input and input healing.
- idb (client and `idb_companion` **1.6.4 or newer**), for device logs and
  crash retrieval. The router never picks it over AXe 2 for the tree: on the
  same screen AXe 2 read 27 labels and idb 20.

`mav setup --install deps` installs all three.

- cua-driver, for macOS targets: accessibility tree, window capture, taps, and
  typing. Install with `mav setup --install cua-driver`.
- axcli, for macOS input into accessory windows that cua-driver's `list_windows`
  cannot see. Installed from `bitomule/tap/axcli`.
- mitmproxy, optional, for `mav network start|stop` HAR capture on the
  simulator and on macOS, and for `mav network mock` on the simulator (10.1 or
  later, which replays HAR files). Install with `mav setup --install mitmproxy`.

Check the local environment:

```bash
mav doctor
```

`mav doctor` reports healthy capabilities through the same router that runs
commands, with separate simulator and physical-device entries. AXe 2 handles
UI, gestures and capture on both targets; CoreDevice handles physical app
lifecycle. Simulator crash checks use local DiagnosticReports. See the
[AXe 2 API and coverage matrix](docs/axe2.md) for platform restrictions.
On macOS targets, `mav doctor` reports Accessibility and Screen Recording by asking
the cua-driver daemon — the process that holds them — and the fix it prints is
`cua-driver permissions grant`.

Configure the project or install supported helper tools:

```bash
mav setup
```

`mav setup` is idempotent and interactive by default. It scaffolds or refreshes
`.mav/config.yaml` by detecting app identity, simulator defaults, UI tools, and
an editable launch recipe, then asks you to accept or replace each value.
Existing explicit choices in `.mav/config.yaml` are preserved. Use
`mav setup --non-interactive` for CI/scripts.

```bash
mav setup --install deps            # AXe 2, baguette and idb: every simulator driver
```

`mav setup --install idb` installs `fb-idb` with pipx (Python 3.12/3.13),
replacing an older one, and `facebook/fb/idb-companion` with Homebrew. Without
pipx it fails with `next="brew install pipx python@3.12, ..."` instead of
installing the companion alone. AXe and Baguette come from Homebrew
(`cameroncooke/axe/axe` and `tddworks/tap/baguette`). Homebrew 7 refuses
formulae from third-party taps until they are trusted, so setup runs
`brew trust --tap` for each tap first; asking mav to install the tool is the
consent.

After installing each tool, setup checks it with the same probe every command
runs. A tool still below mav's floor (an old formula `brew install` left in
place, for example with `HOMEBREW_NO_INSTALL_UPGRADE` set) gets an explicit
`brew upgrade`, and the result says `upgraded=<tool>`. If it is still below the
floor, setup fails with `setup_failed tool=<tool> floor=<version>` and the
command to run, instead of reporting ok.

`preferred_ui_driver` is no longer part of `.mav/config.yaml`: the router
always picked drivers by capability, health and cost, and never read it. A
config that still has it loads; `mav doctor` reports
`config_deprecated=preferred_ui_driver`, and the next `mav setup` rewrites the
file without it. Use `--prefer-driver` to choose a driver for one command.
`mav setup --install cua-driver` runs the upstream install script
(`curl -fsSL https://cua.ai/driver/install.sh | bash`); the binary it installs lives
inside `/Applications/CuaDriver.app`. axcli comes from `bitomule/tap/axcli`.

## Install

With Homebrew:

```bash
brew install bitomule/tap/mav
mav setup --install deps            # AXe 2 at the version mav needs
```

Install the MAV skill globally with Vercel's Skills CLI:

```bash
mav install-skills
```

This runs:

```bash
npx skills add bitomule/mav --skill mav --global --yes
```

That also installs one hook, because the skill directory carries a
`.claude-plugin/plugin.json`. In Claude Code the hook runs after a Bash call and
says so when the same thing had a cheaper form the agent did not use — today
that is an inline `jevi ask` where a question set (`-f`) would do. It says so
every time and keeps no state. It **never blocks a call, never rewrites one and
never decides a permission**; it prints one sentence and exits. To drop it,
delete `hooks/` from the installed skill, or disable the `mav` plugin.

Build from source:

```bash
git clone https://github.com/bitomule/mav.git
cd mav
make build
```

Run the development binary:

```bash
.build/mav help
```

Or put it on your `PATH`:

```bash
ln -sf "$PWD/.build/mav" /usr/local/bin/mav
```

Release binaries are built by the GitHub release workflow for tagged releases.
Homebrew packaging lives in `packaging/homebrew/mav.rb` and is published to
`bitomule/tap`.

The release workflow can also update `bitomule/homebrew-tap` automatically. The
`bitomule/mav` repo must define a `COMMITTER_TOKEN` secret with permission to
push to `bitomule/homebrew-tap`; this is the same pattern used by Koubou.

## Quick Start

Run from the root of an iOS app repo:

```bash
mav setup
mav sim list
mav sim select --device "iPhone 17 Pro Max" --ios 26
mav open
mav ui tree
```

`mav setup` scaffolds `.mav/config.yaml`. By default it is interactive: MAV detects a bundle id, selected simulator, locale/language,
available tools, and a launch recipe when it can infer one, then lets you accept
or replace each value. Use `mav setup --non-interactive` for CI/scripts.
Launch recipe detection is intentionally conservative: MAV recognizes explicit
`Makefile`/`justfile` MAV targets, `scripts/mav-build` plus
`scripts/mav-app-path`, and standard Bazel/Tuist/Xcode project shapes.

`mav open` executes the configured launch recipe. It creates a persistent run
directory under `.mav/runs/<run-id>/` and starts `logs.txt` for MAV probes. Use
`mav open --clear-state` to uninstall the configured bundle before install and
launch. If a Bazel app bundle from `bazel-out` fails simulator install with a
permission error, MAV copies the `.app` into the run directory with writable
permissions and retries the install.

Use `mav open --skip-build` when the app is already built and the recipe's
`build` step would only rebuild the same artifact. `app_path`, `install` and
`launch` still run -- only the build is skipped. `mav run flow.yaml
--skip-build` applies it to every `open` step in the flow, so a caller can build
once and then run the flow repeatedly (per language, per appearance) without
paying for the build again. See **Reusing a build across runs** below.

Use `mav open --no-relaunch` when the app was launched manually with custom
environment such as `SIMCTL_CHILD_*` and MAV should only attach run logging to
the app already in front.

Example compact output:

```text
ok cmd=setup bundle=com.example.app config=/repo/.mav/config.yaml launch_recipe=ok multitouch=missing multitouch_next="mav setup --install baguette"
ok cmd=open run=7fd logs=/repo/.mav/runs/7fd/logs.txt target="iPhone 17 Pro Max"
ok cmd=ui.tree driver=axe nodes=42 screen=unknown recognized_screen=settings screen_source=recognized
node index=1 id=settings_button label=Settings role=button enabled=true frame="{{20, 120}, {180, 44}}"
```

Use `--raw` only when the underlying tool output is needed:

```bash
mav --raw ui tree
```

## Help

```bash
mav --help
mav ui --help
mav ui tap --help
mav flow lint --help
mav evidence report --help
```

Help is intentionally hierarchical. The README explains the workflow; the CLI
owns the current command reference.

## Output Contract

Default output starts with one compact status line. Commands that inspect
structured state, such as `mav ui tree`, may add bounded detail lines after it:

```text
ok cmd=<command> key=value key=value
fail code=<error_code> key=value key=value
```

Examples:

```text
ok cmd=capture file=/tmp/mav/7fd/captures/20260503T120000.000.png run=7fd target_kind=simulator udid=E4C10E36-2C4E-4B2B-9C9C-1F4C6A9B7A11
ok cmd=logs file=/tmp/mav/7fd/logs.txt matches=1 run=7fd target_kind=simulator udid=E4C10E36-2C4E-4B2B-9C9C-1F4C6A9B7A11
fail code=ui_tree_empty driver=axe reason=simulator_accessibility_unavailable recovered=false
```

A `fail` line comes with exit status 1, and output is written even when the
command fails. Every command used to exit 0 regardless, so
`mav ui tap ... && next-step` chained past a failure; scripts and agents can
now branch on the exit code instead of parsing stdout.

Commands that acted on a simulator or device add `udid`/`target_kind` to
their success fields -- see [Knowing which target you just
used](#knowing-which-target-you-just-used).

The goal is to give agents the minimum useful fields: what happened, where the
artifact is, and what to do next when the command failed.

## Project And Run State

Project state:

```text
.mav/config.yaml
```

Run state:

```text
.mav/runs/<run-id>/logs.txt
.mav/runs/<run-id>/commands.jsonl
.mav/runs/<run-id>/evidence.jsonl
.mav/runs/<run-id>/steps/*.png
.mav/runs/<run-id>/trees/*.json
.mav/runs/<run-id>/video.mov
.mav/runs/<run-id>/crashes/
.mav/runs/<run-id>/report.json
.mav/runs/<run-id>/booted-simulator.json
.mav/runs/<run-id>/simulator.json
```

`simulator.json` records the simulator the run claimed; while the run holds
it, the run's commands target it.

`/tmp` may resolve to a macOS per-user temporary directory such as
`/var/folders/.../T`.

Prefer target selectors in this order:

1. Accessibility id: `mav ui tap --id home_settings_button`
2. Coordinates: `mav ui tap --x 398 --y 84`
3. Text: `mav ui tap --text Settings`

On macOS, `--id` values are cua-driver `element_token`s: valid within the current
snapshot, not stable across runs the way axe accessibility ids are on iOS.

Coordinates should be used only when the accessibility tree is insufficient and
a screenshot makes the target unambiguous. Text is the last fallback because
labels change with localization and copy edits.

## UI Usage

Start with the accessibility tree:

```bash
mav ui tree
mav ui tree --include-system
```

MAV chooses healthy drivers by capability. AXe 2 is the canonical iOS input,
tree and capture driver, including on physical devices. CoreDevice handles
physical installs and launches. Baguette and idb remain optional alternatives
for capabilities they provide.

### Semantic taps use physical touch

MAV passes `--tap-style physical` on every semantic tap. AXe's own default is
`automatic`: physical touch down/up for switches and toggles, and
FBSimulator's `tapAt` for everything else. `tapAt` drops the touch under load
and still exits 0 with `✓ Tap ... completed successfully`, so a tap that
evaporated is indistinguishable from one that worked -- the symptom is a flow
that keeps reporting `ok` while the screen never changes.

Measured on 2026-09-19, iPhone 17 Pro / iOS 26.3, tapping the same Settings
row from a clean launch each time and counting accessibility-tree nodes
before and after (135 on the root screen, 188 after navigating):

| `--tap-style` | Navigated |
| --- | --- |
| `automatic` (AXe's default) | 6 of 12, then 0 of 8 |
| `simulator` (`tapAt`, explicit) | 2 of 10 |
| `physical` | 10 of 10 |

All 30 exited 0 and printed success. End to end through `mav ui tap --text`
on the same simulator in the same minute: 0 of 10 before, 10 of 10 after.

For `mav ui tree` and semantic `mav ui tap`, `--prefer-driver auto` is the
default. Use `--prefer-driver axe` to debug AXe-only behavior. `mav ui tree
--include-system` asks baguette for the SpringBoard/system tree when a system
process or cross-app surface is in front (PHPicker, App Tracking Transparency,
permission prompts, SpringBoard, iOS 26 service processes). System-tree
inspection is simulator-only.

You rarely need `--include-system` to act on system UI. On a simulator,
`mav ui tap --text/--id`, `mav ui wait` and the flow `tap`, `wait`/`assert`,
`when: visible` and `whileNotVisible` fall back to that same system tree when
the app tree has no match (and, for a tap by text, no web control matches
either): the "“App” Wants to Use “example.com” to Sign In" alert of
`ASWebAuthenticationSession`, the first-keyboard tip, a permission prompt. The
order is always app, then web content, then system, so an app match wins. In the
system tree an exact label beats a title or value, and a button beats static
text; the element is tapped at the centre of its frame. The ok line (and the
flow step record) says `source=system`. `mav ui tree` itself stays app-only by
default. A physical device keeps its old behaviour and errors.

```bash
mav ui tap --text Continue   # ok cmd=ui.tap ... source=system via=system x=275 y=519 role=button
```

If `mav ui tap --text X` fails because AXe sees `X` as a value/placeholder but
not as a label, MAV reports `ui_tap_text_no_label_match` with `matched_value`.
Prefer stable accessibility ids when possible.

### Web content and sign-in sheets

WKWebView pages, Safari, `SFSafariViewController` and the sign-in sheet of
`ASWebAuthenticationSession` render in WebKit's own processes. The
accessibility tree that `mav ui tree` reads shows at most their host view (an
`SFAuthenticationView`, a scroll area): no fields, no buttons, no page text,
while the screenshot shows all of it.

With AXe 2.1.0 or newer, MAV reaches the controls of those pages through AXe's
web refs. AXe finds each page by hit testing, lists the links, buttons and
fields a tap would reach, and checks the element under the ref again just
before the tap. Measured on an iPhone 17 Pro simulator with iOS 26.4 and AXe
2.2.0, on both an ASWebAuthenticationSession sheet and an in-app WKWebView:

```bash
mav ui web                           # list the page's controls
# ok cmd=ui.web controls=3 driver=axe ...
# web ref=w1 role=text-field label=Username value=Username action=typeText
# web ref=w2 role=text-field value=Password action=typeText
# web ref=w3 role=button label="Log in" action=tap
mav ui type ana --text Username      # taps the web field, then types
mav ui type secret --text Password   # a field with no label goes by its value (placeholder)
mav ui tap --text "Log in"           # ok cmd=ui.tap ... via=web web_ref=w3
```

The fallback sits behind the existing selectors. It only runs after the tree
has no match for `--text`, so screens without web content behave exactly as
before. Flows get it too: `tap: {text: "Log in"}` and
`type: {where: {text: Username}, text: ana}` record `selector_via=web`. A
label that names two web controls fails with `selector_ambiguous` and lists
them; `--element-type Button` narrows them.

What it cannot do:

- Page text is not listed, only controls. `wait` and `assert` on web text
  cannot match it. When one times out on a screen with web content, MAV adds
  `web_controls=N` and a `next=` saying so, plus `web_match=` when the text is
  a control's label. Check page text on the screenshot instead.
- Web controls carry no accessibility ids, so only `--text` on its own names
  one; a selector with `--id` or `--value` is never redirected to a web
  control. A held, repeated, delayed or multi-touch tap, or one bound to a
  selected display or process, is explained but not sent through a ref. A
  miss whose input may already have been delivered is never followed by a web
  tap.
- `--verify` reports `verified=unavailable` on a web tap: the tree it compares
  cannot see the page.
- AXe lists web controls on simulators only. On a physical device, and with
  an AXe older than 2.1.0, tap by coordinates. `mav ui tree --point X,Y` names
  the element under a point and does reach into the page:

```bash
mav ui tree --point 150,247
# node index=1 label=Username role="text field" value=Username pid=8365 frame="{{97, 237}, {155, 21}}"
mav ui tap --x 174 --y 247
```

With an AXe older than 2.1.0, a missed tap on a screen whose tree shows a web
host view says `web_content=unreadable` and names the upgrade
(`brew update && brew upgrade cameroncooke/axe/axe`).

For exact syntax, ask the command:

```bash
mav ui tap --help
mav ui wait --help
mav ui pinch --help
```

`mav ui erase` dispatches through AXe on simulators and physical devices, sending HID usage 42
(Backspace) once per character, and reads the field back out of the
accessibility tree between rounds until it stops shrinking. It never reports
success it has not seen: a field that did not change answers
`ui_erase_ineffective`, a screen with no editable field answers
`ui_erase_no_field`, and a tree it cannot read answers
`ui_erase_unverifiable`. `mav ui hideKeyboard` dispatches through baguette on
simulator. Physical devices support erase; keyboard dismissal through
Baguette remains simulator-only. Tap outside a field to dismiss its keyboard
on a real device.

`mav ui longPress --x X --y Y [--duration 800ms]` uses AXe 2 on either iOS
target. Pinch, rotation and two-finger pan also use AXe 2. W3C actions remain
an optional Baguette capability. AXe cannot express a drifting pinch; an
explicit alternative driver can provide that operation.

Observation priority:

1. `mav ui tree`
2. `mav capture`
3. Video through `mav evidence start/stop` or flows

Screenshots are for visual layout, custom rendering, media/canvas UI, or
user-facing proof. The accessibility tree is cheaper and more useful for most
agent decisions.

If AXe/idb return a single empty `AXApplication` tree, MAV treats simulator
accessibility as unavailable. It attempts a simulator reboot, app relaunch, and
tree retry before returning `ui_tree_empty`.

When the tree is empty while the screen is not blank, MAV fails with
`ax_tree_stuck_empty` instead. The most likely cause is an XCUITest run that
drove the simulator earlier: AXe and idb then return an empty tree for every app
launched afterwards until the simulator reboots. `ui wait`, flow `wait` /
`waitUntil` / `assert` steps and `mav ui tree` / `mav ui find` all report it
instead of a bare timeout, with `next=` naming the reboot of that simulator.

## Native MAV Flows

`mav run <flow.yaml>` executes a native MAV YAML flow.

Use flows for repeatable feature validation:

```yaml
name: verify_daily_reminder
steps:
  - open: { clearState: true }      # clear-state is also accepted
  - go: { screen: settings }
  - wait: { text: Daily Reminder, timeout: 5s }
  - evidence.start: { network: true }
  - evidence.step: { name: before-toggle, note: Daily Reminder before tap }
  - tap: { text: Daily Reminder }
  - type: "Search text"
  - type: { text: "user@example.com" }
  - erase: { focused: true }
  - erase: { characters: 3 }        # exactly 3 backspaces in the focused field
  - press: enter                    # also backspace, tab, escape, space; home/lock/volume_up/volume_down stay hardware buttons
  - wait: { textRegex: "^Order #\\d+", timeout: 5s }   # textContains, textStartsWith and valueContains work too
  - hideKeyboard: {}
  - delay: 500ms
  - when: { visible: { text: Continue } }
    do:
      - tap: { text: Continue }
  - whileNotVisible:
      text: "You"
      timeout: 30s
      do:
        - tap: { id: onboarding_dismiss, optional: true }
        - delay: 500ms
  - waitUntil:
      any:
        - text: "Don't Allow"
        - text: "Allow"
        - changedFrom: before-toggle
      timeout: 5s
  - evidence.step: { name: after-toggle, note: Result after tapping reminder }
  - pinch: { x: 200, y: 450, scale: 0.5, panX: 80, panY: -40, duration: 800ms }
  - twoFingerPan: { x: 200, y: 450, panX: 80, panY: -40, duration: 800ms }
  - logs: { key: SettingsReached }
  - crashes: {}
  - evidence.stop: {}
  - report: {}
```

Semantic flow steps inherit the process-level `--prefer-driver auto|axe`
setting from `mav run`. A step can override it with `prefer-driver` when one
interaction needs a specific backend:

```yaml
- tap: { text: "Deporte y ocio", prefer-driver: axe }
- wait: { text: "Continuar", prefer-driver: axe, timeout: 5s }
```

This applies to `tree`, `tap`, `swipe`, `wait`, `assert`, `waitUntil`, and
`scrollUntil`.

Supported step types:

```text
open
goal
go
tree
tap
type
erase
hideKeyboard
swipe
pinch
twoFingerPan
wait
waitUntil
when
whileNotVisible
repeat
include
assert
capture
scrollUntil
delay
sleep
logs
exec
exec.stop
crashes
sim.appearance
sim.statusbar.set
sim.statusbar.clear
sim.keychain.clear
sim.media.add
sim.push
sim.memoryWarning
network.start
network.stop
network.status
network.mock
network.mock.stop
network.mock.assert
evidence.start
evidence.step
evidence.stop
video.start
video.stop
report
```

`hideKeyboard` dispatches through baguette on simulator. On device it returns
`hide_keyboard_unsupported_on_device`.

`sim.appearance` and `sim.statusbar.set|clear` control the simulator's light/dark
style and its status bar for App Store screenshots. Both are simulator-only; see
[App Store screenshots](#app-store-screenshots).

`type`, `delay`, and `sleep` accept both scalar and object forms. These are
equivalent:

```yaml
- type: "Search text"
- type: { text: "Search text" }
- delay: 500ms
- delay: { duration: 500ms }
- sleep: 500ms
- sleep: { duration: 500ms }
```

A field that fetches suggestions on every keystroke can drop characters when the
whole text arrives at once. `type` takes an opt-in pause between characters, as a
flow param or as a CLI flag; each character is then sent on its own, and a value
over 5s per character or one that is not a duration is rejected (`type_delay_invalid`):

```yaml
- type: { text: "Search text", delayPerChar: 100ms }
```

```sh
mav ui type "Search text" --delay-per-char 100ms
```

On failure, MAV stops run-owned processes, tries to capture failure evidence,
writes report data, and returns a compact failure line.

Use `mav goal "<objective>"` for navigation and action objectives. MAV owns the
observe–plan–act–verify loop; it does not run AXe's autonomous agent. Use
`--mode navigation` for the narrower navigation menu, or the default `action`
mode for supported taps, scrolling and caller-declared text in focused fields:

```sh
mav goal "the settings screen" --mode navigation \
  --succeeded-when 'title:"Settings"'
```

A YAML goal takes its objective and condition at the top level, without a
selector:

```yaml
- goal:
    goal: the screen that lists every category
    mode: navigation
    succeededWhen: 'screen:categoriesView'
    maxSteps: 6        # optional, 1..12
    timeout: 45s       # optional, up to 90s
```

Flows require an explicit `succeededWhen` and stop unless it is verified. On
the command line, inspect `succeeded=true|false|unverified`; a zero exit status
alone does not establish completion. `reported_success` records the model's
declaration separately. A condition true at entry returns `already_satisfied`
with zero actions and does not attribute an effect to the run.

The limits remain 12 goal actions and 90 seconds, plus at most three exact,
caller-named non-destructive permission dismissals. Partial or unknown input
is never repeated. A failed flow goal cannot retry earlier delivered input.

MAV 0.35.0 retires `goto`. Replace `mav goto` with `mav goal`,
`--arrived-when` with `--succeeded-when`, YAML `goto` with `goal`, and
`arrivedWhen` with `succeededWhen`. Old uses return migration diagnostics,
without silently executing an alias. See the [before/after migration guide](docs/goal-migration.md)
and [engine contract](docs/design/goal-engine.md).

Use `wait` for a single `id`, `text`, or `value`. Use `waitUntil` with `any`
when more than one result is acceptable, and use `changedFrom` after a named
evidence step when the UI change is visual rather than semantic.

Use `when` for optional UI. MAV evaluates the condition once; if it is visible,
it runs the `do` block, otherwise it skips the block without failing. `do`
blocks are for UI/evidence steps and cannot contain `open` or `exec`:

```yaml
- when: { visible: { id: ToggleX } }
  do:
    - tap: { id: ToggleX }
```

Use `whileNotVisible` for chained onboarding or permission surfaces. MAV repeats
the `do` block until the target `id`, `text`, `value`, or `any` condition is
visible, or until `timeout` expires:

```yaml
- whileNotVisible:
    text: "You"
    timeout: 30s
    do:
      - tap: { id: dismiss_button, optional: true }
      - delay: 500ms
```

Use `repeat` for a fixed number of passes. MAV runs the `do` block `times`
times in order, so a flow no longer has to unroll "do this three times" by hand.
`times` is a whole number from 1 to 1000, or a binding such as `${params.n}` (a
binding may be `0`, which runs nothing). `do` blocks cannot contain `open` or
`exec`, and a child that fails stops the loop at that iteration:

```yaml
- repeat:
    times: 3
    do:
      - tap: { id: next_page }
      - delay: 300ms
```

The step line reports `iterations` and `executed`, and the trail records every
child as `repeat.<action>` with its `iteration`. A failure carries
`iteration`, `child_step` and `child_action`. Optional children that were
skipped are counted in `skipped_children`, as in `when`.

`when` can also branch on a value an earlier step bound, not only on the screen.
`equals` and `notEquals` each take exactly two strings, usually a binding and a
literal. Values are compared exactly (case and whitespace included), and a
binding that does not exist fails the step instead of comparing as empty. When a
`when` has only comparisons it never reads the accessibility tree; when it also
names something visible (`visible`, `text`, `id`, `value`, `any`), both must
hold:

```yaml
- exec:
    cmd: ./scripts/check-item.sh
    out: item
- when: { equals: ["${exec.item.exists}", "false"] }
  do:
    - tap: { id: create_item }
- when:
    notEquals: ["${vars.mode}", "skip"]
    visible: { id: banner }
  do:
    - tap: { id: banner }
```

Use `include` to compose reusable sub-flows. The included file path is resolved
relative to the file that declares it, and `env` values are available to the
included flow as `${env.NAME}`. The `file` field may also reference values from
the same `env` block:

```yaml
- include:
    file: "components/auth/${env.USER}.mav.yaml"
    env:
      USER: sellersXp
      FRESH_INSTALL: true
```

### Running a suite of flows

`mav run` also takes a folder, so CI can run every flow of a project, pick a
subset by tag, keep going after a failure and hand the result to a test
reporter:

```sh
mav run flows/ --include-tags smoke --exclude-tags flaky \
  --continue-on-failure --junit build/mav-junit.xml
```

Label a flow with `tags:` at the top:

```yaml
name: checkout_with_card
tags: [smoke, checkout]
steps:
  - open: {}
```

- **Which flows.** A folder contributes every `.yaml`/`.yml` below it, in path
  order; hidden folders (`.mav`, `.git`) are skipped. Name several paths
  (`mav run flows/login flows/extra.yaml`) to combine folders and files. Files
  you only `include` from other flows are flows too as far as the suite can tell:
  keep them outside the folder you run.
- **Tags.** `--include-tags a,b` keeps flows that carry *any* of those tags;
  `--exclude-tags c` drops flows that carry any of them, and wins over an
  include. Both repeat and take comma-separated lists. Without `--include-tags`
  every flow is a candidate, tagged or not. Tags are case sensitive and contain
  no commas or spaces. Flows the filters drop are counted in `filtered=` and
  left out of the JUnit report.
- **Failure.** Every flow runs as its own `mav run` process with its own run
  directory. The suite stops after the first failed flow unless
  `--continue-on-failure` is set; flows it did not run are reported as skipped.
  A file that does not parse as a flow is an error (tags are unreadable, so a
  tag filter never hides it). A suite that selects no flow at all fails with
  `suite_empty` rather than passing without having tested anything.
- **Other flags.** `--param`, `--skip-build`, `--target` and `--jobs` apply to
  every flow (`--param` reaches only flows that declare it, and a name no flow
  declares is refused). Build once and pass `--skip-build` so the flows do not
  each rebuild. `--run` is not available: a suite creates one run per flow.
- **Output.** One compact line, `ok cmd=run suite=ID total=N passed=N failed=N
  skipped=N ...` (or `fail code=suite_failed ...` with a non-zero exit), plus a
  progress line per flow on stderr. `.mav/runs/<suite-id>/suite.json` lists every
  flow with its run id.
- **JUnit.** `--junit PATH` writes a JUnit XML report: one `<testsuite>` named
  `mav` with a `<testcase>` per flow (`classname` is the flow's path with dots,
  `name` its `name:`, `file` its path). A failed flow carries `<failure>` with
  its error code and mav's output; an unparseable flow carries `<error>`; a flow
  that was not run carries `<skipped>` with the reason. The report is written
  even when the suite fails, so CI can always publish it.

## Evidence

Evidence is explicit. Use it when a user needs proof of verification.

For feature behavior, use a flow with named evidence points:

```yaml
- open: {}
- tap: { id: HomeView.settingsButton }
- wait: { id: daily_reminder_button, timeout: 5s }
- video.start: {}
- evidence.step: { name: before-toggle, note: Before tapping Daily Reminder }
- tap: { id: daily_reminder_button }
- waitUntil:
    any:
      - id: notification_permission_alert
      - changedFrom: before-toggle
    timeout: 5s
- evidence.step: { name: after-toggle, note: After tapping Daily Reminder }
- video.stop: {}
- report: {}
```

Start recording as late as possible: navigate and wait for the state first when
navigation is setup, then record the behavior under test. Screenshots should
prove the behavior itself, not only that the app opened. The supported video
recording flow steps are `video.start` and `video.stop`; `evidence.start` and
`evidence.stop` remain supported aliases. Add `network: true` to
`evidence.start` when the proof window should also capture a simulator HAR via
mitmproxy:

```yaml
- evidence.start: { network: true }
- tap: { id: refresh_button }
- wait: { id: loaded_state, timeout: 10s }
- evidence.stop: {}
- report: {}
```

Flows can also control network capture explicitly:

```yaml
- network.start: {}
- tap: { id: refresh_button }
- network.status: {}
- network.stop: {}
```

### Network mocks: record once, replay with no backend

`network.mock` records the app's traffic against its real backend into a HAR
file once, and afterwards answers the app from that file with no backend at
all. The app does not change: no build flag, no base URL to inject.

The recommended way to write a mocked flow is **snapshot-test style**: declare
`file:` once (replay by default), keep your replay options (`strict`,
`ignoreParams`, `hosts`, `ignoreHosts`) in the YAML, and flip to recording from
the CLI when you want to create or refresh the HAR:

```yaml
# Snapshot-test style: put network.mock BEFORE open so launch requests are
# covered too. By default (record: false) this replays from the HAR.
- network.mock:
    file: mocks/search.har
    record: false                # false (default) | true | missing
    unmatched: 503               # status for a request with no recording (default 404)
    strict: true                 # fail the run if any in-scope request had no recording
    matchBody: true              # the request body has to match too
    ignoreParams: [ts, nonce]
    hosts: ["*.example.com"]     # allowlist: only record/replay matching hosts
    ignoreHosts: ["*.braze.com"] # denylist: exclude noisy SDK hosts from HAR & strict
- open: {}
- tap: { id: search_button }
- wait: { id: results, timeout: 10s }
- network.mock.stop: {}          # optional: without it the mock stops when the run ends
```

Record or refresh mocks for one flow or an entire suite without editing YAML:

```bash
mav run flow.yaml --record-mocks          # force record (overrides record: false)
mav run flows/ --record-mocks=missing     # record only flows whose HAR does not exist yet
mav run flows/ --record-mocks=none        # force replay (overrides record: true)
MAV_RECORD_MOCKS=1 mav run flows/         # same via env var (all|missing|none|1|0)
```

The explicit `record: FILE` and `replay: FILE` forms remain supported as well:

```yaml
- network.mock: { record: mocks/search.har }   # against the real backend
- network.mock: { replay: mocks/search.har }   # no backend at all
```

Paths are relative to the flow file. The CLI has the same flags:
`mav network mock --file FILE [--record[=true|false|missing]] | --record FILE | --replay FILE [--unmatched N] [--strict] [--match-body] [--ignore-params a,b] [--hosts a,b] [--ignore-hosts a,b] [--run ID]`,
stopped with `mav network stop` and read with `mav network status`.

How it works:

- **The traffic.** mav runs mitmproxy in local mode, limited to the folder the
  run's simulator installs apps into. mitmproxy's macOS network extension then
  captures that simulator's apps and nothing else: not the same app on another
  simulator, not the simulator's own processes, not the rest of the Mac.
  Reinstalling the app does not matter. mav boots the simulator if it has to
  and installs mitmproxy's certificate in it, so HTTPS is read too. Several
  runs can mock at once, each on its own simulator.
- **Snapshot mode (`file:` + `--record-mocks`).** With `file:`, `record` can be
  `false` (default: replay), `true` (always record), or `missing` (record if the
  HAR does not exist yet, replay once it does). Replay options (`strict`,
  `matchBody`, `ignoreParams`, `unmatched`) are tolerated and ignored while
  recording, so switching between record and replay never requires editing the
  rest of the step. `--record-mocks[=all|missing|none]` (or `MAV_RECORD_MOCKS`)
  overrides every `network.mock` step in `mav run` (both single flows and
  suites), including flows written with legacy `replay:`/`record:`.
- **Host filtering (`hosts` / `ignoreHosts`).** Real apps talk to analytics,
  attribution, and push SDKs (Braze, Adjust, DoubleClick, etc.) whose dynamic
  payloads bloat HAR files and break `strict: true`. Both `hosts` (allowlist)
  and `ignoreHosts` (denylist) accept case-insensitive glob patterns such as
  `*.example.com` (and can be combined). During **record**, ignored hosts still
  reach the real backend so the app behaves normally, but their entries are
  omitted from the saved HAR. During **replay**, ignored hosts are answered
  locally with `unmatched` (404 by default) without opening any network
  connection, are counted under `mock_ignored`, and do **not** count as
  `unmatched` (so `strict: true` stays green).
- **Recording.** In-scope requests go to the real backend and are written to
  the HAR; requests the app cancelled before getting a response (`status: 0`)
  are dropped (`mock_recording_dropped`). The file the flow names is replaced
  only when the run passes and something completed was recorded: a failed run
  never overwrites a good recording, it leaves the new one in the run directory
  and the report says where.
- **Matching.** A request matches a recording on method, scheme, host, port,
  path and query. The body only counts with `matchBody: true`; headers never
  count. `ignoreParams` leaves out query parameters that change on every
  request. Equal requests get the recorded responses in order, and the last
  one again once they run out.
- **Unrecorded requests** (for in-scope hosts) get `unmatched` (404) without
  going to the network, and the report warns about them. With `strict: true`
  the run fails with `network_mock_unmatched` and names them.
- **Hermetic.** A replay that opened a connection to any server fails the run
  with `network_mock_not_hermetic`, whatever else happened: it is a bug in mav
  or its configuration, never something to pass in silence.
- **Results.** The run's result line gets `mock_replayed` and `mock_unmatched`
  (`mock_recorded` and `mock_recording` when recording, plus `mock_ignored`
  when host filters excluded requests), `report.json` a `network_mock` section,
  and the run directory `network-mock.json` (the counters and the first
  unrecorded requests) and `network-mock.jsonl` (one line per request). What a
  replay served is in `network.har`, so the report's network section shows it
  as for a capture.
- **Limits.** Simulator only: a device or a Mac app is refused with
  `network_mock_unsupported`. One mock per run, and not together with
  `network.start` (`network_mock_conflicts_capture`).

Assert that the app made a request, or did not, with `network.mock.assert`.
It reads the mock's request log, so it needs no `exec` step and does not
depend on a loading state that a replay answers too fast to see:

```yaml
- tap: { id: buy_button }
- network.mock.assert:
    url: "/api/items/details?item_id=abc"
    method: GET          # optional, any case
    served: true         # default true
    timeout: 5s          # served: true waits up to this long (default 5s)
- network.mock.assert: { urlRegex: "/api/track", served: false }
```

- **`url`** is a path (`/api/items`) or a full URL (`https://api.example.com/api/items`).
  The request's path must be equal to it, not start with it. A full URL also
  needs the same scheme and host. Each query parameter in `url` must be in
  the request: `k=v` needs exactly `v`, `k=` needs an empty value, and a bare
  `k` accepts any value. Parameters the request has and `url` does not name
  are ignored. So `?item_id=` does not match `?item_id=abc`; write `?item_id`
  for any value.
- **`urlRegex`** is a Go regular expression searched (not anchored) in the
  full request URL as logged. A step takes `url` or `urlRegex`, not both.
- **`served: true`** passes when a matching request was answered by the mock:
  replayed, or recorded when the mock records. A request that was `unmatched`
  or on an ignored host does not count. It waits up to `timeout` for one.
- **`served: false`** passes when no matching request is in the log at all,
  answered or not. Without `timeout` it checks once; with one it watches that
  long and fails at the first match.
- The log covers the whole run since the mock started, and stays readable
  after `network.mock.stop`. The step is recorded in the run's steps like any
  other. It fails with `network_mock_assert_failed` and lists what it saw
  (`seen`: matching requests and how they were answered, `same_path`: requests
  to the same path whose query or method differ, `requests`: the total), or
  with `network_mock_assert_without_mock` when the run has no mock. Lint
  checks the step and warns when no `network.mock` comes before it.

What it does not cover:

- **DNS still leaves the Mac.** mitmproxy answers the HTTP requests, while the
  app's name lookups are resolved by the Mac as usual and do not count against
  `network_mock_not_hermetic`.
- **Traffic that is not the app's process**: WKWebView loads through
  WebKit's network process, and background downloads through `nsurlsessiond`.
  Neither is captured.
- **A recorded error can loop.** A replayed answer is instant, so an SDK that
  retries on an error it recorded can retry in a tight loop. Record flows
  where third-party SDKs do not fail.
- **The network extension needs approving once.** The first time, macOS asks
  to allow mitmproxy's network extension (System Settings > General > Login
  Items & Extensions > Network Extensions). Until then the mock fails with
  `network_mock_redirector_unavailable` and that step.
- **Recordings hold your secrets.** The HAR keeps tokens, cookies and personal
  data exactly as they went over the wire; mav redacts nothing. Record with
  test accounts, and clean the file before you commit it.

How this compares with Maestro: Maestro does not ship network mocking (its
experimental pages are gone from its documentation) and its guide points to
WireMock. With WireMock you write the rules by hand, the app has to read its
base URL from a launch variable, and anything that does not match goes to the
real backend. mav records the real traffic once, does not change the app, and
is hermetic by default: what was not recorded gets a 404, never the real
server. What mav does not offer is hand-written rules, or covering processes
other than the app (see above).

`mav evidence report` writes `.mav/runs/<run-id>/report.json` for project runs
and prints
`video=<path>` only when a valid video exists. It prints `video=missing` when
the run has no recording, and `video=invalid` with `video_issue=...` when the
file exists but is not acceptable evidence. When `network.har` exists, the
manifest includes request, response, status, and domain counts so the HTML
report can prove which network traffic happened inside the evidence window. A
report without an accepted video does not prove video evidence was captured.

The CLI owns the evidence data. The MAV skill owns the visual HTML report: it
reads the manifest, uses `skills/mav/templates/evidence-report.html` as a
reference, and writes a self-contained `.mav/runs/<run-id>/report.html`
tailored to the run. MAV does not open HTML automatically; inspect the reported
HTML file after the skill writes it.

## Logs

`mav open` and `mav run` capture a filtered unified log stream into `logs.txt`.
The predicate includes the configured MAV probe subsystem/category, `MAV_LOG`
messages, the app process when `process_name` is configured, and the app bundle
subsystem when `bundle_id` is configured.

Use `OSLog.Logger` probes to prove code execution:

```swift
import OSLog

private let mavLog = Logger(
    subsystem: "mav.com.example.app",
    category: "probe"
)

mavLog.notice("MAV_LOG key=SettingsReached")
```

Then read logs from the current run:

```bash
mav logs --key SettingsReached
mav logs --contains SettingsReached
mav --raw logs --key SettingsReached
```

Prefer `OSLog.Logger` for validation probes. `NSLog` from the configured app
process is also captured when `process_name` is set.

For trusted project-local shell assertions, opt in through `.mav/config.yaml`:

```yaml
allow_shell: true
```

`exec` steps are refused with `shell_not_allowed` (and `mav flow lint` reports
`exec_requires_allow_shell`) until this is set. Then use an `exec` step:

```yaml
- exec: { cmd: "grep -F 'MAV_LOG key=SettingsReached' $MAV_LOGS", contains: SettingsReached, timeout: 5s }
```

`exec` runs in the project root with `MAV_ROOT`, `MAV_RUN_ID`, `MAV_RUN_DIR`,
and `MAV_LOGS` set. This is an opt-in guard for trusted project checks, not a
security sandbox for untrusted commands.

Use `out` to bind trimmed stdout for later steps. The binding name must use
letters, numbers, `_`, or `-`, and cannot start with a number or `-`. JSON
stdout exposes nested fields; plain text stdout is available as the binding
itself:

```yaml
- exec:
    cmd: "node utils/get_test_user.js sellersXp"
    out: credentials
    timeout: 10s
- tap: { id: EmailField }
- type: "${exec.credentials.email}"
```

A plain `exec` step owns its whole process group and stops it when the step
ends, so `nohup ... &` inside one does not leave a helper running. For a
helper that has to stay up across later steps (a mock backend, a proxy, a log
tailer), start it with `background: true` and a `name`:

```yaml
- exec:
    cmd: "mitmdump -p 8080 --server-replay mocks/search.flows"
    background: true
    name: mock
    port: 8080          # wait until 127.0.0.1:8080 accepts a connection
    timeout: 20s        # how long to wait for it to be ready (default 30s)
- open: {}
- tap: { id: SearchField }
- exec.stop: mock     # optional; `exec.stop: { name: mock, timeout: 5s }`
```

MAV starts it in a process group of its own and owns its lifetime:

- `contains` waits until the helper's stdout or stderr contains the text, and
  `port` (a port on this Mac, or `host:port`) until it accepts a TCP
  connection. A helper that exits or is not ready within `timeout` fails the
  step (`exec_background_exited`, `exec_background_not_ready`) and is stopped.
  Without either, a command that fails as soon as it starts (a typo answering
  127) still fails the step.
- `exec.stop` sends SIGTERM to the helper's whole group, children included,
  and SIGKILL after `timeout` (default 5s). It fails with
  `exec_background_exited` if the helper had already died on its own, so end
  the flow with `exec.stop` when the helper dying mid-run should fail it.
- Whatever is still running when the run ends is stopped the same way,
  whether the flow passed, failed, or was interrupted with Ctrl-C/SIGTERM, and
  recorded in the run's `commands.jsonl`. If `mav` itself is killed with
  SIGKILL, a watchdog stops the helper's group (SIGTERM, then SIGKILL).
- `${exec.NAME.pid}`, `${exec.NAME.stdout}` and `${exec.NAME.stderr}` name
  the helper's process group id and its output files in the run directory.
- A helper that leaves its process group (`setsid`, a daemon that
  double-forks into a new session) escapes all of this; keep it in the
  foreground of its command or behind a wrapper that does.

## Simulators

```bash
mav sim list
mav sim select --device "iPhone 17 Pro Max" --ios 26 --locale es_ES --language es
mav sim select --udid <simulator-udid>
mav sim boot
mav sim appearance light
mav sim appearance dark
mav sim statusbar set --preset appstore
mav sim statusbar clear
mav sim language get
mav sim language set --language fr-FR
mav sim hinge open
mav sim heal
mav sim keychain clear
mav sim media add fixtures/photo.jpg fixtures/clip.mov
mav sim push --payload fixtures/push.json [--bundle com.example.app]
mav sim memory-warning
```

You can also pass simulator selection flags to `mav open`:

```bash
mav open --device "iPhone 17 Pro Max" --ios 26 --locale es_ES --language es
```

### App permissions

A flow that is not testing a permission prompt should never meet one. `open`
grants permissions after it installs the app (so a `clearState` reinstall
does not wipe them) and before it runs the fixture and launches the app:

```bash
mav open --clear-state --permissions notifications=allow,location=always,photos=allow
mav open --permissions all
```

```yaml
- open: { clearState: true, permissions: { notifications: allow, location: always, camera: allow } }
- open: { permissions: all }
```

| Service | Values | Driver |
|---|---|---|
| `notifications`, `camera` | `allow`, `unset` | idb (`idb approve` / `idb revoke`) |
| `location` | `always`, `inuse` (or `allow`), `deny`, `unset` | simctl privacy |
| `photos` | `allow`, `add`, `deny`, `unset` | simctl privacy |
| `contacts` | `allow`, `limited`, `deny`, `unset` | simctl privacy |
| `calendar`, `media-library`, `microphone`, `motion`, `reminders`, `siri` | `allow`, `deny`, `unset` | simctl privacy |

`deny` stores a refusal without a prompt, and `unset` brings back the prompt
for the next use. Notifications and camera take no `deny`: `idb revoke` brings
the prompt back instead of storing a refusal (measured on an iOS 26.4
simulator), and no other tool can deny them. `all` grants every simctl service, plus notifications and
camera through idb. `xcrun simctl privacy` has no notifications or camera
service, which is why those two need idb (`mav setup --install deps`
installs it). The whole set is routed before anything runs: a request that
needs idb when idb is missing fails with
`permissions_driver_missing service=notifications next="mav setup --install idb"`
before anything is installed, granted or launched. The ok line reports
`permissions=<canonical spec>` and `permissions_drivers=<service>:<driver>,...`.
This works on simulators only: on a physical device the result is
`permissions_unsupported_on_device`. `--permissions` cannot be combined with
`--no-relaunch`.

### Keychain, media, push and memory warnings

```yaml
- sim.keychain.clear: {}                                  # the keychain survives clearState
- sim.media.add: { files: [fixtures/photo.jpg] }          # photos, videos, vCard contacts
- sim.push: { payload: fixtures/push.json }               # bundle defaults to bundle_id
- sim.memoryWarning: {}
```

Paths are relative to the flow file. Each step goes through the router, and
its record names the driver that ran it:

| Step | Driver | Fallback |
|---|---|---|
| `sim.keychain.clear` | `xcrun simctl keychain reset` | `idb clear-keychain` |
| `sim.media.add` | `xcrun simctl addmedia` | `idb add-media` |
| `sim.push` | `xcrun simctl push` | `idb notification send` |
| `sim.memoryWarning` | `idb simulate-memory-warning` | — |

AXe 2 stays the driver for the tree, taps, typing and gestures. idb is only
routed the surfaces it alone covers. `mav doctor` reports the driver for each
of these surfaces (`sim_permissions_driver`, `sim_notification_permission_driver`,
`sim_camera_permission_driver`, `sim_keychain_driver`, `sim_media_driver`,
`sim_push_driver`, `sim_memory_warning_driver`), or `missing` together with
`sim_data_next`.

### Xcode 27: Device Hub

Xcode 27 replaced Simulator.app with Device Hub, which attaches its own input
daemon to every booted simulator. From then on the iOS 27 runtime drops the
input every driver uses: taps, swipes and button presses report success and
reach nothing. `mav sim boot` repairs it unasked, because nothing is running
yet. For a simulator booted some other way, a `--verify` that comes back
`unchanged` says `input=shadowed`, and the repair is:

```bash
mav sim heal          # restarts SpringBoard: relaunch the app afterwards
```

Relaunching Device Hub shadows the simulator again.

### iPhone Duo

Xcode 27.1's foldable simulator has two panels: a 466×678 cover, lit while
folded, and a 669×951 inner panel, lit once open, where SpringBoard turns
landscape. Fold it with mav:

```bash
mav sim hinge open    # 130°, Device Hub's book pose
mav sim hinge flat    # 180°
mav sim hinge closed  # 0°, the cover
mav sim hinge --angle 95 --duration 1.2
mav sim hinge         # read the angle; "unknown" for a while after a heal
```

The same in a flow:

```yaml
- sim.hinge: { pose: open }
- sim.hinge: { angle: "95" }
- sim.heal: {}
```

AXe 2.0.4 captures the active panel and uses current-orientation point
coordinates. MAV no longer sends open-foldable taps to idb or rotates AXe
coordinates a second time. `mav sim displays` reports screen IDs and UUIDs;
pass both `--screen-id` and `--screen-uuid` to pin compatible operations to the
observed active display. A changed or inactive display is refused.

Book, laptop and tent poses combine an angle with how the device is held in
space, and no CLI can turn the device in space yet; they are reachable only as
an angle.

### App Store screenshots

App Store listings are expected to show a clean status bar — 9:41, full battery,
full signal — and, increasingly, the same screen in both appearances. Both are
simulator-wide state, so they are set once per matrix cell and survive relaunches:

```bash
mav sim appearance dark
mav sim statusbar set --preset appstore
mav capture --name home-dark
mav sim statusbar clear
```

#### The status bar is drawn in the SIMULATOR's language, not the app's

`open: { language: fr }` is a launch argument: it reaches the app process and
nothing else. The status bar belongs to SpringBoard, and SpringBoard follows
the simulator's own language. **On iPhone this is invisible, because an iPhone
status bar shows no date. On iPad it shows the date**, so an English capture
taken on a Spanish-configured simulator reads `Viernes 18 de septiembre` — and
that shipped in published App Store screenshots for several versions of a real
app before anyone noticed.

Set the simulator's language once per matrix cell, next to the appearance:

```bash
mav sim language set --language en-US     # or --language en --locale en_US
mav sim statusbar set --preset appstore
mav capture --name home
```

Three things worth knowing:

- **The tag needs a region.** `--language fr` is accepted by simctl and then
  falls back to English without a word, measured on iOS 26.3. MAV refuses a
  bare subtag, unless `--locale` carries the region it can build the tag from
  (`--language de --locale de_DE` → `de-DE`), which is what screenshot
  pipelines already pass around.
- **It changes the simulator, not the run.** The setting outlives the capture,
  so on a shared or pooled simulator, set it back when the matrix is done.
- **It restarts SpringBoard** (~5s, measured on iPad Pro 13-inch M4 / iOS 26.3)
  and waits for it to come back. Setting the language it is already on does
  nothing at all, so a matrix pays this once per language.

It fixes more than the words: the same setting decides the 12h/24h clock, the
date order and the separators.

`--preset appstore` is the status bar Apple uses in its own marketing shots:
`--time 9:41 --data-network wifi --wifi-mode active --wifi-bars 3
--cellular-mode active --cellular-bars 4 --battery-state charged
--battery-level 100`. It is a starting point, not a lock: every field stays
individually settable and an explicit flag overrides the preset.

```bash
mav sim statusbar set --time 11:30 --battery-level 42 --battery-state discharging
mav sim statusbar set --operator-name Telefonica --cellular-mode notSupported
```

The override is additive, matching `simctl` itself: `--time` alone changes the
clock and leaves the rest as it was. Values are validated before the call, so an
out-of-range `--wifi-bars 9` comes back as `status_bar_value_invalid` naming the
allowed range instead of `simctl`'s usage dump.

Both are simulator-only. On a physical device they fail with
`appearance_unsupported_on_device` / `status_bar_unsupported_on_device`, and on a
macOS target with the `_unsupported_on_macos` variants. Those codes come out of
the CLI; inside a flow the step fails as `appearance_set_failed` /
`status_bar_set_failed`, the same way `location.set` does.

In a flow, the same two knobs make a localized screenshot matrix one file:

```yaml
name: app_store_shots
steps:
  - sim.statusbar.set: { preset: appstore }
  - sim.appearance: { appearance: light }
  - open: { clearState: true }
  - capture: { name: home-light }
  - sim.appearance: { appearance: dark }
  - capture: { name: home-dark }
  - sim.statusbar.clear: {}
```

`sim.statusbar.set` accepts `preset`, `time`, `dataNetwork`, `wifiMode`,
`wifiBars`, `cellularMode`, `cellularBars`, `operatorName`, `batteryState` and
`batteryLevel`. Quote `time` in YAML.

`sim.appearance` waits two seconds after the switch, long enough for the screen
to repaint: the capture path otherwise serves the pre-switch frame, and the dark
cell of the matrix comes out light. No `delay` step is needed before the capture.

The language is a launch argument, not a flow param, so a localized matrix is
one `mav run` per language against the same build. Pass `--skip-build` on every
run after the first and the artifact is built once instead of once per language:

```bash
mav open                             # builds
for locale in en_US de_DE es_ES; do
  # Name the device: `mav sim select` with no target selector re-picks one,
  # and a leftover booted simulator from another project can win it.
  mav sim select --device "iPhone 17 Pro Max" --ios 26 \
    --language "${locale%%_*}" --locale "$locale"
  mav run app_store_shots.yaml --skip-build
done
```

`mav flow lint` checks those values with the same parser the run uses, so a
matrix with `appearance: sepia`, `preset: marketing` or `wifiBars: 9` fails
before the first capture instead of halfway through it. A value the run resolves
for itself (`${params.theme}`) is left alone. `sim.statusbar.clear`
takes no fields; carrying any is a warning, because the step resets the whole
status bar rather than overriding what it was given.

### An unrecognised key in `.mav/config.yaml` is an error

A key mav does not know is rejected on load, at the top level and inside a
profile alike:

```
config_unknown_key key=simulator path=.mav/config.yaml known=allow_shell,app,app_target,... (next: fix or remove the key ...)
```

The alternative is what mav used to do: YAML decoding drops what it does not
recognise, so `simulator: {udid: ...}` instead of `simulator_udid: ...` loaded
clean, mav resolved the target as if nothing had been configured, and it
reported `ok`. A config file that is ignored in silence is worse than no
config file, because whoever wrote it believes it is in effect. The list of
valid keys travels in the error, so the fix is readable off the line.

The one key this removes from existing configs is the legacy `tools:`
section. Tool detection has been a run-time probe for several releases and
that section has had no effect since; delete it.

Every reason a load can fail reports its own code -- `config_unknown_key`,
`profile_unknown_key`, `profile_not_found`, `target_kind_invalid`,
`vm_unsupported_target` -- and `config_not_found` is reserved for a file
that genuinely is not there. They used to be flattened into
`config_not_found next="mav setup"`, which named the wrong problem and
pointed at a command that rewrites the file you were one key away from
fixing.

`mav doctor` is the one command that treats the two differently. No config
file at all is not a broken config -- running `mav doctor` before
`mav setup` is how you find out which tools you are missing -- so that
stays a clean `ok`. A file that exists and could not be understood gets the
full diagnosis under a `fail` line carrying the load error's code: with an
unloadable config every other field describes a project mav does not
actually know, and `ok` beside `launch_recipe=missing` is the contradiction
that let a misspelt key survive a release.

### Knowing which target you just used

Every command that acts on a simulator or device reports `udid` (and
`target_kind`) in its success output, not just `sim.select` / `sim.boot`:

```bash
$ mav open
ok cmd=open target=booted target_kind=simulator udid=E4C10E36-2C4E-4B2B-9C9C-1F4C6A9B7A11 session=worker run=7fd

$ mav open --udid E4C10E36-2C4E-4B2B-9C9C-1F4C6A9B7A11   # next agent/run: pin the same device
```

In hot-path usage -- an agent driving `mav` command-by-command
(`mav open`, `mav ui tap`, `mav logs`, ...) rather than only through `mav run
flow.yaml` -- this is how the next call knows which device to keep targeting
instead of guessing. With several agents on one machine, guessing wrong means
silently driving someone else's simulator: taps still succeed and assertions
still pass, so nothing looks wrong until the evidence doesn't match.

Most project configs no longer pin `simulator_udid`, so absent an explicit
target most commands actually target "whatever simulator is booted". The
reported `udid` is resolved for real in that case too, so it reflects the
concrete device a command acted on instead of staying blank.

Resolving "whatever's booted" costs about 0.75s -- that's inherent to asking
CoreSimulator, not to any particular way of asking it -- and mav starts a new
process per command, so paying it on every command in a hot-path navigation
would add tens of seconds per session. MAV resolves it once per run and
caches the result in `.mav/runs/<run-id>/booted-simulator.json` (see
[Project And Run State](#project-and-run-state)), trusted for a couple of
minutes -- generous for a normal navigation, bounded so a run resumed much
later doesn't keep reporting a simulator that's since been rebooted or
swapped outside mav. A 30-command navigation against an unpinned simulator
went from ~23s of resolution overhead to under a second with this cached.

### Routing to a specific simulator automatically

Hot-path usage is dozens of standalone commands (`mav tap`, `mav swipe`,
`mav screenshot`, ...), not one wrapped invocation, so there is no single
place to prefix a pool-manager command by hand -- and an agent driving mav
command-by-command has no way to know it should. When several simulators are
booted at once (several agents, several worktrees, on one machine), set
`target_command` in `.mav/config.yaml` to a command that prints the UDID to
target on stdout:

```yaml
target_command: simpool lease --device "iPhone 17 Pro" --os 26.3
```

The command answers one question -- "which simulator?" -- and the repo
answers it once, in a file that travels with the repo, instead of every
caller having to know. Nobody types the command themselves; mav runs it.

`target_command` is generic: mav never imports or knows about simpool or any
other pool manager. It is exactly one possible value for a field that just
runs a shell command and reads a UDID off stdout -- a project-local script, a
different pool tool, `echo` with a hard-coded UDID for a one-off. It runs
from the project root (like launch commands) with `MAV_ROOT` exported, so a
repo-relative script works.

The contract is deliberately small, so anything can satisfy it:

- stdout is a UDID, and nothing else
- exit 0 means the UDID is good; anything else fails the command
- it must return within `target_command_timeout` (3 minutes by default),
  which is sized for a cold `simpool lease` -- one that has to create and
  boot a simulator and wait out `simctl bootstatus`. A command that holds a
  lock for the whole session is still the wrong shape here (`simpool lease`
  returns and leaves a TTL behind for exactly this reason, where `simpool
  with` would hold)

Precedence, most to least specific:

1. An explicit `--target` on `mav run` (and the `MAV_TARGET_KIND` /
   `MAV_TARGET_UDID` / `MAV_TARGET_NAME` / `MAV_TARGET_RUNTIME` env vars it
   sets on matrix children). `--target` belongs to `mav run` and nothing
   else reads it: every other command refuses it with
   `code=flag_unsupported` rather than accepting it and ignoring it, which
   is what `mav ui tree --target ...` did through v0.19.2.
2. `MAV_TARGET_KIND` / `MAV_TARGET_UDID` set directly in the environment.
   Either one is enough on its own: `MAV_TARGET_UDID` with no
   `MAV_TARGET_KIND` beside it pins the simulator just the same, and the
   `ok` line says `target_source=env`. Through v0.19.2 it did nothing at
   all. `MAV_TARGET_NAME` and `MAV_TARGET_RUNTIME` narrow a target but do
   not select one — nothing in mav resolves either to a UDID — so on their
   own they leave the choice to cases 3 to 5.
3. `simulator_udid` pinned in `.mav/config.yaml` (`mav sim select`).
4. `target_command`.
5. The booted simulator -- **only when exactly one is booted** that no
   other run holds. Reached only when no `target_command` is configured, or
   when one is configured with `target_command_required: false` and it
   failed -- never as a silent substitute for a `target_command` that was
   supposed to answer.

While a run holds its simulator, cases 4 and 5 are not asked again: every
command of that run (`mav ui tree` included) targets the simulator the run
claimed, so a `target_command` cache that expires mid-run cannot move the run
to another simulator.

`target_command` only fires where case 5 used to apply -- the case that used
to mean "guess the booted simulator" -- so it never overrides an explicit
flag, env var, or pinned selection.

#### Several booted and nothing selected is refused

Case 5 with more than one simulator booted is not a choice mav can make. It
used to make one anyway: it returned the first entry of a `range` over
simctl's runtime map, which Go randomises, and reported `ok`. Measured on
2026-09-19 with three simulators booted, ten consecutive resolutions in one
project picked two different devices -- one of them a slot another agent had
leased. The only trace was the `udid=` field, and a caller who does not
compare identifiers by hand sees a clean `ok` either way.

So mav refuses instead:

```
fail code=ambiguous_booted_simulator booted="AAAA-1111 (iPhone 17 Pro), BBBB-2222 (iPhone Duo)" booted_count=2 fallback=none remediation="Pick one: `mav sim select <udid>`, ..."
```

"Booted" is all mav knows about any of them, so there is no criterion here
that would pick correctly. Saying which one to use costs one command; a
measurement taken on the wrong device costs however long it takes somebody to
notice. One booted simulator is still an unambiguous answer and still works
with no configuration at all. `mav doctor`, whose job is to diagnose rather
than dispatch, reports the ambiguity in `target_command_warn` instead of
failing.

#### A simulator another run holds is never taken

A run claims its simulator in `/tmp/mav/sim-locks/<udid>.json` (under
`$TMPDIR`) the moment it is resolved: `mav run` before its first step, `mav
open` before it boots the simulator or runs the launch recipe. The claim is
taken under a file lock, so two runs racing for one free simulator cannot both
get it, and it is released by the run that took it when the run stops, fails,
or its lease expires, whichever way the simulator was chosen.

- A simulator another project's live run holds is refused with
  `code=sim_locked` (pass `--force` only when that run is yours).
- The booted fallback skips simulators any other live run holds. When every
  booted simulator is held, it refuses rather than dispatching to simctl's
  `booted`:

```
fail code=booted_simulator_held held="AAAA-1111 (iPhone 17 Pro, run=1a2b3c4d project=other-app)" fallback=none remediation="Boot or create a simulator of your own and name it: ..."
```

Before this, `mav open` wrote the lock only after the launch recipe had built
and relaunched the app, and `mav stop` released only a simulator pinned in
`.mav/config.yaml`. A run from one project could take the simulator another
project's run was building for, relaunch its own app on it, and leave it
locked after it ended.

#### Every `ok` line says where the target came from

Reading which simulator mav used off a UDID means comparing identifiers by
hand, which is the step everybody skips. Every success line now also carries
`target_source=`, one of:

| `target_source` | Means |
|---|---|
| `env` | `MAV_TARGET_UDID` -- a `mav run --matrix` child, or a `simpool with`/`acquire` wrapper |
| `config` | `simulator_udid` / `device_udid` in `.mav/config.yaml` |
| `target_command` | the UDID a pool manager printed |
| `booted` | **mav chose this one itself**: nothing named a target and exactly one simulator was booted |
| `localhost` | a macOS target; the machine is this one |

`target_source=booted` is the one to notice in a script: it is the only value
that means nobody said which simulator this was.

It is cached per run the same way the booted-simulator fallback already is
(`.mav/runs/<run-id>/target-command.json`, same couple-of-minutes TTL): a hot
navigation of dozens of commands runs it once, not once per command, and a
new `mav` process per command still finds the cached result on disk.

### Keeping a pool manager's slot alive during `mav run`

That per-run cache is exactly right for a hot navigation of short commands,
but it is the wrong shape for `mav run`: a single step -- an `open` that
builds the app, or an `exec` step wrapping a build -- can run for minutes
without mav dispatching any other command, so nothing would touch
`target_command` again in that whole window. A pool manager on the other end
that reserves its slot by wall-clock TTL (`simpool lease` is exactly this)
has no way to know the run is still alive during that silence, and reclaims
the slot out from under it -- precisely the collision `target_command` exists
to prevent.

`mav run` covers that gap itself: for as long as it runs, it reinvokes
`target_command` roughly once a minute as a pure liveness signal, comfortably
inside any TTL a pool manager plausibly uses. It never changes which UDID the
run actually dispatches against -- that was already fixed for the run's
whole lifetime by the resolution `bindFlowTarget` captured before the first
step -- it only pings the same command so a sticky-renewal pool manager keeps
the same slot alive. A pool manager with no such TTL at all (or one driven
through `simpool with` instead, which holds a real flock for the run's whole
lifetime and needs no pinging) is unaffected either way -- a repeated ping is
inert for anything that isn't actually watching a clock.

If a ping ever resolves to a UDID different from the one the run started
with, that means something else has already taken the slot. `mav run` does
not switch simulators mid-run to chase it -- that would relocate the
collision, not prevent it -- it keeps dispatching against the original UDID
and appends an actionable warning to the run's own `logs.txt` instead. The
same is true if a ping starts failing partway through: logged, never fatal,
the same "warn and keep going" shape the single-command path uses under
`target_command_required: false`. The keepalive is a liveness ping, not a
resolution, so it stays non-fatal even when `target_command` is required --
the run's target was already resolved and fixed before the first step.

### When `target_command` fails

Setting `target_command` is a declaration of how the target is chosen, so
mav does not choose differently behind your back. If the command exits
non-zero, prints nothing, or exceeds its timeout, the mav command **fails**
and no fallback is taken:

```bash
$ mav ui tap --id save
fail code=target_command_timeout detail="no UDID after 3m0s" fallback=none remediation="Raise target_command_timeout in .mav/config.yaml, or set target_command_required: false to allow the booted-simulator fallback" target_command="simpool lease --device \"iPhone 17 Pro\" --os 26.3" target_command_timeout=3m0s title="Configured target_command timed out; no fallback"
```

Three codes, because the next step differs: `target_command_failed` (the
command exited non-zero -- the pool said no), `target_command_timeout` (it
may still be working; raise the timeout) and `target_command_empty` (it
exited 0 without printing a UDID -- the command breaks the contract). All
three carry `fallback=none`, the process exits non-zero, and no simulator is
resolved at all.

This matters most where nobody is reading stdout. A screenshot script that
pipes `mav run` to `/dev/null` used to get exit 0 and images captured from
whichever simulator happened to be booted; now it gets a non-zero exit, and
the run directory keeps a `commands.jsonl` entry, a failed `run.json` and a
report to look at afterwards.

Two commands are deliberately exempt. `mav doctor` reports the failure as a
`target_command_warn` field and still produces its diagnosis -- it is the
command you run *because* the target is broken. `mav sim select` does not
resolve `target_command` at all, because pinning `simulator_udid` (case 3
above, which beats `target_command`) is the documented escape from a broken
pool manager, and failing it would close the only exit. See also
[If `simulator_udid` is also pinned](#if-simulator_udid-is-also-pinned)
below: a pin is a warning, never a failure.

Two knobs control this:

```yaml
target_command: simpool lease --device "iPhone 17 Pro" --os 26.3
target_command_timeout: 3m      # Go duration; default 3m
target_command_required: true   # default when target_command is set
```

- `target_command_timeout` bounds a single invocation. The default is three
  minutes: past the roughly two a cold `simpool lease` costs, and equal to
  (not under) simpool's own default lease TTL of 3m0s -- a lease that burns
  the whole timeout can therefore come back with its TTL already spent,
  since the keepalive that renews it only starts after resolution returns.
  Lower it if your pool manager's TTL is shorter. A malformed value is an
  error
  (`target_command_timeout_invalid`), not a silent fall back to the default.
- `target_command_required: false` is the explicit opt-out, and restores the
  previous behaviour: a failure falls back to the booted simulator (case 5 above)
  and reports `target_command_warn=<reason and next step>` on the command's
  success output.

```bash
# with target_command_required: false
$ mav ui tap --id save
ok cmd=ui.tap driver=axe target_kind=simulator udid=... target_command_warn="target_command_failed: simpool: no free slot (next: fix or remove target_command in .mav/config.yaml; falling back to the booted simulator)"
```

Failures are cached for the run's TTL only in that opt-out mode, where the
run keeps going and would otherwise pay the timeout again on every command
that follows. A required failure is never cached: the command already
exited, so there is no sequence left to protect, and caching it would make
the next run inside the TTL fail on evidence it never re-tested.

### If `simulator_udid` is also pinned

A pin still wins over `target_command` (case 3 beats case 4 above) -- that
part of the precedence doesn't change. But a repo that pins `simulator_udid`
(via `mav sim select`, or carried over from before `target_command` existed)
and *also* sets `target_command` would otherwise have dead configuration: the
field does nothing and nothing says so. mav surfaces that conflict instead of
staying silent about it, through the same `target_command_warn` field, on
every affected command:

```bash
$ mav ui tap --id save
ok cmd=ui.tap driver=axe target_kind=simulator udid=7D0487E4-DD78-4E43-80EB-EDBFDB1C875B target_command_warn="target_command_ignored: simulator_udid=7D0487E4-DD78-4E43-80EB-EDBFDB1C875B is pinned in .mav/config.yaml and wins over target_command (next: remove simulator_udid to let target_command route automatically, or remove target_command if the pin is intentional)"
```

This never fails or blocks the command -- an ambiguous config is still a
working config, just a warned one. If you want `target_command` to actually
route the simulator, remove `simulator_udid` from `.mav/config.yaml`.

## Physical Devices

```bash
mav device list
mav device select --udid <device-udid>
mav device select --name "Test iPhone"
mav device doctor
mav open
mav ui tree
mav capture
mav evidence start
# Perform the actions to record.
mav evidence stop
```

Selection persists `target_kind: device` and the hardware UDID in
`.mav/config.yaml`. Ambiguous device names are refused. Xcode must know the
trusted, paired device, with Developer Mode enabled and the required developer
services available; `mav device discover` and `mav device doctor` explain
readiness problems.

AXe 2 uses its own CoreDevice/RSD transport for UI and capture. MAV uses
`xcrun devicectl` for install, launch, app listing, openURL and termination.
On a physical device, `mav openURL 'demo://settings?tab=one'` passes the URL
unchanged to the configured `bundle_id` through `--payload-url`, using the
selected device. Quote URLs containing shell metacharacters such as `&`.
No idb installation or companion is needed for that loop. If idb is installed,
its existing log and crash capabilities remain available; lack of that optional
tool does not block launch or UI input.

Build a device-signed app with your existing launch recipe. Canonical simctl
install/launch recipes are interpreted through the physical lifecycle driver,
including environment variables and app arguments. Older canonical idb recipes
are also migrated to that driver. Custom shell commands retain their explicit
semantics.

## Launch Recipes

MAV does not own the build system. Configure project commands in
`.mav/config.yaml`:

```yaml
app:
  bundle_id: com.example.app
  process_name: Example

launch:
  mode: custom
  commands:
    build: ./scripts/mav-build.sh
    app_path: ./scripts/mav-app-path.sh
    install: xcrun simctl install "$MAV_UDID" "$MAV_APP_PATH"
    launch: xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"
```

Each command runs from `MAV_ROOT` with stable environment variables:
`MAV_ROOT`, `MAV_RUN_DIR`, `MAV_TARGET_KIND`, `MAV_IS_DEVICE`, `MAV_UDID`,
`MAV_BUNDLE_ID`, `MAV_APP_PATH`, `MAV_DEVICE_NAME`, `MAV_RUNTIME`, and
`MAV_PLATFORM`. `app_path` must print one `.app` path. If the app is already
installed, configure only `launch`.

Arguments written after `"$MAV_BUNDLE_ID"` in a `simctl launch` or `idb launch`
line are the app's own arguments and reach it (`-AppleLanguages "(en)"`, a
debug switch the app reads from `ProcessInfo.arguments`). The trail records
`args=<count>`. An argument that needs a shell (`;`, `|`, `$(...)`) fails with
`launch_args_need_shell`: put that logic in a script the launch step calls.

A Bazel `.app` under `bazel-out/` is read-only, and simctl refuses it with a
permission error (`NSPOSIXErrorDomain, code=13`). mav installs it from a
writable copy in the run directory and deletes the copy once the install
succeeds.

#### Giving the app its own environment

A `launch` command can carry `NAME=value` assignments in front of it, the way a
shell would, and they reach **the app**:

```yaml
    launch: BOXY_FORCE_PAID=1 xcrun simctl launch "$MAV_UDID" "$MAV_BUNDLE_ID"
```

MAV translates them per target — `SIMCTL_CHILD_*` on a simulator, `IDB_*` on a
physical device, the process environment on macOS — which is the translation you
would otherwise do by hand. Values may refer to the `MAV_*` variables above
(`OUT=$MAV_RUN_DIR/out`). The run's commands trail records the names that were
passed (`launch.launch driver=simctl env=BOXY_FORCE_PAID`) and never the values,
because evidence gets pasted around and a recipe can carry a token — on the
shell path the prefix is written as `NAME=<redacted>` for the same reason.

Values follow the shell's own rules: single-quoted means literal, and a value
using command substitution (`$(...)`, backticks) is refused rather than shipped
as its own text, since the driver path has no shell to run it in. A launch line
that parses as nothing but assignments — one missing quote does it — fails with
`launch_command_only_env` instead of launching the bundle as if the command had
run. On a physical device a name idb reads for itself (`UDID`, `COMPANION`,
`COMPANION_TLS`) is refused instead of retargeting idb; the comparison is exact,
so a lowercase `udid`, which idb never reads, goes through.

The translation only happens when the launch line is recognized as one MAV can
route to a driver: the canonical `xcrun simctl launch "$MAV_UDID"
"$MAV_BUNDLE_ID"` / `idb launch ... "$MAV_BUNDLE_ID"` form, or an empty launch
command with `bundle_id` set. Any other launch line — a hardcoded bundle id, a
wrapper script — runs verbatim in a shell instead, where the prefix sets the
variable on the launch tool, not on the app (`SIMCTL_CHILD_*` is still yours to
write by hand there). MAV warns (`launch_env_not_translated`) when it can tell
the drop is certain; a wrapper script is not warned about, since it can and
often does re-export the variables itself.

A prefix on `install` is left to the shell verbatim: those variables are for the
install tool, not for the app.

#### Per-step arguments and environment in a flow

The recipe's arguments and environment are fixed for the whole run. A flow
`open` step can add its own, which is how a value produced by an earlier step --
a session token from an API call, say -- reaches the app on launch:

```yaml
steps:
  - exec: { cmd: "./get-token.sh", out: session }
  - open:
      clearState: true
      args: ["-skipOnboarding", "-authToken", "${exec.session.token}"]
      env: { API_BASE_URL: "http://localhost:8080" }
```

- `args` is a list, one entry per argument the app receives. There is no shell
  and no word splitting: `"-name", "Ana María"` is two arguments, the second
  with a space in it. They go **after** the recipe's own arguments.
- `env` is a map of variables for the app, delivered the same way as the
  recipe's `NAME=value` prefix (`SIMCTL_CHILD_*` on a simulator, and so on). For
  a name both set, the step wins.
- Values are literal once the flow's own bindings are resolved: `${exec.x.y}`,
  `${params.x}` and `${env.x}` work, and `$HOME`, `$(...)` and backticks are
  passed as written. A name must be a valid shell name (letters, digits,
  underscore, not starting with a digit). YAML numbers and booleans are
  accepted and delivered as text.
- They apply to that one `open` step: the next `open` launches without them.
  Only `open` takes `args` and `env`; any other step that does is refused when
  the flow is loaded (`step_field_unsupported`).
- The run's commands trail records the variable names and how many arguments
  were passed (`env=API_BASE_URL args=3`), never the values.
- They need MAV to launch through its driver: the canonical launch line or an
  empty launch command, as above. If `launch.commands.launch` is a wrapper
  script that runs in a shell, the step fails with
  `open_launch_extras_unsupported` rather than starting the app without them.

`mav open --clear-state` runs `xcrun simctl uninstall "$MAV_UDID"
"$MAV_BUNDLE_ID" || true` before the launch recipe. When the configured install
step fails with a permission error for a `bazel-out` `.app`, MAV retries with a
writable copy at `/tmp/mav/<run-id>/app.tmp/<App>.app`.

### Reusing a build across runs

The `build` step is the expensive one -- a cold Bazel or Xcode build is minutes,
sometimes tens of minutes -- and it is also the one that produces nothing new
when the checkout has not changed. `--skip-build` drops it and keeps the rest:

```bash
mav open                                # builds once
for locale in en_US de_DE es_ES; do
  # Name the device: `mav sim select` with no target selector re-picks one,
  # and installing on a different simulator each cell defeats the reuse.
  mav sim select --device "iPhone 17 Pro Max" --ios 26 \
    --language "${locale%%_*}" --locale "$locale"
  mav run shots.yaml --skip-build       # reuses the same artifact
done
```

It is applied to the recipe's `build` step, not to one build system, so it works
for every launch mode -- with the caveat that `mode: already_installed` has no
`build` and no `app_path` to begin with, so there it is a no-op rather than a
saving.

- On `mav open`, it covers that one launch.
- On `mav run`, it covers every `open` step the flow dispatches, including
  `open` steps that do not mention it. There is nothing to edit per invocation.
- In a flow, `open: { skipBuild: true }` marks a single step, for a flow that
  builds in its first `open` and reuses in the later ones.
- `mav run --target ... --target ...` already worked this way: the matrix builds
  once up front and each target's child run carries `--skip-build`.

`--skip-build` is rejected together with `--no-relaunch`, which skips the whole
recipe and so has no build to skip.

If nothing was ever built, `app_path` has nothing to resolve. `mav open` reports
that as its own failure rather than passing your build system's error through:

```text
fail code=build_skipped_app_missing logs=.mav/runs/439a2e85/logs.txt next="rerun without --skip-build" run=439a2e85 stderr="build was skipped (--skip-build) and no built app was found: app_path printed /repo/build/App.app, which does not exist" step=app_path
```

The same code comes back when `app_path` prints a path that is not on disk,
which is what a stale recipe looks like when the build never ran.

Inside a flow the step fails as `open_failed`, the way every command wrapped
into a flow step does, and carries that whole line in `detail`:

```text
fail code=open_failed action=open detail="fail code=build_skipped_app_missing ... next=\"rerun without --skip-build\" ..." step=1
```

Either way the run's `commands.jsonl` gets a `launch.skip_build_check` entry
naming the path MAV looked for.

## Cleanup

`mav open` uses a 15-minute inactivity lease. Every command renews it, including
heartbeats while a long command is running. When the lease expires, MAV stops
the worker, Baguette, logs and LLDB, resets non-preserved time control, and
releases the simulator lock automatically.

Use `mav stop` only when immediate cleanup is useful:

```bash
mav stop
```

`mav run` stops run-owned streams deterministically without waiting for the
lease. Each `mav run flow.yaml` always creates its own run and never reads or
kills whatever `.mav/current-run` currently names -- two concurrent `mav run`
invocations against the same repo never adopt or tear down each other's run.
It still writes `.mav/current-run` for manual follow-up commands (`mav logs`,
`mav stop`, `mav evidence report` without `--run`), but only when the pointer
doesn't already name a run that's still alive, so it never steals it from a
different agent's live session. A standalone `mav open` (outside a flow) keeps
the older behavior: it reads `.mav/current-run`, stops whatever it names, and
overwrites it with the newly opened run.

`mav run flow.yaml --run RUN_ID` continues an existing run instead of creating
a new one -- e.g. a second flow appending evidence to a run a caller already
opened. `RUN_ID` must name a run that already exists on disk (under
`.mav/runs/<id>` or the temp fallback); an unknown or typo'd id fails with
`run_not_found` rather than silently running against a directory nothing else
will ever read.

## Troubleshooting

`fail code=config_not_found`

Run:

```bash
mav setup
```

`fail code=ui_tap_failed` after a screen transition

The target element is not in the current AX tree. Inspect what mav sees:

```bash
mav open
mav ui tree --include-system
```

Then refine the selector based on what shows up. Prefer accessibility ids over
text.

`fail code=elementNotFound ... web_controls=N` or `web_content=unreadable`

The element is on a web page or a sign-in sheet, which the tree cannot see.
See [Web content and sign-in sheets](#web-content-and-sign-in-sheets): list
the page's controls with `mav ui web` and tap one by its label, or upgrade AXe
to 2.1.0 or newer.

`fail code=ui_tree_empty`

The simulator accessibility service did not recover after MAV retried. Re-run
`mav open` or select another simulator with `mav sim select`.

`fail code=ax_tree_stuck_empty`

The accessibility tree is empty although a screenshot (or baguette's system tree)
shows content. After an XCUITest run the simulator stops exposing accessibility
for newly launched apps; no recovery short of a reboot is known. Run the
`xcrun simctl shutdown <udid> && xcrun simctl boot <udid>` pair from `next=`
(only on a simulator you own), then `mav open` again. Screenshots and
coordinate taps keep working in the meantime.

`cua: no on-screen window for pid <n>`

The app's UI lives in an accessory window — a floating panel, a HUD, a popover, a
SwiftUI onboarding — which cua-driver's `list_windows` cannot see. It does not mean
the app is not open. Retry the interaction with `--prefer-driver axcli`, which
targets by `--app` and needs no window id.

`CoreSimulator` or `idb` permission failures

MAV needs direct simulator/device access for launch, accessibility, coordinate
taps, screenshots, video, and multitouch. If output says to rerun outside the
sandbox, do that instead of retrying the same command in the sandbox.

`mav logs --key ...` returns no matches

Make sure the app logs with `OSLog.Logger` using the configured MAV subsystem
and category, and make sure the behavior happened after MAV started the run.

# MAV v0.6: fast agent loops

`mav open` starts a transparent per-run worker over a private Unix socket and
falls back to `session=direct` if it cannot start. Actions can wait and observe
in one invocation:

```sh
mav ui tap --id createCategoryButton \
  --wait-id categoriesView --wait-timeout 5s --observe delta
```

Flow YAML supports strict typed selectors, parameters, extraction, retries,
boolean conditions, count assertions and tree deltas. Unknown fields fail
linting.

```yaml
params:
  category: { required: true }
steps:
  - tap:
      where: { id: createCategoryButton, role: button, enabled: true }
      after:
        wait:
          any: [{ id: categoriesView }, { textContains: Error }]
          timeout: 5s
        observe: delta
```

### Containment: `parentOf` and `inside`

Two selector fields relate an element to the tree around it, and each is the
other seen from the opposite side:

- `parentOf: <selector>` matches an element that **contains** a descendant
  matching the nested selector.
- `inside: <selector>` matches an element that **has an ancestor** (parent,
  grandparent, ...) matching the nested selector.

Both are strict: an element is never inside itself. Like every other field they
combine with AND, so `inside` narrows a selector to one container, which is how
you say "this text, but only within that field":

```yaml
steps:
  # The search field no longer holds the keyword.
  - assert:
      not:
        textRegex: "^iphone.*"
        inside: { id: SearchBar.input }

  # The same label exists in the toolbar and in the sheet: tap the sheet's.
  - tap:
      where:
        text: Done
        inside: { id: filtersSheet }
```

The nested selector is a full selector and is evaluated against the whole
tree, so it can carry its own predicates, including another `inside`:
`inside: { role: cell, inside: { id: resultsList } }`. It has to say something
(`inside: {}` is `selector_inside_missing`), and `index` and `find` are refused
inside it (`selector_inside_index_unsupported`,
`selector_inside_find_unsupported`) because it only asks whether an ancestor
exists. On the command line, pass the selector as JSON:
`mav ui tap --where-json '{"text":"Done","inside":{"id":"filtersSheet"}}'`.

Use repeated `--target` plus `--jobs` for isolated concurrent runs. Install and
verify optional runtime dependencies with
`mav setup --install simtime lldb-dap`; this checks both
`libsimtime.dylib` and the `lldb-dap` bundled with the selected Xcode.
Simulator time control is enabled by `mav open --time-control`. Simulator
debug builds with dSYM support `mav debug
attach|wait|state|break|eval|pause|step|detach`.

Legacy swipe/drag fields `startX/startY/endX/endY` remain accepted. New flows
should use `from: {x, y}` and `to: {x, y}`.

## Development

```bash
make test
make build
make check
```

`make check` runs `gofmt`, tests, and a local build.

## Contributing

Issues and pull requests are welcome. Keep changes deterministic and preserve
compact output: commands should report the minimum information an agent needs to
continue, parse, or present evidence.

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

MIT. See [LICENSE](LICENSE).
