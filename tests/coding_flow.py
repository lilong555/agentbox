"""Repository repair with a real MCP client, immutable input and clean verification."""

import argparse
import asyncio
import json
import os
import shutil
import subprocess
import sys
import time
import urllib.error
from pathlib import Path

from flask_cases import dataset, sha, stage

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "examples"))
from coding_agent import connect, invoke, solve  # noqa: E402
from review import review, unified  # noqa: E402


def docker(*args):
    return subprocess.check_output(["docker", "exec", OPTIONS.container, *args], text=True).strip()


def manifest(root, editable):
    files = [
        {"path": name, "sha256": sha(path.read_bytes()), "editable": editable(name)}
        for path in sorted(root.rglob("*"))
        if path.is_file()
        for name in [path.relative_to(root).as_posix()]
    ]
    path = root.with_suffix(".json")
    path.write_text(json.dumps({"files": files}))
    return files


def server_args(root):
    assert root.parent == OPTIONS.tmp
    command = [
        "exec",
        "-i",
        OPTIONS.container,
        "/opt/agentbox/bin/agentbox-mcp",
        "-root",
        f"/tasks/{root.name}",
        "-manifest",
        f"/tasks/{root.name}.json",
    ]
    if OPTIONS.digest:
        command.extend(["-expected-digest", OPTIONS.digest])
    return command


def project(root):
    return connect("docker", server_args(root))


async def cancellation(root):
    """Cancel a live command by its JSON-RPC id. Check the daemon independently."""
    proc = await asyncio.create_subprocess_exec(
        "docker", *server_args(root), stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE
    )

    async def send(method, params, request_id=None):
        msg = {"jsonrpc": "2.0", "method": method, "params": params}
        if request_id is not None:
            msg["id"] = request_id
        proc.stdin.write(json.dumps(msg).encode() + b"\n")
        await proc.stdin.drain()

    try:
        await send(
            "initialize",
            {
                "protocolVersion": "2025-11-25",
                "capabilities": {},
                "clientInfo": {"name": "cancel-test", "version": "1"},
            },
            1,
        )
        hello = json.loads(await asyncio.wait_for(proc.stdout.readline(), 10))
        assert hello["id"] == 1 and "result" in hello
        await send("notifications/initialized", {})
        await send(
            "tools/call",
            {
                "name": "run_command",
                "arguments": {"args": ["/bin/sh", "-ec", "echo ready > /work/cancel-ready; exec sleep 25"]},
            },
            2,
        )
        # The marker is written after exec has started, so a cancellation
        # during image preparation cannot pass this check.
        sid = docker(
            "python3",
            "-c",
            """
from pathlib import Path
import time
for _ in range(150):
    for marker in Path('/var/lib/agentbox/sandboxes').glob('*/work/cancel-ready'):
        if marker.exists():
            print(marker.parents[1].name)
            raise SystemExit
    time.sleep(.1)
raise RuntimeError('command did not start')
""",
        )
        start = time.monotonic()
        await send("notifications/cancelled", {"requestId": 2, "reason": "task cancelled"})
        docker(
            "python3",
            "-c",
            """
import sys
sys.path.insert(0, 'tests')
from integration import assert_clean, wait_state
state = wait_state(sys.argv[1], 'stopped', timeout=8)
assert state['stop_reason'] == 'requested'
assert_clean(sys.argv[1])
""",
            sid,
        )
        return {"run_id": sid, "cancel_through_cleanup_ms": round((time.monotonic() - start) * 1000, 2)}
    finally:
        proc.stdin.close()
        await asyncio.wait_for(proc.wait(), 10)


