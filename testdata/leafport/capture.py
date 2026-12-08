#!/usr/bin/env python3
"""Capture golden fixtures from claude-supervisor's stop-path leaf modules.

Run against a checkout of claude-supervisor at a pinned revision:

    TZ=Europe/Berlin python3 -I capture.py <supervisor-checkout>/scripts <out-dir>

Emits one JSON file per module. The Go ports are asserted against these files, so
the oracle is the Python itself, captured before any deletion — never the Go's own
output.
"""

import importlib.util
import json
import os
import shutil
import sys
import tempfile
from datetime import datetime, date

TZ = os.environ.get("TZ", "")


def load(scripts_dir, name, filename):
    path = os.path.join(scripts_dir, filename)
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def dt(value):
    """A datetime as a stable JSON shape, or None."""
    if value is None:
        return None
    return {"iso": value.isoformat(), "utcoffset": str(value.utcoffset())}


def out(scripts_dir, out_dir):
    results = {}

    # ---------------- defer-date ----------------
    defer_date = load(scripts_dir, "defer_date", "defer-date.py")
    defer_inputs = [
        None, "", "   ", "2026-12-01", "'2026-12-01'", " 2026-12-01 ",
        "2026-12-01T00:00:00Z", "2026-12-01 00:00Z", "2026-12-01T00:00:00.000Z",
        "2026-12-01T10:30:00+01:00", "2026-12-01T10:30:00", "2026-12-01T10:30:00Z",
        "not-a-date", "2026-13-01", "2026-02-30", "2026-12-01T10:30:00.123456+01:00",
    ]
    parsed = []
    for value in defer_inputs:
        when, reason = defer_date.parse_defer_date(value)
        parsed.append({"in": value, "datetime": dt(when), "reason": reason})

    now_fixed = datetime(2026, 12, 15, 12, 0, 0).astimezone()
    states = []
    for value in defer_inputs:
        state, detail = defer_date.defer_state(value, now_fixed)
        states.append({
            "in": value,
            "now": "2026-12-15T12:00:00",
            "state": state,
            "detail": dt(detail) if isinstance(detail, datetime) else detail,
        })

    displays = [{"in": v, "out": defer_date.display(v)} for v in defer_inputs]

    now_inputs = [
        "2026-12-01", "2026-12-01T10:30:00+01:00",
        datetime(2026, 12, 1, 10, 30, 0).astimezone(),
        date(2026, 12, 1), (2026, 12, 1), [2026, 12, 1],
    ]
    nows = []
    for value in now_inputs:
        try:
            nows.append({"in": repr(value), "out": dt(defer_date.as_now(value))})
        except ValueError as exc:
            nows.append({"in": repr(value), "error": str(exc)})

    results["defer_date"] = {
        "parse_defer_date": parsed,
        "defer_state": states,
        "display": displays,
        "as_now": nows,
    }

    # ---------------- flag-provenance ----------------
    flag_provenance = load(scripts_dir, "flag_provenance", "flag_provenance.py")
    blocks = [
        ("operator", "flag: true\nflag_set_by: operator\n"),
        ("legacy", "flag: true\nflag_set_by: legacy\n"),
        ("agent", "flag: true\nflag_set_by: claude\n"),
        ("no-set-by", "flag: true\n"),
        ("quoted-true", "flag: \"true\"\nflag_set_by: operator\n"),
        ("single-quoted", "flag: 'true'\nflag_set_by: operator\n"),
        ("false", "flag: false\nflag_set_by: operator\n"),
        ("absent", "title: nothing\n"),
        ("comment", "flag: true  # operator set this\nflag_set_by: operator  # me\n"),
        ("goal-one", "flag: 1\nflag_set_by: operator\n"),
        ("approved-at", "approved_at: 2026-12-01T10:00:00+01:00\napproved_by: operator\n"),
        ("approved-and-flag", "approved_at: 2026-12-01T10:00:00+01:00\nflag: true\nflag_set_by: operator\nflag_set_at: 2026-12-02T09:00:00+01:00\n"),
        ("flag-at", "flag: true\nflag_set_by: legacy\nflag_set_at: 2026-12-02T09:00:00+01:00\n"),
        ("flag-at-absent", "flag: true\nflag_set_by: legacy\n"),
        ("unreadable", None),
    ]
    flag_rows = []
    for label, block in blocks:
        for kind in ("task", "goal"):
            flag_rows.append({
                "case": label, "kind": kind, "block": block,
                "scalar_flag_set_by": flag_provenance.scalar(block, "flag_set_by") if block is not None else None,
                "scalar_absent": flag_provenance.scalar(block, "nope") if block is not None else None,
                "flag_set": flag_provenance.flag_set(block, kind),
                "flag_admits": flag_provenance.flag_admits(block, kind),
                "flag_refusal": flag_provenance.flag_refusal(block, kind),
                "is_approved": flag_provenance.is_approved(block, kind),
                "approval_instant": flag_provenance.approval_instant(block, kind),
            })
    results["flag_provenance"] = {"rows": flag_rows}

    # ---------------- standdown-order ----------------
    standdown_order = load(scripts_dir, "standdown_order", "standdown-order.py")
    instants = [
        None, "", "  ", "2026-11-24T18:05:33+01:00", "2026-11-24T18:05:33Z",
        "2026-11-24T19:36:58.408271+01:00", "2026-11-24T18:05:33",
        "garbage", "'2026-11-24T18:05:33+01:00'", "2026-11-24T18:05:33+01:00\n",
    ]
    parsed_instants = [{"in": v, "out": dt(standdown_order.parse_instant(v))} for v in instants]

    pages = [
        ("absent", "title: x\n"),
        ("false", "stopped: false\n"),
        ("true-no-date", "stopped: true\n"),
        ("yes-no-date", "stopped: yes\n"),
        ("on-no-date", "stopped: on\n"),
        ("true-date-operator-older",
         "stopped: true\nstop_date: 2026-11-24T18:05:33+01:00\n"
         "flag: true\nflag_set_by: operator\nflag_set_at: 2026-11-24T19:36:58.408271+01:00\n"),
        ("true-date-operator-newer",
         "stopped: true\nstop_date: 2026-11-24T20:05:33+01:00\n"
         "flag: true\nflag_set_by: operator\nflag_set_at: 2026-11-24T19:36:58.408271+01:00\n"),
        ("true-date-tie",
         "stopped: true\nstop_date: 2026-11-24T19:36:58+01:00\n"
         "flag: true\nflag_set_by: operator\nflag_set_at: 2026-11-24T19:36:58+01:00\n"),
        ("true-date-agent-flag",
         "stopped: true\nstop_date: 2026-11-24T18:05:33+01:00\n"
         "flag: true\nflag_set_by: claude\nflag_set_at: 2026-11-24T19:36:58+01:00\n"),
        ("true-date-no-set-by",
         "stopped: true\nstop_date: 2026-11-24T18:05:33+01:00\n"
         "flag: true\nflag_set_at: 2026-11-24T19:36:58+01:00\n"),
        ("true-bad-flag-instant",
         "stopped: true\nstop_date: 2026-11-24T18:05:33+01:00\n"
         "flag: true\nflag_set_by: operator\nflag_set_at: garbage\n"),
        ("true-bad-stop-instant",
         "stopped: true\nstop_date: garbage\n"
         "flag: true\nflag_set_by: operator\nflag_set_at: 2026-11-24T19:36:58+01:00\n"),
        ("true-no-flag-field",
         "stopped: true\nstop_date: 2026-11-24T18:05:33+01:00\n"
         "flag_set_by: operator\nflag_set_at: 2026-11-24T19:36:58+01:00\n"),
    ]
    stopped_rows = [
        {"case": label, "block": block,
         "is_stopped": standdown_order.is_stopped(block, lambda b, k: flag_provenance.scalar(b, k))}
        for label, block in pages
    ]
    results["standdown_order"] = {"parse_instant": parsed_instants, "is_stopped": stopped_rows}

    # ---------------- resolve-task-file ----------------
    resolve_mod = load(scripts_dir, "resolve_task_file", "resolve-task-file.py")
    root = tempfile.mkdtemp(prefix="leafport-vaults-")
    try:
        vault_a = os.path.join(root, "vault-a")
        vault_b = os.path.join(root, "vault-b")
        os.makedirs(os.path.join(vault_a, "tasks"))
        os.makedirs(os.path.join(vault_a, "goals"))
        os.makedirs(os.path.join(vault_b, "tasks"))
        for rel in ["tasks/Alpha.md", "tasks/Gamma Task.md", "tasks/Some Long Goal Name Here And Then Some.md",
                    "goals/Goal One.md", "goals/Some Long Goal Name Here.md"]:
            with open(os.path.join(vault_a, rel), "w") as handle:
                handle.write("---\n---\n")
        with open(os.path.join(vault_b, "tasks/Alpha.md"), "w") as handle:
            handle.write("---\n---\n")
        with open(os.path.join(vault_b, "tasks/Delta.md"), "w") as handle:
            handle.write("---\n---\n")

        vaults = [
            {"path": vault_a, "tasks_dir": "tasks", "goals_dir": "goals"},
            {"path": vault_b, "tasks_dir": "tasks", "goals_dir": ""},
        ]
        names = [
            "Alpha", "alpha", "ALPHA", "Alpha.md", "Delta", "Gamma Task", "Gamma",
            "Goal One", "Some Long Goal Name Here", "Missing", "",
            "Gamma Task.md",
        ]
        resolved = []
        for name in names:
            path, ambiguous = resolve_mod.resolve(name, vaults)
            resolved.append({
                "in": name,
                "path": os.path.relpath(path, root) if path else "",
                "ambiguous": sorted(os.path.relpath(p, root) for p in ambiguous),
            })
        results["resolve_task_file"] = {"resolve": resolved}
    finally:
        shutil.rmtree(root, ignore_errors=True)

    for name, payload in results.items():
        target = os.path.join(out_dir, name + ".json")
        with open(target, "w") as handle:
            json.dump(payload, handle, indent=2, sort_keys=True, ensure_ascii=False)
            handle.write("\n")
        print("wrote", target)


if __name__ == "__main__":
    if len(sys.argv) != 3:
        print(__doc__, file=sys.stderr)
        sys.exit(2)
    out(sys.argv[1], sys.argv[2])
