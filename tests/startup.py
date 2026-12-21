"""Paired snapshotter/concurrency trials inside an offline, disposable lab."""

import hashlib
import json
import os
import platform
import random
import subprocess
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from load_stats import summarize
from integration import CTR, ROOT, api, create, execute, start_daemon

BASE = "/v1/sandboxes"
CONFIG = Path(os.environ["AGENTBOX_CONFIG"])
IMAGE = json.loads(Path("/tmp/agentbox-oci/index.json").read_text())["manifests"][0]["digest"]
REPORT = Path("artifacts/startup.json")
CGROUP = Path("/sys/fs/cgroup")
BURST = int(os.getenv("AGENTBOX_BURST", "4"))
WAVES = int(os.getenv("AGENTBOX_WAVES", "30"))
SOAK = int(os.getenv("AGENTBOX_SOAK", "0"))
PROFILES = [("native", 1), ("native", 4), ("overlayfs", 1), ("overlayfs", 2), ("overlayfs", 4)]
REQUEST = {"network_policy": {"mode": "disabled"}, "credential_routes": [], "ttl_seconds": 120}


def command(*args):
    return subprocess.check_output(args, text=True).strip()


def ms(start):
    return round((time.monotonic() - start) * 1000, 2)


def cpu():
    return int(dict(line.split() for line in (CGROUP / "cpu.stat").read_text().splitlines())["usage_usec"])


def gauges():
    return {
        k: int(v)
        for k, v in (
            line.split()
            for line in api("GET", "/metrics").splitlines()
            if line.startswith(("agentbox_reserved_", "agentbox_create_"))
        )
    }


def verify_empty(snapshotter):
    assert all(v == 0 for k, v in gauges().items() if k != "agentbox_create_concurrency"), gauges()
    assert all(row["state"] == "stopped" for row in api("GET", BASE))
    assert not list((CGROUP / "agentbox").glob("*/memory.current")), "cgroup leaked"
    assert not list(Path("/run/netns").glob("ab-*")), "network namespace leaked"
    assert "table inet ab_" not in command("nft", "list", "tables"), "firewall leaked"
    assert str(ROOT / "sandboxes") not in Path("/proc/self/mountinfo").read_text(), "mount leaked"
    assert not list((ROOT / "runsc").rglob("*.state")), "runsc state leaked"
    assert not list((ROOT / "ipam/agentbox").glob("[0-9]*.*")), "IPAM lease leaked"
    for kind in ["containers", "tasks", "leases"]:
        listing = command(*CTR, kind, "list")
        assert len(listing.splitlines()) <= 1, (kind, listing)
    listing = command(*CTR, "snapshots", "--snapshotter", snapshotter, "list")
    assert "active" not in listing.lower() and "view" not in listing.lower(), listing


def stop(sid):
    start = time.monotonic()
    api("DELETE", BASE + "/" + sid, status=204)
    return ms(start)


def probe(sid):
    start = time.monotonic()
    event, _ = execute(sid, ["/bin/true"])
    assert event["code"] == 0 and event["reason"] == "exited", event
    return ms(start)


def launch(barrier):
    barrier.wait(timeout=10)
    start = time.monotonic()
    box = api("POST", BASE, REQUEST, 201)
    created = ms(start)
    sid = box["id"]
    probe(sid)
    first = ms(start)
    peak = int((CGROUP / "agentbox" / sid / "memory.peak").read_text())
    assert box["state"] == "running" and box["network_policy"]["mode"] == "disabled"
    assert box["image_digest"] == IMAGE
    return sid, {"create_ms": created, "first_exec_ms": first, **box["startup"], "peak_bytes": peak}


