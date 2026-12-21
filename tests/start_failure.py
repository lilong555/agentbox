"""Observe rollback after a created task fails to start its init process."""

import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import time

from integration import CTR, ROOT, UnixHTTP, api, assert_clean, execute, start_daemon

BASE = "/v1/sandboxes"
OUTPUT = Path("artifacts/rollback.json")


def post():
    client = UnixHTTP("agentbox", timeout=70)
    start = time.monotonic()
    try:
        client.request("POST", BASE, b'{"network_policy":{"mode":"disabled"}}')
        r = client.getresponse()
        body = json.loads(r.read())
        return r.status, body, round((time.monotonic() - start) * 1000, 2)
    finally:
        client.close()


def inspect(sid):
    info = api("GET", BASE + "/" + sid)
    listing = subprocess.check_output(CTR + ["tasks", "list"], text=True)
    status = next((line.split()[-1] for line in listing.splitlines() if sid in line), "absent")
    return {
        "manager": info["state"],
        "task": status,
        "netns": Path("/run/netns", "ab-" + sid).exists(),
        "workspace": str(ROOT / "sandboxes" / sid / "work") in Path("/proc/self/mountinfo").read_text(),
    }


def main():
    trials = int(os.environ.get("AGENTBOX_TRIALS", "3"))
    if trials < 1:
        raise ValueError("AGENTBOX_TRIALS must be positive")
    config = Path(os.environ["AGENTBOX_CONFIG"])
    cfg = json.loads(config.read_text())
    cfg.pop("create_concurrency", None)
    fixture = Path("/tmp/agentbox-bad-exec")
    cfg.update(max_sandboxes=1, executor=str(fixture))
    config.write_text(json.dumps(cfg))
    executable = Path("/usr/local/bin/agentbox")
    shutil.copy("/test-agentbox", executable)
    daemon = start_daemon()
    report = {
        "binary_sha256": hashlib.sha256(executable.read_bytes()).hexdigest(),
        "platform": cfg["platform"],
        "snapshotter": cfg["snapshotter"],
        "max_sandboxes": 1,
        "trials": [],
        "complete": False,
    }
    clean = False
    try:
        for _ in range(trials):
            fixture.write_bytes(b"invalid executable format\n")
            fixture.chmod(0o755)
            t = time.monotonic()
            status, body, failure_ms = post()
            assert status == 409 and "start failed" in body["error"], (status, body)
            failed = api("GET", BASE)[-1]
            sid = failed["id"]
            row = {"response_ms": failure_ms, "error": body["error"], "after_failure": inspect(sid)}
            report["trials"].append(row)
            # Restore a valid binary by atomic replacement before requesting a new sandbox.
            replacement = fixture.with_suffix(".next")
            shutil.copy(executable, replacement)
            replacement.replace(fixture)
            status, item, next_ms = post()
            row.update(replacement=status, replacement_ms=next_ms)
            if status == 429:
                row["observation"] = []
                # Cover an entire 45-second cleanup retry and the next watch tick.
                for elapsed in (2, 47):
                    time.sleep(max(0, failure_ms / 1000 + elapsed - (time.monotonic() - t)))
                    row["observation"].append(
                        dict(inspect(sid), elapsed_ms=round((time.monotonic() - t) * 1000))
                    )
                break
            assert status == 201, item
            assert_clean(sid)
            assert execute(item["id"], ["/bin/true"])[0]["code"] == 0
            api("DELETE", BASE + "/" + item["id"], status=204)
            assert_clean(item["id"])
            assert failed["state"] == "stopped" and failed["stop_reason"] == "create_failed"
            row["clean"] = True
        else:
            clean = True
        report["complete"] = True
        print(json.dumps(report))
    finally:
        OUTPUT.write_text(json.dumps(report, indent=2) + "\n")
        if clean:
            daemon.terminate()
        else:
            # Failed observations are confined to this single-use Docker lab.
            daemon.kill()
        daemon.wait(timeout=60)


if __name__ == "__main__":
    main()
