"""Rebuild the published Flask diffs without importing or running candidate code."""

import difflib
import json
from pathlib import Path

from flask_cases import LOCK, checked, sha
from load_stats import percentiles

DATA = Path(__file__).resolve().parents[1] / "docs/evidence/coding"


def last_exit(trial):
    """Compare only the final post-edit command with independent acceptance."""
    trace = trial["trace"]
    if (
        len(trace) < 3
        or trace[-1]["tool"] != "finish"
        or trace[-2]["tool"] != "run_command"
        or trace[-2].get("status") != "ok"
        or trace[-2].get("reason") != "exited"
        or type(trace[-2].get("exit_code")) is not int
        or not any(e["tool"] == "replace_text" and e.get("status") == "ok" for e in trace[:-2])
    ):
        raise ValueError("expected a completed command after the final edit and before submission")
    return trace[-2]["exit_code"]


def tool_stats(trials):
    zero = [t for t in trials if last_exit(t) == 0]
    rejected = [t for t in zero if not t["resolved"]]
    events = [e for t in trials for e in t["trace"]]
    tools = [e for e in events if e["tool"] != "finish"]
    waits = {
        "model": [e["model_ms"] for e in events],
        "command": [e["tool_ms"] for e in tools if e["tool"] == "run_command"],
        "files": [e["tool_ms"] for e in tools if e["tool"] != "run_command"],
    }
    return {
        "zero": len(zero),
        "rejected": len(rejected),
        "distinct_zero": len({t["patch_sha256"] for t in zero}),
        "distinct_rejected": len({t["patch_sha256"] for t in rejected}),
        "wait_ms": {k: {"n": len(v), "total": sum(v), **percentiles(v)} for k, v in waits.items()},
    }


def apply_edits(path, source, edits, events):
    """Independently check the one edited source file in each published task."""
    if not 1 <= len(edits) == len(events) <= 20:
        raise ValueError("edit count does not match trace")
    for revision, (edit, event) in enumerate(zip(edits, events), start=1):
        if (
            set(edit) != {"path", "revision", "old", "new"}
            or edit["path"] != path
            or type(edit["revision"]) is not int
            or edit["revision"] != revision
        ):
            raise ValueError("unexpected edit path or revision")
        old = edit["old"]
        start = source.find(old)
        if not old or start < 0 or source.find(old, start + 1) != -1:
            raise ValueError("expected one exact match")
        source = source[:start] + edit["new"] + source[start + len(old) :]
        # The SDK encoded the structured reply in key order. The supervisor
        # recorded the digest of Python's JSON representation of that reply.
        reply = dict(bytes=len(source.encode()), editable=True, path=path, revision=revision + 1)
        if sha(json.dumps(reply, sort_keys=True).encode()) != event["result_sha256"]:
            raise ValueError("edit result does not match MCP trace")
    return source


def rebuild(mode, case, trial):
    name = case["id"]
    fixture = LOCK["flask"][name]
    tag = trial["id"]
    if mode not in ("issue", "regression") or tag not in {f"{name}-{i}" for i in range(1, 4)}:
        raise ValueError("unknown recording")
    tape = json.loads((DATA / mode / (tag + ".edits.json")).read_bytes())
    source = fixture["source"]
    path = source["path"]
    if (
        tape["id"] != tag
        or tape["with_regressions"] is not (mode == "regression")
        or not tape["commit"] == case["commit"] == fixture["commit"]
        or trial["files"] != [path]
    ):
        raise ValueError(f"{tag}: recording metadata mismatch")
    before = checked(Path(path).name + ".txt", source, DATA / "base").decode()
    events = [e for e in trial["trace"] if e["tool"] == "replace_text" and e["status"] == "ok"]
    after = apply_edits(path, before, tape["edits"], events)
    patch = "".join(
        difflib.unified_diff(before.splitlines(True), after.splitlines(True), "a/" + path, "b/" + path)
    )
    if not patch or sha(patch.encode()) != trial["patch_sha256"]:
        raise ValueError(f"{tag}: reconstructed patch digest mismatch")
    return patch
