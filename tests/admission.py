"""Verify aggregate capacity on a dedicated daemon, including a failed CNI DEL."""

import json
import os
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path


def run_admission_checks(start_daemon, api, connection, assert_clean, execute, wait_state):
    base = "/v1/sandboxes"
    config = Path(os.environ["AGENTBOX_CONFIG"])
    original = config.read_text()
    cfg = json.loads(original)
    cfg["max_reserved"] = {k: v * 2 for k, v in cfg["limits"].items()}
    config.write_text(json.dumps(cfg))
    workers = 24
    gate = threading.Barrier(workers)
    plugin = Path("/opt/cni/bin/ptp")
    saved = plugin.with_suffix(".admission-test")
    results = []

    def submit(_):
        client = connection("agentbox", timeout=60)
        try:
            gate.wait(timeout=10)
            client.request("POST", base, b'{"network_policy":{"mode":"disabled"}}')
            r = client.getresponse()
            body = json.load(r)
            assert r.status in (201, 429), (r.status, body)
            if r.status == 429:
                assert "memory_bytes" in body["error"], body
                return None
            return body["id"]
        finally:
            client.close()

    def metrics():
        values = {}
        for line in api("GET", "/metrics").splitlines():
            if line.startswith(("agentbox_reserved_", "agentbox_admission_")):
                k, v = line.split()
                values[k] = int(v)
        return values

    daemon = start_daemon()
    try:
        with ThreadPoolExecutor(max_workers=workers) as pool:
            ids = [sid for sid in pool.map(submit, range(workers)) if sid]
        assert len(set(ids)) == len(ids) == 2, ids
        usage = metrics()
        assert usage["agentbox_admission_rejected_total"] == workers - 2, usage
        assert usage["agentbox_reserved_sandboxes"] == 2
        for key, value in cfg["max_reserved"].items():
            assert usage["agentbox_reserved_" + key] == value
        results.append(
            {
                "name": "aggregate_admission",
                "attempts": workers,
                "accepted": len(ids),
                "metrics": usage,
                "budget": cfg["max_reserved"],
            }
        )
        first, peer = ids
        plugin.rename(saved)
        try:
            api("DELETE", f"{base}/{first}", status=409)
            wait_state(first, "cleanup_failed")
            assert metrics()["agentbox_reserved_sandboxes"] == 2
            api("POST", base, {}, 429)
            assert execute(peer, ["/bin/true"])[0]["code"] == 0
        finally:
            saved.rename(plugin)
        before = time.monotonic()
        wait_state(first, "stopped", timeout=30)
        recovered = round((time.monotonic() - before) * 1000, 2)
        assert_clean(first)
        assert metrics()["agentbox_reserved_sandboxes"] == 1
        for key, cpu, pids in [("cpu_millis", 1000, 64), ("pids", 100, 256)]:
            limits = {"memory_bytes": 256 << 20, "cpu_millis": cpu, "pids": pids}
            box = api("POST", base, {"limits": limits}, 201)
            small = {"memory_bytes": 128 << 20, "cpu_millis": 100, "pids": 64}
            rejection = api("POST", base, {"limits": small}, 429)
            assert key in rejection["error"], rejection
            api("DELETE", f"{base}/{box['id']}", status=204)
            assert_clean(box["id"])
            results.append({"name": "aggregate_limit_" + key, "rejection": rejection["error"]})
        replacement = api("POST", base, {"network_policy": {"mode": "disabled"}}, 201)
        assert metrics()["agentbox_reserved_sandboxes"] == 2
        for sid in (peer, replacement["id"]):
            api("DELETE", f"{base}/{sid}", status=204)
            assert_clean(sid)
        assert all(not v for k, v in metrics().items() if k.startswith("agentbox_reserved_"))
        results.append(
            {
                "name": "cleanup_retry_budget",
                "recovery_ms": recovered,
                "peer_exec": True,
                "admission_while_cleanup_failed": 429,
                "replacement": 201,
                "after_cleanup": metrics(),
            }
        )
    finally:
        daemon.terminate()
        daemon.wait(timeout=60)
        config.write_text(original)
    return results