def candidate(base, dest, changes, grants):
    """Copy only approved edits into a separate tree. The source never receives a patch."""
    editable = {f["path"]: f["sha256"] for f in grants if f["editable"]}
    patch = []
    for f in changes["files"]:
        name = f["path"]
        if name not in editable or editable.pop(name) != f["base_sha256"]:
            raise ValueError("unexpected change")
        before = (base / name).read_bytes()
        if sha(before) != f["base_sha256"] or (dest / name).read_bytes() != before:
            raise ValueError("checkout changed")
        after = f["text"]
        (dest / name).write_bytes(after.encode())
        patch.append(unified(name, before.decode(), after))
    return "".join(patch)


def save_patch(name, patch):
    path = OPTIONS.out / (name + ".patch")
    path.write_text(patch)
    return sha(path.read_bytes())


async def review_large_source():
    """The verifier can export files beyond the model's per-page and per-call budgets."""
    root = OPTIONS.tmp / "settings"
    root.mkdir()
    data = "options = '" + "x" * 32768 + "'\n"
    data += "".join(f"option_{i} = {i}\n" for i in range(17000)) + "enabled = False\n"
    path = root / "settings.py"
    path.write_text(data)
    manifest(root, lambda _: True)
    edits = [{"path": path.name, "revision": 1, "old": "enabled = False", "new": "enabled = True"}]
    check = ["python3", "-c", "import settings as s; assert s.enabled and s.option_16999 == 16999"]
    patch, result = await review("docker", server_args(root), check, edits=edits)
    assert result["check"]["exit_code"] == 0 and result["check"]["reason"] == "exited"
    assert path.read_text() == data and result["patch_sha256"] == save_patch("settings", patch)
    subprocess.run(["git", "apply", "--check", "--no-index", "-"], cwd=root, input=patch.encode(), check=True)
    return {"bytes": path.stat().st_size, "lines": data.count("\n"), **result}


async def demo():
    root = OPTIONS.tmp / "shop"
    root.mkdir()
    (root / "cart.py").write_text(
        "from pricing import price\n\ndef total(qty):\n    return price(qty) * qty\n"
    )
    (root / "pricing.py").write_text("def price(qty):\n    return 80 if qty > 10 else 100\n")
    (root / "test_cart.py").write_text("from cart import total\nassert (total(9), total(10)) == (900, 800)\n")
    grants = manifest(root, lambda p: p == "pricing.py")
    (root / "unlisted").write_text("not part of the task")
    verify = OPTIONS.tmp / "shop-check"
    verify.mkdir()
    for f in grants:
        shutil.copyfile(root / f["path"], verify / f["path"])
    trace = []
    async with project(root) as session:
        tools = sorted(t.name for t in (await session.list_tools()).tools)
        assert tools == ["changes", "list_files", "read_file", "replace_text", "run_command", "search"]
        listing = await invoke(session, "list_files")
        assert [i["path"] for i in listing["files"]] == ["cart.py", "pricing.py", "test_cart.py"]
        rejected = [
            ("read_file", {"path": "../etc/hosts"}),
            ("read_file", {"path": "unlisted"}),
            ("replace_text", {"path": "test_cart.py", "old": "assert", "new": "#", "revision": 1}),
            ("replace_text", {"path": "pricing.py", "old": "qty", "new": "x", "revision": 1}),
            ("replace_text", {"path": "pricing.py", "old": "qty > 10", "new": "qty >= 10", "revision": 2}),
        ]
        for name, args in rejected:
            assert (await session.call_tool(name, args)).isError, (name, args)
        check = ["python3", "test_cart.py"]
        before = await invoke(session, "run_command", args=check)
        assert before["exit_code"] == 1 and "AssertionError" in before["output"], before
        scratch = await invoke(
            session,
            "run_command",
            args=[
                "/bin/sh",
                "-ec",
                "test ! -e unlisted; test ! -e /tasks; test ! -e /run/agentbox/api.sock; "
                'test -z "$AGENTBOX_TEST_SECRET$AGENTBOX_MODEL_KEY"; printf temporary > scratch; echo ok',
            ],
        )
        assert scratch["exit_code"] == 0 and scratch["output"].strip() == "ok", scratch
        if OPTIONS.model:
            status = await solve(
                session,
                "A bulk discount applies from ten items inclusive. "
                "Fix the checkout bug and run python3 test_cart.py.",
                trace,
            )
            assert status == "submitted"
        else:
            match = await invoke(session, "search", query="qty >")
            assert match["matches"][0]["path"] == "pricing.py"
            file = await invoke(session, "read_file", path="pricing.py")
            await invoke(
                session,
                "replace_text",
                path="pricing.py",
                revision=file["revision"],
                old="qty > 10",
                new="qty >= 10",
            )
        after = await invoke(
            session, "run_command", args=["/bin/sh", "-ec", "test ! -e scratch; python3 test_cart.py"]
        )
        assert after["exit_code"] == 0, after
        changes = await invoke(session, "changes")
        assert [f["path"] for f in changes["files"]] == ["pricing.py"]
        patch = candidate(root, verify, changes, grants)
    manifest(verify, lambda _: False)
    async with project(verify) as session:
        probe = "import json; from cart import total; print(json.dumps([total(i) for i in range(50)]))"
        result = await invoke(session, "run_command", args=["python3", "-c", probe])
        assert result["exit_code"] == 0 and result["reason"] == "exited"
        assert json.loads(result["output"]) == [i * (100 if i < 10 else 80) for i in range(50)]
    ids = [r["run_id"] for r in [before, scratch, after, result]]
    assert len(set(ids)) == 4
    assert "qty > 10" in (root / "pricing.py").read_text()
    return {
        "tools": tools,
        "denials": len(rejected),
        "exit_before": 1,
        "exit_after": 0,
        "held_out": 50,
        "cancellation": [await cancellation(root) for _ in range(OPTIONS.cancel_rounds)],
        "independent_runs": ids,
        "trace": trace,
        "patch_sha256": save_patch("shop", patch),
    }


