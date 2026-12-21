"""Rebuild the published Flask diffs without importing or running candidate code."""

import difflib
import json
from pathlib import Path

from flask_cases import LOCK, checked, sha

DATA = Path(__file__).resolve().parents[1] / "docs/evidence/coding"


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
