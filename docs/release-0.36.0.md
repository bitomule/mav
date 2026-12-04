# MAV 0.36.0

This release closes most of the gaps found while porting Maestro flows to mav.
Nothing is removed that a flow uses: `preferred_ui_driver` was never read, and a
config that still has it loads.

## Run without a backend

Record the app's traffic once, then replay it with no network:

```yaml
- network.mock: { record: mocks/search.har }   # against the real backend
- network.mock: { replay: mocks/search.har }   # no backend at all
```

A replay that reaches a server fails with `network_mock_not_hermetic`. The same
lifecycle is open to any helper: `exec: { background: true, name: mock, port: 8080 }`
keeps a process up until the run ends.

## Suites

`mav run flows/ --include-tags smoke --junit report.xml` runs a folder of flows
by tag and writes a JUnit report, even when the suite fails.

## Flows

- `open` takes its own `args`, `env` and `permissions`, so the app never shows
  the permission prompts.
- `repeat: { times: N }`, and `when` with `equals` / `notEquals` on a bound value.
- `inside:` selects an element by an ancestor.
- `type` can pause between characters (`delayPerChar`).
- `wait` and `assert` take `textContains` and its siblings directly; `press: enter`
  and `erase: { characters: N }` work as in Maestro.
- New simulator steps: `sim.keychain.clear`, `sim.media.add`, `sim.push`,
  `sim.memoryWarning`.

## Reliability

- Waits read a fresh tree on every poll. Before, a wait inside `mav run` could
  time out on a screen that had already changed.
- A run claims its simulator, so a run of another project cannot take it.
- An empty tree after an XCUITest session fails with `ax_tree_stuck_empty` and
  the reboot command, not with a bare timeout.
- With AXe 2.1.0 or later, a `--text` tap reaches web pages and sign-in sheets.
- `mav setup --install deps` installs AXe 2, baguette and idb, and checks each
  against mav's version floor.

The [changelog](https://github.com/bitomule/mav/blob/v0.36.0/CHANGELOG.md) has
the details of every change.
