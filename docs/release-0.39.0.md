# MAV 0.39.0

`network.mock.assert` checks a request in the mock log.

- A flow can assert that the app made a request (`served: true`, waits up to
  `timeout`, default 5s) or did not make one (`served: false`) without an `exec`
  step or `allow_shell`.
- `url` matches an equal path, the same scheme and host for a full URL, and each
  query parameter it names; `urlRegex` and `method` also work.
- Failures are `network_mock_assert_failed` (with what was seen) and
  `network_mock_assert_without_mock`. Lint checks the step.

The [changelog](https://github.com/bitomule/mav/blob/v0.39.0/CHANGELOG.md) has
the full details.
