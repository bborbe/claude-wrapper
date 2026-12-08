# Standing grants at the park site

`claude-wrapper` holds every permission park its children raise. Before this
page's change, a park the approval policy did not release was left for the
manager, and every one of them cost an operator answer.

A **standing grant** is an operator answer kept on disk for one call, so the
next time that call parks it is released with no new card. This page is the
contract for the park site's half of that pair: the store it reads, the shape it
accepts, and the rules under which it refuses.

The asking half — `scripts/standing-permission.py request` — lives in
`bborbe/claude-supervisor` and owns the card, the operator answer and the store
write. This repo owns only the read.

## Where a grant lives

```
~/.claude/state/standing-permissions/<key>.json
```

`<key>` is the permission key the asking half was given (`execute-goal`,
`plan-goal`, …). `STANDING_PERMISSION_DIR` overrides the directory; both halves
read the same variable, so a relocated store points them at one path.

One file, one grant:

```json
{
  "key": "execute-goal",
  "tool": "Skill",
  "input": "{\"skill\":\"vault-cli:execute-goal\"}",
  "action": "Skill: execute-goal",
  "form": null,
  "card_id": "3f2c1d0e4b5a69788796a5b4c3d2e1f0",
  "granted_at": "2026-11-29T10:00:00+0100",
  "granted_by": "operator"
}
```

`key` is the filename stem. `tool` and `input` scope the grant: `input` is the
Bash command **scope** for `Bash` (see § The Bash scope rule), and the exact
JSON of the tool input for every other tool. `card_id` is the attention card the
operator answered.

## What the park site does

The park site is `supervisor.applyPolicy` (`pkg/supervisor.go`). A park is
decided in-process:

1. the approval policy's rules run first;
2. a verdict of `allow` or `deny` is delivered and recorded, exactly as before;
3. a verdict of `escalate` is where a standing grant is consulted, **before** the
   park is left for the manager.

For an escalating park the site:

1. scans the store directory for a grant whose `tool` matches and whose `input`
   is this call's scope;
2. re-runs `permission-tier.py` on the **live** call — the same classifier the
   answer surfaces use — and refuses to release an `operator`-tier verdict;
3. answers the park `allow` and writes a `decided_by: standing-grant` record
   carrying the grant's `card_id`.

A released park schedules no timeout and wakes no manager: the child is no
longer waiting on anything.

## Fail-closed rules

The store is a local directory anything can write, so the reader trusts nothing
about it. Each of these reads as **no grant**, and the park falls through to
today's path:

- the directory is absent or unreadable;
- a file's body is unreadable, or is not a JSON object;
- the file name is not a key shape the writer produces
  (`^[a-z0-9][a-z0-9._-]{0,127}$`);
- the `key` inside the file disagrees with the filename;
- `card_id`, `tool` or `input` is empty;
- the stored `tool` is not this call's tool, or the stored `input` is not this
  call's scope;
- the live call classifies `operator` through `permission-tier.py`;
- the tier guard is not wired (an unclassifiable call is never released).

A grant is **call-scoped**: a stored grant for `plan-goal` releases nothing for
an `execute-goal` call, and a grant whose `tool` disagrees — or whose `input` is
not the live call's scope — is ignored with the entry left in place.

## The Bash scope rule

A `Bash` grant names an action the operator approved ("run npx vitest in the …
worktree"), not one exact command line: the worker composes the command each
time. The reader therefore accepts a live command when **all** of these hold:

- the stored `input` is balanced — every quote closed, no trailing backslash — so the remainder is parsed from the same quote state bash will use;
- it starts with the stored `input` at a word boundary (whitespace or a shell
  operator) and carries no newline — `git commit` covers `git commit -m x`,
  never `git commitment`, and a second line is a second command;
- between the end of that prefix and the first unquoted `|` there is no `;`,
  `&&`, `||`, `&`, `$(`, backtick, or `<` (here-strings and process
  substitution execute); `>` is accepted only as `>&1`, `>&2`, `>&-`, or the
  exact `>/dev/null` (`/dev/nullx` is a file);
- every `|` segment is itself checked for `;`, `&`, `<`, `>`, `$(`, backtick, then must be one of four filters in its ONE accepted form: `grep <pattern>` or `grep -E <pattern>`; `head` / `tail` with no argument or `-n <digits>`; `sed -n <print-range>` (`1,80p`). There is no other flag: no long option, no abbreviation, no bundled short option, no file operand. `sort`, `jq`, `yq`, `cut`, `awk`, `tee`, `xargs`, shells and `rm` are refused.

Everything else is still checked after the match: the whole live command is
re-classified through `permission-tier.py`, so an `operator`-tier call parks even
when its shape fits the grant. A different command class or a different worktree
is outside the scope by construction.

⚠️ **A grant never covers an operator-only action.** The live classification is
re-run on every park, after the store read, so a hand-written store file cannot
release a secret read, an irreversible delete, a production-touching deploy or a
live trade. This is the safety control; it is not delegable to the file.

## Known limitation

The binding is card-id → answer, not card-id → key. A hand-written store file
that cites *another* real, answered standing card would pass the reader, because
the park site does not re-poll the card here. Closing that needs a store lookup
by the card's `dedup_key`, which the attention store's item endpoint does not
serve for closed cards. Recorded as a known gap, not as covered.

## Related

- [`parked-waits.md`](parked-waits.md) — the tick's separate park classification.
- `bborbe/claude-supervisor` `docs/permission-allowlist.md` § Standing grants —
  the asking half and the manager-side rule.
