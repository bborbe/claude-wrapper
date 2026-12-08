# Stop-path leaf fixtures

Golden fixtures for the Go ports of claude-supervisor's stop-path leaf modules:
`resolve-task-file.py`, `defer-date.py`, `flag_provenance.py`, `standdown-order.py`.

**The oracle is the Python, captured before any deletion.** The Go tests are asserted
against these files; they are never regenerated from the Go's own output, which would
make the comparison self-referential.

## Provenance

| | |
|---|---|
| Source repo | `bborbe/claude-supervisor` |
| Source revision | `77a383fe93779b1a10c8083fc6ff4bbc08906fbd` (`release v0.409.3`) |
| Captured | 2026-12-08 |
| Timezone | `Europe/Berlin` — `defer-date.py` resolves date-only values to *local* midnight, so the fixtures are only reproducible under this `TZ` |
| Fixed `now` | `2026-12-15T12:00:00` (local) for `defer_state` |

## Regenerating

Against a checkout of claude-supervisor at the revision above:

```bash
TZ=Europe/Berlin python3 -I testdata/leafport/capture.py <checkout>/scripts testdata/leafport
```

`capture.py` is the fixture generator, not a build or test dependency: `make test`
never runs it, and it is not shipped. Keep it so a later reader can see exactly which
inputs produced each expectation, and re-capture deliberately — never to make a
failing Go test pass.

## What each file pins

- `defer_date.json` — `parse_defer_date` (parsed instant or refusal reason),
  `defer_state` (`deferred` / `due` / `none` / `invalid`), `display`, and `as_now`
  for a date, a datetime, a tuple and a string.
- `flag_provenance.json` — `scalar`, `flag_set`, `flag_admits`, `flag_refusal`,
  `is_approved` and `approval_instant`, each across the `task` and `goal` kinds and
  the provenance cases (operator, legacy, agent, absent, quoted scalar, inline
  comment, `approved_at`).
- `standdown_order.json` — `parse_instant`, and `is_stopped` across the ordering
  cases: a newer re-flag opens the row, a newer stop keeps it shut, a tie opens it,
  and an agent-set or unreadable flag keeps the presence-only skip.
- `resolve_task_file.json` — `resolve` over a two-vault fixture tree: exact match,
  case-insensitive match, task-beats-goal, ambiguity, and the truncation tier.
