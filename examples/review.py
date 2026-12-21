"""Submit a prompt or recorded edits to a manifest-bound MCP server for review."""

import argparse
import asyncio
import difflib
import hashlib
import json
import os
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


async def original(session, path):
    parts = []
    line = 1
    while line:
        page = await invoke(session, "read_file", path=path, start=line, lines=200)
        if page["revision"] != 1 or (page["next"] and page["next"] <= line):
            raise ValueError("unexpected baseline revision or cursor")
        parts.append(page["text"])
        line = page["next"]
    return "".join(parts)


async def review(command, args, check, *, edits=None, prompt=None):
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
    # Both reads go through MCP. No model-selected path is opened on the host.
    async with connect(command, args) as verifier:
        sources = {}
        for edit in edits:
            if (
                not isinstance(edit, dict)
                or set(edit) != {"path", "revision", "old", "new"}
                or not isinstance(edit["path"], str)
            ):
                raise ValueError("invalid edit")
            if edit["path"] not in sources:
                sources[edit["path"]] = await original(verifier, edit["path"])
        for edit in edits:
            await invoke(verifier, "replace_text", **edit)
        changes = await invoke(verifier, "changes")
        if prompt is not None and changes != expected:
            raise ValueError("replayed edits differ from proposal")
        patch = ""
        for item in changes["files"]:
            before = sources[item["path"]]
            if digest(before) != item["base_sha256"]:
                raise ValueError("source digest mismatch")
            patch += unified(item["path"], before, item["text"])
        if not patch:
            raise ValueError("no source changes")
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
    edits = json.loads(opts.edits.read_bytes())["edits"] if opts.edits else None
    patch, report = asyncio.run(review(opts.server, args, opts.check, edits=edits, prompt=opts.prompt))
    opts.output.mkdir(mode=0o700)
    (opts.output / "proposed.patch").write_bytes(patch.encode())
    (opts.output / "review.json").write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n")
    check = report["check"]
    print(f"run {check['run_id']} · {check['reason']} · exit {check['exit_code']} · {opts.output}")
    return 0 if check["reason"] == "exited" and check["exit_code"] == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
