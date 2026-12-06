# The open endpoint

`POST /api/1.0/open` and the MCP tool `open_rows` open a task, goal or topic the way its role
requires, and return one verdict per row. The flagged reopen tick routes its rows through the
same decision (spec `open-tick-reroute`). This page is the contract with the caller
(`claude-supervisor`'s `/supervisor:open`) and holds the recipes the decision executes. The specs
are `specs/open-endpoint.md`, `specs/agents-key-removal.md` and `specs/open-tick-reroute.md`.

The rules are not owned here. Role × mode comes from `claude-supervisor/docs/role-mode-matrix.md`
(Rules 1, 2, 4 and § Answer-path remedy). The open branches come from `claude-supervisor`
`commands/open.md` (plugin 0.341.2), Steps 0.6, 2A, 2B, 2C and 3. This page records how the
wrapper executes those rules. It does not re-decide them.

## Request

```json
{"rows": [{"kind": "task", "vault": "private-personal", "name": "<title>", "first_step": "<optional text>"}]}
```

- `kind` is `task`, `goal` or `topic`.
- `vault` is a configured vault name.
- `name` is the page title. It must contain no path separator and no control character.
- `first_step` is typed in front of the work command, separated by a blank line. It mirrors
  `/supervisor:open --first-step`.
- One row is a single open. Many rows are a flagged batch, processed in request order.
- The caller's own session id travels in `X-Claude-Code-Session-Id`. It is what the answer-path
  probe checks.

## Verdict

| Field | Values |
|---|---|
| `kind`, `vault`, `name` | echoed from the request |
| `role` | `agent` · `human` · `manager` |
| `role_source` | `on-disk` · `defaulted` · `kind` (goal/topic) |
| `mode` | `headless` · `interactive` |
| `mode_note` | empty, or `normalised interactive->headless` |
| `branch` | `jump` · `live` · `resume` · `create` · `yours` · `refused` |
| `path` | `headless` · `tab` · `none` |
| `window_key`, `window_id` | role-map key and id; set only when `path` is `tab` |
| `session_id`, `pane_id` | set when known |
| `bind` | the endpoint's own page bind — a task row or a goal tab row — or `null`; see below |
| `reason`, `remedy` | set only when `branch` is `refused` |
| `message` | free text: the refusal's detail, or a best-effort start-command note on an opened tab |

A field that is not decided for a row (a row refused at the page read has no role yet) is the empty string; `window_id` is null unless the row opened a tab.

`bind` is an object `{task, session_id, action}` — plus `error` when `action` is `failed` — or
`null` when the row bound nothing (a topic tab row, a refused row, an open that named no page, or
an empty session id). The `task` field carries the row's subject, so on a goal tab row it is the
goal's title.
`action` is `stamped` (the page had no `claude_session_id`, so the endpoint wrote it), `appended`
(the page already carried a `claude_session_id` — this session's own child, or another session's —
so the endpoint wrote nothing) or `failed` (with `error` set; the child is already live, so a bind
failure never fails the open). **Both task and goal tab rows bind**; a topic row does not. No
`metrics_sessions` entry is written on either arm — on a task that entry stays with
`/vault-cli:work-on-task`, one writer per field, and a goal page has no metrics subcommand at all.

**Goal tab rows bind.** A goal manager's page stamp used to depend entirely on its
`/vault-cli:work-on-goal` start turn, and that turn may never run — measured 2026-11-23 20:51:49,
the start command was not sent (`the keystrokes reached the pty but the Enter did not take effect`)
and the goal page kept no `claude_session_id` while its manager ran. The tab opener now writes the
bind itself, **before** its start commands run, so a start command that never lands cannot change
it. That ordering is why a fresh goal page reads `stamped` rather than `appended`: the endpoint's
write lands first.

⚠️ **`appended` does not mean "someone else owned it".** The opening turn is sent inside the spawn,
before the bind reads the owner, and that turn is `/vault-cli:work-on-task "<task>"` — which stamps
the task itself when its transcript title matches. So on a fresh task the endpoint's read can
already see this session's own id and report `appended` rather than `stamped`. The action records
what the endpoint did, truthfully, but it is not a statement about who owned the task beforehand.

It exists because a task file cannot answer the question. That same child stamp is why a file-level
read cannot distinguish the endpoint's write from the child's: measured 2026-11-22, a fixture read
empty at open time and carried a stamp minutes later with the endpoint never binding. `bind` is the
endpoint's own record, so a caller can tell the endpoint's write from the child's.

A resume-open therefore appends a second `metrics_sessions` row for a session id the child's own
`work-on-task` also appends. That duplicate-id append is accepted by `bindSpawnedTask`'s contract
and is not new — `spawn_agent`'s resume path already produced it.

`reason` tokens: `daemon-unreadable`, `missing-row`, `row-unreadable`, `undecidable-role`,
`manager-mode-headless`, `truncated-id`, `liveness-unreadable`, `answer-path`,
`role-map-key-missing`, `hold-window`, `goal-loop-unsupported`, `target-unsupported`, `in-flight`,
`spawn-refused`, `vault-mismatch`.

`daemon-unreadable` is the one token that is **not** a property of the row it answers: the daemon
could not read its own vault (typically macOS Full-Disk-Access was revoked by a binary upgrade), so
every row would fail identically. It is returned **once for the whole batch** — see § Response.

Each verdict also writes one log line:

```
open: row=<vault>/<kind>/<name> role=<r> mode=<m> branch=<b> path=<p> window=<id|none> reason=<reason|-> bind=<action>:<sid>
```

`bind=<action>:<sid>` carries the endpoint's own page write and names the session it bound, so a tick-driven open leaves an artifact a reader can check without the verdict JSON. It is omitted entirely when the verdict's `bind` is null — a row that bound nothing must never read as a failed write.

## Response

```json
{"verdicts": [<verdict>, ...]}
```

One verdict per request row, in request order. A malformed request is `400` on REST and `isError`
on `open_rows`, with nothing opened.

**One exception:** when the daemon cannot read its own vault, the response carries exactly **one**
verdict with `reason: daemon-unreadable`, whatever the row count. Reporting it per row is what made
a single broken daemon read as N broken pages; the message names the vault and the OS error, and the
log gets one line rather than one per row.

## Decision order

The first match wins. Every refusal is decided before the first side effect.

0. Probe every configured vault root once, before any per-row read. A root that cannot be opened
   and read → the whole batch is `daemon-unreadable` (one verdict). This is what separates a broken
   daemon from a broken page.
1. Read the page. No page → `missing-row`. Read error → `row-unreadable`.
2. Role:
   - task, absent or blank `role` → `agent`, `defaulted`;
   - task, unrecognised value → `undecidable-role`;
   - task, `role: manager` → `yours`;
   - goal or topic → `manager`, `kind`.
3. Mode by Rule 2:
   - agent → `headless`, and a stored `interactive` is normalised;
   - human → `interactive`;
   - manager → `interactive`, and a goal or topic page declaring `mode: headless` → `manager-mode-headless`.
4. Unported fields: task `goal_loop: true` → `goal-loop-unsupported`. Task `target:` other than
   absent or `local` → `target-unsupported`.
5. Recorded `claude_session_id` that is not a full 36-character UUID → `truncated-id`. Registry
   unreadable → `liveness-unreadable`.
6. Branch:
   - live with a pane, on a human or manager row → `jump`;
   - live otherwise, including any live agent row → `live`;
   - recorded but not live → `resume`;
   - nothing recorded → `create`.

   A goal or topic with no recorded id but a live registry entry named `<name> Manager` →
   `jump`. The tick path never jumps; it records `jump` and `live` as skipped.
7. Headless rows (agent `resume` or `create`) run the answer-path probe first, except on the tick
   path. Tab rows resolve their window:
   - `Direct` for human, `Managers` for manager;
   - file, key or `window_id` absent → `role-map-key-missing`, naming the key;
   - window id equal to `Hold.window_id` → `hold-window`.
8. Write back a defaulted `role` or an absent/normalised `mode` on task rows, then spawn. Spawn
   caps, start-rate, the terminal-task guard and any launcher/ceiling script refusal →
   `spawn-refused`, with the refusing component's own message.

## Vault-family guard

A daemon serves exactly one vault **family** — the vault it was launched for and every vault
sharing that family's prefix (`private`, `seibert`, `assistant`). It must never open a row from
another family: that row's worker would be held by a daemon whose manager never queries its
parks, so its prompt has no answer path and it exits having done nothing. (Measured 2026-11-23:
the brogrammers daemon resumed a `private-personal` task headless through its flagged reopen
tick; 18090 returned `404 unknown session` for it, so its park could not be answered.)

The guard is decided **after the vault resolves and before the page is read**, so it fires before
any side effect on every branch — request, tick, jump, live, resume and create alike. A row whose
vault is outside the daemon's family is `refused` with reason `vault-mismatch`; the message names
both vaults it found in conflict (the daemon's own vault and the row's), matching
`claude-supervisor` `fleet-surface.md` § Spawn a worker's world precondition. Nothing is opened,
written back or spawned.

**The flagged tick drops a foreign row at SELECTION, one gate earlier.** Its open-time refusal is
correct but too late to be the only gate: a row it can never serve still costs an attempt, and
because the private-family daemon ticks every 2 minutes while the brogrammers daemon ticks every
15, the foreign daemon re-attempts a satellite row on nearly every one of the owning daemon's
intervals. Measured 2026-11-24: `seibert-brogrammers/task/BRO-22895 …` was refused
`vault-mismatch` six times between 13:23:26 and 13:33:10 while the owning daemon never logged an
`open: row=` line for it at all. `FlaggedTick` therefore carries the same `DaemonVault` and checks
it first in `classify` — before provenance, freshness, the park gate and any registry probe — so a
foreign row is `skipped` with reason **`foreign-vault`** and never enters the open batch. The
skip reason is deliberately NOT `vault-mismatch`: the two count in different fields
(`skipped_by_reason=` vs `refused_by_reason=`) and mean different things — "not mine" versus
"you asked me for something that is not mine". The open-time refusal stays as the backstop for
`POST /api/1.0/open` and `open_rows`, which name a row explicitly.

The selection-time compare is **name-only**, a deliberate narrowing: a flagged row carries the
vault's name and never its path, so the tick's call passes an empty target path and
`RefuseForeignVault` falls back to the family compare rather than its same-path allowance. A
daemon whose own vault name resolves to a different family than the names its rows carry
therefore opens nothing (every row skips `foreign-vault`) — the honest outcome for a
misconfiguration, and a visible one. Both production daemons resolve a real configured name, so
the two comparisons agree.

The same guard sits on the headless spawn path (`spawn_agent` and `SpawnOpenHeadless`), which
resolves the target vault from `vault` or `cwd` and refuses a family mismatch identically.

The daemon's own vault comes from `-vault` when given, else the vault of `-sweep-gate-vault`.
A daemon started with neither runs the guard **disabled** and logs a WARNING naming that, so a
guard that is off is visible rather than assumed on. Both production daemons name their vault in
`-sweep-gate-vault`.

## Answer-path probe

```
<python3> <answer-path-check.py> --session-id <X-Claude-Code-Session-Id>
```

- Exit 0 passes. Exit 1 refuses, with the reason on stdout.
- An exec error, a timeout, or an absent header also refuses.
- The remedy is always: *arm this session's manager loop and re-run*. It is never "open
  interactive", because that is the tab Rule 2 forbids for an agent.
- The script path is a daemon flag that defaults to the marketplace clone, matching
  `--flagged-rows-script`.

The flagged reopen tick runs no probe. It is the daemon itself, not a session with a manager
registration, so the probe has no session to check. This matches the tick's behaviour before
this endpoint.

## Write-back

```
vault-cli --vault <vault> task set "<task>" role <agent|human|manager>
vault-cli --vault <vault> task set "<task>" mode <headless|interactive>
```

- Run as an argv with no shell, only for task rows, only when the value was defaulted, absent or
  normalised. This mirrors `/supervisor:open` Step 0.6.
- A failure is logged as `WARNING` and never blocks the verdict. The next call derives the same
  value again.

## Agent rows: headless resume and create

Agent rows use the same path the flagged reopen uses:

- the in-process supervisor spawn with the vault worker launcher's model and MCP configs;
- `Resume` set to the recorded session id, or empty on `create`;
- the shipping permission mode when the task's `shipping:` reads `true`;
- one opening turn, `<first_step>\n\n/vault-cli:work-on-task "<task>"`;
- a spawn-ledger row;
- a child whose opening turn fails is stopped, not orphaned.

The role map is never read.

## Human rows: Direct tab

- Window: `Direct.window_id`.
- Chip: the vault family's chip, as `ChipForRole` resolves it.
- Launcher per matrix Rule 4: the task's own `launcher:`, else the `-claude` sibling of
  `claude_script`, else `manager_launcher`, else `claude_script`.
- `create`: the work command `<first_step>\n\n/vault-cli:work-on-task "<task>"`, sent
  ready-gated after `/color <chip>`.
- `resume`: the tab starts the launcher with `--resume <session_id> -n "<task>" "/color <chip>"`
  and then sends the same work command, ready-gated.

## Manager rows: goal and topic recipe

Ported from `commands/open.md` Steps 2B item 4 and 2C item 4. Window `Managers.window_id`, chip
`orange`, tab name `<subject> Manager`.

**Launcher.**

```
<python3> manager-launcher.py "<manager_launcher absolute path>" "<goals_or_topics_dir>/<subject>.md" --default-source manager-default
```

- It prints `<launcher>\t<source>`.
- A non-zero exit → `spawn-refused` with its output. The wrapper does not fall back to the
  goal's member tasks; that choice stays with the caller.
- `<subject>` reaches argv as one element, never through a shell. A subject containing `/` or
  `..` was already refused at request validation.

**Topic ceiling (topic `create` only).**

```
<python3> topic-spawn.py --vault "<vault root>" --topic "<topic>" --topic-open --hand-run
```

- Exit 0 with `open-ok: <topic>` → spawn.
- Anything else (`manager-cap`, `topic-unflagged`, …) → `spawn-refused` with its second line.

**Spawn.** The tab starts `<launcher> -n "<subject> Manager" "/color orange"`, with the existing
pane hygiene the tab client applies: exit recorder, `CLAUDE_CODE_ENTRYPOINT=cli`, and the
inherited-session variables unset. On `resume` it starts
`<launcher> --resume <session_id> -n "<subject> Manager" "/color orange"`.

**Start commands.** Every send waits on the wrapper's pane readiness verdict, the same gate
`SendWhenReady` uses. It is never a fixed sleep. A send that never reaches a ready composer is
not made.

| Subject | Commands, in order | Ready wait before each |
|---|---|---|
| goal | `/vault-cli:work-on-goal "<goal>"`, then `/supervisor:goal-loop "<goal>"` | 60 s, then 300 s |
| topic | `/supervisor:goal-loop "<topic>"` | 60 s |

- A start-command timeout is logged and reported in the verdict message. The tab is open, so the
  branch stays `create`/`resume` rather than `refused`.
- `resume` sends the same commands: a resumed manager with no turn is idle, and its loop must
  re-arm.

## Daemon flags

Each defaults to the deployed marketplace clone the running fleet uses, matching
`--flagged-rows-script`.

| Flag | Default | Script it locates |
|---|---|---|
| `--answer-path-check-script` | `~/.claude/plugins/marketplaces/claude-supervisor/scripts/answer-path-check.py` | the answer-path probe |
| `--manager-launcher-script` | `~/.claude/plugins/marketplaces/claude-supervisor/scripts/manager-launcher.py` | resolves a goal or topic manager's launcher |
| `--topic-spawn-script` | `~/.claude/plugins/marketplaces/claude-supervisor/scripts/topic-spawn.py` | the topic manager ceiling checked before a topic create |

## Known limitations

- **Duplicate create across calls.** The `in-flight` guard is per-daemon and in-memory. A
  `create` whose session has not yet registered can be opened a second time by a later call. The
  flagged tick's recently-spawned ledger guard covers the tick path only.
- **`goal_loop: true` and non-local `target:`** are refused rather than ported.
- **The probe exemption on the tick path** (above).
