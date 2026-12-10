# MAV 0.37.0

`network.mock` gains a snapshot-test workflow and host filtering.

- Snapshot-test mode: declare a mock once with `file:` and `record: false`
  (default, replays), `true` or `missing` (records only when the HAR does not
  exist yet). Replay options such as `strict`, `matchBody` and `ignoreParams`
  stay in place and are ignored while recording. The legacy `record: FILE` /
  `replay: FILE` forms keep working.
- `mav run <flow-or-dir> --record-mocks[=all|missing|none]` (or
  `MAV_RECORD_MOCKS`) overrides every `network.mock` step in a flow or suite
  without editing YAML.
- Host filtering: `hosts` and `ignoreHosts` (and `mav network mock --hosts /
  --ignore-hosts`) take case-insensitive wildcard patterns such as
  `*.example.com`. When recording, ignored hosts still reach the backend but are
  left out of the HAR. When replaying, they are answered locally with
  `unmatched` without touching the network, reported as `mock_ignored`, and do
  not count as unmatched, so `strict: true` stays green despite third-party SDK
  traffic.

The [changelog](https://github.com/bitomule/mav/blob/v0.37.0/CHANGELOG.md) has
the full details.
