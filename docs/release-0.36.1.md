# MAV 0.36.1

Fixes for `network.mock` found while testing record/replay against a real iOS app.

- `network.mock` ignores DNS lookups in its hermeticity check (#182). In local
  mode mitmproxy forwards DNS lookups over port 53, which previously triggered
  `server_connected` and failed replays with `network_mock_not_hermetic`. Real
  HTTP/TLS connections still fail replay.
- `network.mock` drops cancelled requests (`status: 0`) when saving a recording
  and ignores any `status: 0` entries in existing HAR files during replay so
  `unmatched` applies instead of serving status `0` (#183).

The [changelog](https://github.com/bitomule/mav/blob/v0.36.1/CHANGELOG.md) has
the full details.
