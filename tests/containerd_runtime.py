"""Image, task, shim and recovery checks on the isolated containerd daemon."""
from concurrent.futures import ThreadPoolExecutor
import os
import signal
import subprocess
import time
from pathlib import Path


def run_containerd_checks(api, create, py, assert_clean, ctr, wait_state):
    results = []
    image = "new.example.org/agentbox-lab:latest"
    parallel = int(os.environ.get("AGENTBOX_LAB_CREATORS", "1"))
    heads = Path("/tmp/agentbox-registry-heads")
    heads.unlink(missing_ok=True)

    def cold_start(_):
        before = time.monotonic()
        sid = create(image=image)
        return sid, time.monotonic() - before

    with ThreadPoolExecutor(max_workers=3) as pool:
        cold = list(pool.map(cold_start, range(3)))
    assert len({box for box, _ in cold}) == 3
    sid, first = cold[0]
    info = api("GET", f"/v1/sandboxes/{sid}")
    assert info["image"] == image and info["image_digest"].startswith("sha256:"), info
    for box, _ in cold[1:]:
        assert api("GET", f"/v1/sandboxes/{box}")["image_digest"] == info["image_digest"]
        api("DELETE", f"/v1/sandboxes/{box}", status=204)
        assert_clean(box)
    assert heads.read_text().splitlines() == ["resolve"]
    results.append({"name": "cold_image_single_resolution", "requests": len(cold),
                    "create_concurrency": parallel, "registry_head_requests": 1})
    event, output = py(sid, "assert open('/opt/agentbox-registry-marker').read().strip()=='downloaded through containerd Pull';import sys;print(sys.version)")
    assert event["code"] == 0, (event, output)
    api("DELETE", f"/v1/sandboxes/{sid}", status=204)
    assert_clean(sid)
    marker = Path("/tmp/agentbox-registry-disabled")
    marker.touch()
    try:
        before = time.monotonic()
        sid = create(image=image)
        cached = time.monotonic()-before
    finally:
        marker.unlink()
    results.append({"name": "containerd_image_pull_and_cache", "image": image,
                    "image_digest": info["image_digest"], "first_create_seconds": first,
                    "cached_create_seconds": cached, "cached_create_with_registry_disabled": True})

    event, output = py(sid, "open('/work/preserved','w').write('alive')")
    assert event["code"] == 0, output
    # A registry response is held open while a second sandbox is controlled.
    paused = Path("/tmp/paused-pull")
    with ThreadPoolExecutor(max_workers=4) as pool:
        pending = pool.submit(api, "POST", "/v1/sandboxes", {"image": "new.example.org/paused:latest"}, 409)
        try:
            for _ in range(150):
                if paused.exists():
                    break
                time.sleep(.02)
            assert paused.exists(), "registry fixture did not receive the pull"
            boxes = api("GET", "/v1/sandboxes")
            creating, = [box for box in boxes if box["state"] == "creating"]
            api("PUT", f"/v1/sandboxes/{sid}/network-policy", {"mode": "disabled"})
            assert py(sid, "print(42)")[1].strip() == "42"
            if parallel > 1:
                peer = create(image=image)
                assert py(peer, "print(43)")[1].strip() == "43"
                api("DELETE", "/v1/sandboxes/" + peer, status=204)
                assert_clean(peer)
                results.append({"name": "cached_create_during_stalled_pull"})
            assert not pending.done()
            stops = [pool.submit(api, "DELETE", "/v1/sandboxes/" + creating["id"], status=204) for _ in range(3)]
            for stop in stops:
                stop.result(timeout=5)
            pending.result(timeout=5)
        finally:
            paused.unlink(missing_ok=True)
    assert_clean(creating["id"])
    results.append({"name": "concurrent_create_stop", "concurrent_stops": 3})

    old_pid = int(Path("/tmp/agentbox-containerd.pid").read_text())
    os.kill(old_pid, signal.SIGTERM)
    for _ in range(100):
        try:
            stat = Path(f"/proc/{old_pid}/stat").read_text()
        except FileNotFoundError:
            break
        if stat.split()[2] == "Z":
            break
        time.sleep(.05)
    event, output = py(sid, "assert open('/work/preserved').read()=='alive';print('executor reachable during containerd outage')")
    assert event["code"] == 0, (event, output)
    log = open("artifacts/containerd.log", "ab", buffering=0)
    daemon = subprocess.Popen(["containerd", "--config", "deploy/containerd-lab.toml"], stdout=log, stderr=log)
    log.close()
    Path("/tmp/agentbox-containerd.pid").write_text(str(daemon.pid))
    for _ in range(100):
        ready = subprocess.run(ctr + ["tasks", "list"], capture_output=True, text=True)
        if ready.returncode == 0 and sid in ready.stdout:
            break
        time.sleep(.1)
    else:
        raise AssertionError("containerd failed to reattach task")
    time.sleep(1)
    assert api("GET", f"/v1/sandboxes/{sid}")["state"] == "running"
    stats = api("GET", f"/v1/sandboxes/{sid}/stats")
    assert stats["sentry"]["source"] == "runsc-shim", stats
    results.append({"name": "containerd_restart_reattach", "executor_during_outage": True, "sentry_stats_after_restart": True})
    subprocess.run(ctr + ["tasks", "kill", "--signal", "SIGKILL", sid], check=True)
    state = wait_state(sid, "stopped")
    assert state["stop_reason"] == "runtime_exit", state
    assert_clean(sid)
    results.append({"name": "containerd_task_exit", "stop_reason": state["stop_reason"]})

    binary = Path("/opt/gvisor/runsc")
    binary.rename(binary.with_suffix(".saved"))
    try:
        api("POST", "/v1/sandboxes", {}, status=409)
    finally:
        binary.with_suffix(".saved").rename(binary)
    state = api("GET", "/v1/sandboxes")[-1]
    wait_state(state["id"], "stopped")
    assert_clean(state["id"])
    results.append({"name": "containerd_partial_task_rollback", "container_snapshot_lease_reclaimed": True})

    # NewTask succeeds, but loading an invalid init executable fails in Start.
    # This exercises a different shim state from a missing runsc binary.
    executor = Path("/usr/local/bin/agentbox")
    backup = executor.with_suffix(".saved")
    executor.rename(backup)
    try:
        executor.write_bytes(b"invalid executable format\n")
        executor.chmod(0o755)
        start = time.monotonic()
        failure = api("POST", "/v1/sandboxes", {}, status=409)
        elapsed = time.monotonic() - start
    finally:
        backup.replace(executor)
    assert "exec format error" in failure["error"] and "deadline exceeded" not in failure["error"], failure
    failed = api("GET", "/v1/sandboxes")[-1]
    assert failed["state"] == "stopped" and failed["stop_reason"] == "create_failed", failed
    assert_clean(failed["id"])
    results.append({"name": "containerd_init_start_rollback", "elapsed_ms": round(1000 * elapsed, 2)})

    api("POST", "/v1/sandboxes", {"image":"new.example.org/missing:latest"}, status=409)
    failed = api("GET", "/v1/sandboxes")[-1]
    wait_state(failed["id"], "stopped")
    assert_clean(failed["id"])
    results.append({"name": "containerd_pull_failure_rollback", "state": "stopped"})
    return results
