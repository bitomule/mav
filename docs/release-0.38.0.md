# MAV 0.38.0

Actions and conditions fall back to system UI on a simulator.

- `mav ui tap --text/--id`, `mav ui wait` and the flow `tap`, `wait`/`assert`,
  `when: visible` and `whileNotVisible` now look in the system tree (baguette,
  the source of `mav ui tree --include-system`) when the app tree and web
  content have no match. A system alert such as ASWebAuthenticationSession's
  "Wants to Use … to Sign In" sheet or the first-keyboard tip no longer fails
  with `tap_failed` or times out.
- Order is app, then web, then system. In the system tree an exact label beats
  other text and a button beats static text; the element is tapped at its
  centre.
- Ok lines and flow step records say `source=system`, and web fallbacks now say
  `source=web`.
- `mav ui tree` stays app-only by default. Physical devices are unchanged.

The [changelog](https://github.com/bitomule/mav/blob/v0.38.0/CHANGELOG.md) has
the full details.
