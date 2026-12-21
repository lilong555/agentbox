"""Submit a prompt or recorded edits to a manifest-bound MCP server for review."""

import argparse
import asyncio
import difflib
import hashlib
import json
import os
import re
import sys
from pathlib import Path

from coding_agent import connect, invoke, solve


def digest(text):
    return hashlib.sha256(text.encode()).hexdigest()


def unified(name, before, after):
    # The file header needs a trailing tab to disambiguate names with spaces.
    suffix = "\t" if " " in name else ""
    lines = difflib.unified_diff(
        before.splitlines(keepends=True),
        after.splitlines(keepends=True),
        fromfile=f"a/{name}{suffix}",
        tofile=f"b/{name}{suffix}",
    )
    return "".join(
        line if line.endswith("\n") else line + "\n\\ No newline at end of file\n" for line in lines
    )


def recording(path, manifest_sha256):
    data = json.loads(path.read_bytes())
    if not isinstance(data, dict) or "edits" not in data:
        raise ValueError("missing edits")
    if data.get("manifest_sha256", manifest_sha256) != manifest_sha256:
        raise ValueError("recording belongs to a different manifest")
    expected = data.get("patch_sha256")
    if {"check", "manifest_sha256", "patch_sha256"} & data.keys():
        if not isinstance(expected, str) or not re.fullmatch("[0-9a-f]{64}", expected):
            raise ValueError("invalid recorded patch digest")
    return data["edits"], expected


def build_patch(originals, changes, edited, expected_patch=None):
    sources = {f["path"]: f for f in originals["files"]}
    if len(sources) != len(originals["files"]) or sources.keys() - edited:
        raise ValueError("unexpected source set")
    parts = []
    for item in changes["files"]:
        name = item["path"]
        source = sources.pop(name, None)
        if (
            source is None
            or source["base_sha256"] != item["base_sha256"]
            or digest(source["text"]) != item["base_sha256"]
            or source["text"] == item["text"]
        ):
            raise ValueError("unexpected change or source digest")
        parts.append(unified(name, source["text"], item["text"]))
    if sources or not parts:
        raise ValueError("incomplete or empty changes")
    patch = "".join(parts)
    if expected_patch is not None and digest(patch) != expected_patch:
        raise ValueError("patch differs from recording")
    return patch


async def review(command, args, check, *, edits=None, prompt=None, expected_patch=None):
    """Replay the proposed changes in a fresh MCP session and check a new sandbox."""
    trace = []
    if prompt is not None:
        edits = []
        async with connect(command, args) as session:
            state = await solve(session, prompt, trace, edits=edits)
            if state != "submitted":
                raise ValueError(f"agent stopped without submitting: {state}")
            expected = await invoke(session, "changes")
    if not isinstance(edits, list) or not 1 <= len(edits) <= 20:
        raise ValueError("expected 1..20 explicit replacements")
    for edit in edits:
        if (
            not isinstance(edit, dict)
            or set(edit) != {"path", "revision", "old", "new"}
            or not isinstance(edit["path"], str)
        ):
            raise ValueError("invalid edit")
    # The verifier owns the MCP connection. Only the changed files are
    # exported, without spending the model's paginated read budget.
    async with connect(command, args) as verifier:
        for edit in edits:
            await invoke(verifier, "replace_text", **edit)
        changes = await invoke(verifier, "changes")
        if prompt is not None and changes != expected:
            raise ValueError("replayed edits differ from proposal")
        originals = await invoke(verifier, "changes", original=True)
        patch = build_patch(originals, changes, {e["path"] for e in edits}, expected_patch)
        result = await invoke(verifier, "run_command", args=check)
    return patch, {"check": result, "trace": trace, "edits": edits, "patch_sha256": digest(patch)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", required=True, type=Path)
    parser.add_argument("--manifest", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path, help="new directory outside the source tree")
    parser.add_argument("--server", default="agentbox-mcp")
    parser.add_argument("--socket", default="/run/agentbox/api.sock")
    parser.add_argument("--expected-digest")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--prompt", help="send approved content to the configured model")
    mode.add_argument("--edits", type=Path, help="local JSON recording with an edits array")
    parser.add_argument("--check", nargs=argparse.REMAINDER, required=True, help="sandbox argv, last option")
    opts = parser.parse_args()
    if not opts.check:
        parser.error("empty --check")
    if opts.output.exists() or opts.output.resolve().is_relative_to(opts.root.resolve()):
        parser.error("choose a new output directory outside the source tree")
    if opts.prompt is not None and any(
        not os.getenv(k) for k in ("AGENTBOX_MODEL_URL", "AGENTBOX_MODEL_KEY", "AGENTBOX_MODEL")
    ):
        parser.error("configure AGENTBOX_MODEL_URL, AGENTBOX_MODEL_KEY and AGENTBOX_MODEL")
    args = ["-root", str(opts.root), "-manifest", str(opts.manifest), "-socket", opts.socket]
    if opts.expected_digest:
        args.extend(["-expected-digest", opts.expected_digest])
    try:
        manifest_sha256 = hashlib.sha256(opts.manifest.read_bytes()).hexdigest()
        edits, expected = recording(opts.edits, manifest_sha256) if opts.edits else (None, None)
    except (OSError, ValueError) as e:
        parser.error(str(e))
    args.extend(["-manifest-sha256", manifest_sha256])
    patch, report = asyncio.run(
        review(opts.server, args, opts.check, edits=edits, prompt=opts.prompt, expected_patch=expected)
    )
    report["manifest_sha256"] = manifest_sha256
    opts.output.mkdir(mode=0o700)
    (opts.output / "proposed.patch").write_bytes(patch.encode())
    (opts.output / "review.json").write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n")
    check = report["check"]
    print(f"run {check['run_id']} · {check['reason']} · exit {check['exit_code']} · {opts.output}")
    return 0 if check["reason"] == "exited" and check["exit_code"] == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