# The dataset's space-delimited log parser truncates two parametrized node IDs.
# Enumerate all concrete pytest cases for those two keys, including both comma forms.
ALIASES = {
    'tests/test_cli.py::test_locate_app[cliapp.factory-create_app2("foo",': [
        'tests/test_cli.py::test_locate_app[cliapp.factory-create_app2("foo", "bar")-app2_foo_bar]',
        'tests/test_cli.py::test_locate_app[cliapp.factory-create_app2("foo", "bar", )-app2_foo_bar]',
    ],
    "tests/test_cli.py::test_locate_app[cliapp.factory-": [
        "tests/test_cli.py::test_locate_app[cliapp.factory- create_app () -app]",
    ],
}

PYTEST = """import json, pytest, sys
records=[]
class Results:
    def pytest_runtest_logreport(self,report):
        if report.when=='call' or not report.passed:
            records.append([report.nodeid,report.outcome])
status=pytest.main(['-q','--disable-warnings','--tb=short','-p','no:cacheprovider',*sys.argv[1:]],plugins=[Results()])
print('AGENTBOX_RESULT '+json.dumps(records))
sys.exit(status)
"""


def grade(expected, run):
    lines = run["output"].splitlines()
    rows = [line for line in lines if line.startswith("AGENTBOX_RESULT ")]
    if len(rows) != 1 or run["reason"] != "exited":
        raise ValueError("missing test report")
    records = json.loads(rows[0].split(" ", 1)[1])
    if sorted(name for name, _ in records) != sorted(expected):
        raise ValueError("wrong test set")
    passed = [name for name, status in records if status == "passed"]
    failed = [name for name, status in records if status == "failed"]
    if len(passed) + len(failed) != len(expected) or run["exit_code"] != int(bool(failed)):
        raise ValueError("skipped tests or inconsistent exit status")
    return {"passed": len(passed), "failed": failed, "run_id": run["run_id"]}