def wave(pool, width, resident, measure_snapshot=None):
    ready = threading.Barrier(width + 1)
    jobs = [pool.submit(launch, ready) for _ in range(width)]
    before = cpu()
    start = time.monotonic()
    ready.wait(timeout=10)
    ping = pool.submit(probe, resident) if resident else None
    pairs = [j.result() for j in jobs]
    activated = ms(start)
    ids, samples = zip(*pairs)
    assert len(set(ids)) == width
    assert gauges()["agentbox_reserved_sandboxes"] == width + int(bool(resident))
    if measure_snapshot:
        listing = command(*CTR, "snapshots", "--snapshotter", measure_snapshot, "usage", "-b", ids[0])
        key, size, inodes = listing.splitlines()[-1].split()
        assert key == ids[0]
        samples[0].update(snapshot_bytes=int(size), snapshot_inodes=int(inodes))
    for sample, elapsed in zip(samples, pool.map(stop, ids)):
        sample["stop_ms"] = elapsed
    elapsed = ms(start)
    row = {"requests": samples, "activated_ms": activated, "cycle_ms": elapsed, "cpu_us": cpu() - before}
    if ping:
        row["resident_exec_ms"] = ping.result()
    return row


def run_profile(result, snapshotter, creators, count, block):
    cfg = json.loads(CONFIG.read_text())
    cfg.update(snapshotter=snapshotter, create_concurrency=creators)
    CONFIG.write_text(json.dumps(cfg))
    daemon = start_daemon()
    key = f"{snapshotter}-{creators}"
    profile = result["profiles"].setdefault(key, {"waves": [], "checks": []})
    check = {"block": block}
    profile["checks"].append(check)
    try:
        with ThreadPoolExecutor(max_workers=BURST + 1) as pool:
            check["warmup"] = wave(pool, 1, None, snapshotter)
            resident = create(ttl_seconds=3600, network_policy={"mode": "disabled"}) if SOAK else None
            check["fd_before"] = len(list(Path(f"/proc/{daemon.pid}/fd").iterdir()))
            for _ in range(count):
                profile["waves"].append(wave(pool, BURST, resident))
            if resident:
                stop(resident)
            verify_empty(snapshotter)
            check["clean"] = True
            check["fd_after"] = len(list(Path(f"/proc/{daemon.pid}/fd").iterdir()))
            check["history"] = len(api("GET", BASE))
            assert check["history"] <= 256
            profile["summary"] = summarize(profile["waves"])
            print(key, json.dumps(profile["summary"]), flush=True)
    finally:
        daemon.terminate()
        daemon.wait(timeout=60)
        assert daemon.returncode == 0


def main():
    if not 1 <= BURST <= 8 or not 1 <= WAVES <= 500 or not 0 <= SOAK <= 500 or (SOAK and BURST > 7):
        raise ValueError("burst 1..8 (soak up to 7), waves 1..500, soak 0..500")
    # Both snapshotters use the same image, disk, kernel and daemon binary.
    if not SOAK:
        subprocess.run(
            CTR + ["images", "import", "--local", "--snapshotter", "native", "/tmp/agentbox-image.tar"],
            check=True,
        )
    result = {
        "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "platform": json.loads(CONFIG.read_text())["platform"],
        "kernel": platform.release(),
        "cpu_count": os.cpu_count(),
        "memory_kib": int(Path("/proc/meminfo").read_text().split()[1]),
        "containerd": command("containerd", "--version"),
        "runsc": command("/opt/gvisor/runsc", "--version"),
        "binary_sha256": hashlib.sha256(Path("/usr/local/bin/agentbox").read_bytes()).hexdigest(),
        "image_digest": IMAGE,
        "backing": command("stat", "-f", "-c", "%T", "/var/lib/agentbox-containerd"),
        "wave_size": BURST,
        "waves_per_profile": SOAK or WAVES,
        "resident": bool(SOAK),
        "order": [],
        "profiles": {},
        "complete": False,
    }
    rng = random.Random(42)
    blocks = 1 if SOAK else min(3, WAVES)
    try:
        for block in range(blocks):
            profiles = [("overlayfs", 4)] if SOAK else PROFILES.copy()
            rng.shuffle(profiles)
            for snapshotter, creators in profiles:
                result["order"].append(f"{snapshotter}-{creators}")
                n = SOAK or WAVES // blocks + int(block < WAVES % blocks)
                run_profile(result, snapshotter, creators, n, block)
                REPORT.write_text(json.dumps(result))
        result["complete"] = True
    except Exception as err:
        result["error"] = str(err)[:250]
        raise
    finally:
        REPORT.write_text(json.dumps(result, separators=(",", ":")) + "\n")


if __name__ == "__main__":
    main()