async def verify_case(row, root):
    manifest(root, lambda _: False)
    names = row["FAIL_TO_PASS"] + row["PASS_TO_PASS"]
    selected = [item for name in names for item in ALIASES.get(name, [name])]
    args = [
        "/usr/bin/env",
        "PYTHONPATH=" + row["pythonpath"],
        "PYTEST_DISABLE_PLUGIN_AUTOLOAD=1",
        "python3",
        "-B",
        "-c",
        PYTEST,
        *selected,
    ]
    async with project(root) as session:
        result = await invoke(session, "run_command", args=args)
    try:
        report = grade(selected, result)
    except ValueError:
        (OPTIONS.out / (root.name + ".log")).write_text(result["output"])
        raise
    if report["failed"]:
        (OPTIONS.out / (root.name + ".log")).write_text(result["output"])
    return report


async def evaluate(row, index):
    name = row["instance_id"]
    tag = f"{name}-{index}"
    base, dest = OPTIONS.tmp / (tag + "-work"), OPTIONS.tmp / (tag + "-judge")
    stage(row, base, tests=OPTIONS.with_regressions)
    grants = manifest(base, lambda path: path.startswith("src/flask/") and path.endswith(".py"))
    start = time.monotonic()
    trace, edits = [], []
    trial = {"id": tag, "trace": trace}
    context = "The original tests are available. "
    if OPTIONS.with_regressions:
        context = (
            "The repository includes the public regression tests for this issue. Check these cases: "
            + ", ".join(row["FAIL_TO_PASS"])
            + ". "
        )
    prompt = (
        row["problem_statement"] + "\n\nYou have the Flask src/ and tests/ trees. "
        "Only src/flask/*.py files are editable. "
        + context
        + "Use /bin/sh -c with PYTHONPATH="
        + row["pythonpath"]
        + " python3 -B -m pytest -q <test> or run a focused reproduction. "
        "You have up to 20 turns including finish."
    )
    async with project(base) as session:
        if OPTIONS.replay:
            tape = json.loads((OPTIONS.replay / (tag + ".edits.json")).read_text())
            if (
                tape["id"] != tag
                or tape["commit"] != row["base_commit"]
                or len(tape["edits"]) > 20
                or tape.get("with_regressions", False) != OPTIONS.with_regressions
            ):
                raise ValueError("invalid edit recording")
            for edit in tape["edits"]:
                await invoke(session, "replace_text", **edit)
            trial["state"] = "replayed"
        else:
            try:
                trial["state"] = await solve(session, prompt, trace, edits=edits)
            except (urllib.error.URLError, TimeoutError, json.JSONDecodeError) as error:
                trial["state"] = "model_error"
                trial["failure"] = type(error).__name__
            tape = {
                "id": tag,
                "commit": row["base_commit"],
                "with_regressions": OPTIONS.with_regressions,
                "edits": edits,
            }
            (OPTIONS.out / (tag + ".edits.json")).write_text(json.dumps(tape, indent=2) + "\n")
        changes = await invoke(session, "changes")
    stage(row, dest, tests=True)
    patch = candidate(base, dest, changes, grants)
    trial["patch_sha256"] = save_patch(tag, patch)
    trial["files"] = [f["path"] for f in changes["files"]]
    trial["tokens"] = sum(e["tokens"] or 0 for e in trace)
    trial["grade"] = await verify_case(row, dest)
    trial["resolved"] = trial["state"] in ("replayed", "submitted") and not trial["grade"]["failed"]
    if OPTIONS.replay:
        saved = json.loads((OPTIONS.replay / "report.json").read_text())
        (original,) = [t for c in saved["cases"] for t in c["trials"] if t["id"] == tag]
        if (
            trial["patch_sha256"] != original["patch_sha256"]
            or sorted(trial["grade"]["failed"]) != sorted(original["grade"]["failed"])
            or trial["grade"]["passed"] != original["grade"]["passed"]
        ):
            raise AssertionError(f"{tag}: replay did not match recorded patch and tests")
        trial["matches_recording"] = True
    trial["seconds"] = round(time.monotonic() - start, 2)
    print(tag, trial["state"], trial["grade"], "turns", len(trace))
    (OPTIONS.out / (tag + ".json")).write_text(json.dumps(trial, indent=2) + "\n")
    return trial


async def flask():
    results = []
    rows = dataset()
    for row in rows:
        name = row["instance_id"]
        original = OPTIONS.tmp / (name + "-base")
        reference = OPTIONS.tmp / (name + "-reference")
        stage(row, original, tests=True)
        stage(row, reference, tests=True, reference=True)
        before = await verify_case(row, original)
        print(name, "base", before)
        after = await verify_case(row, reference)
        print(name, "reference", after)
        assert sorted(before["failed"]) == sorted(row["FAIL_TO_PASS"]), before
        assert not after["failed"], after
        results.append(
            {
                "id": name,
                "commit": row["base_commit"],
                "base": before,
                "reference": after,
                "fail_to_pass": len(row["FAIL_TO_PASS"]),
                "pass_to_pass": len(row["PASS_TO_PASS"]),
                "trials": [],
            }
        )
    if OPTIONS.model or OPTIONS.replay:
        for index in range(1, OPTIONS.attempts + 1):
            for row, case in zip(rows, results):
                case["trials"].append(await evaluate(row, index))
    return results


async def main():
    OPTIONS.out.mkdir(parents=True)
    if os.getenv("AGENTBOX_LAB_BACKEND", "containerd") == "containerd":
        OPTIONS.digest = json.loads(docker("cat", "/tmp/agentbox-oci/index.json"))["manifests"][0]["digest"]
    else:
        OPTIONS.digest = ""
    report = {
        "time": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "image_digest": OPTIONS.digest,
        "model": os.getenv("AGENTBOX_MODEL") if OPTIONS.model else None,
        "mcp_sha256": sha(Path("bin/agentbox-mcp").read_bytes()),
        "agentbox_sha256": sha(Path("bin/agentbox").read_bytes()),
    }
    if OPTIONS.flask:
        report["with_regressions"] = OPTIONS.with_regressions
        report["cases"] = await flask()
        trials = [t for case in report["cases"] for t in case["trials"]]
        report["resolved"] = sum(t["resolved"] for t in trials)
        report["attempted"] = len(trials)
    else:
        report["demo"] = await demo()
        report["review"] = await review_large_source()
    boxes = json.loads(docker("agentbox", "list"))
    assert boxes and all(
        b["state"] == "stopped" and b["network_policy"]["mode"] == "disabled" and b["credential_routes"] == []
        for b in boxes
    )
    report["released"] = len(boxes)
    (OPTIONS.out / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    print(f"{len(boxes)} sandboxes released, evidence in {OPTIONS.out}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("tmp", type=Path)
    parser.add_argument("container")
    parser.add_argument("--flask", action="store_true")
    parser.add_argument("--with-regressions", action="store_true")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--model", action="store_true")
    mode.add_argument("--replay", type=Path)
    parser.add_argument("--attempts", type=int, default=1, choices=range(1, 6))
    parser.add_argument("--cancel-rounds", type=int, default=1, choices=range(1, 51))
    OPTIONS = parser.parse_args()
    if (OPTIONS.replay or OPTIONS.with_regressions) and not OPTIONS.flask:
        parser.error("--replay and --with-regressions require --flask")
    if OPTIONS.model and any(
        not os.getenv(k) for k in ("AGENTBOX_MODEL_URL", "AGENTBOX_MODEL_KEY", "AGENTBOX_MODEL")
    ):
        parser.error("configure AGENTBOX_MODEL_URL, AGENTBOX_MODEL_KEY and AGENTBOX_MODEL")
    OPTIONS.out = Path("artifacts") / ("flask" if OPTIONS.flask else "coding") / OPTIONS.tmp.name
    print("Evidence:", OPTIONS.out)
    asyncio.run(main())
