"""Recompute public results from the recorded samples. Standard library only."""

import json
from pathlib import Path

from load_stats import percentiles, summarize
from recordings import rebuild, tool_stats

EVIDENCE = Path(__file__).resolve().parents[1] / "docs/evidence"


def read(name):
    return json.loads((EVIDENCE / name).read_bytes())


def integrations():
    binary = read("integration.json")["binary_sha256"]
    reports = [
        ("integration.json", "ptrace", "native", 41),
        ("integration-overlayfs.json", "ptrace", "overlayfs", 41),
        ("integration-kvm.json", "kvm", "overlayfs", 41),
        ("integration-runsc.json", "ptrace", None, 31),
    ]
    for name, platform, storage, count in reports:
        result = read(name)
        assert (result["platform"], result["snapshotter"]) == (platform, storage)
        assert result["binary_sha256"] == binary
        checks = {r["name"]: r for r in result["checks"]}
        assert len(checks) == len(result["checks"]) == count
        assert checks["workspace_seed"]["before_first_session_only"]
        x = checks["aggregate_admission"]
        assert (
            x["accepted"] == 2
            and x["attempts"] == x["accepted"] + x["metrics"]["agentbox_admission_rejected_total"]
        )
        for key, value in x["budget"].items():
            assert x["metrics"]["agentbox_reserved_" + key] == value
        cleanup = checks["cleanup_retry_budget"]
        assert cleanup["admission_while_cleanup_failed"] == 429 and cleanup["replacement"] == 201
        assert cleanup["peer_exec"] and all(
            v == 0 for k, v in cleanup["after_cleanup"].items() if k.startswith("agentbox_reserved_")
        )
        if storage:
            assert checks["containerd_init_start_rollback"]["elapsed_ms"] > 0
            assert checks["cold_image_single_resolution"]["registry_head_requests"] == 1
        print(platform, storage or "direct runsc", count, "项验收")
    return binary


def workload(name, binary):
    data = read(name)
    assert data["complete"] and data["binary_sha256"] == binary
    assert data["platform"] == ("kvm" if "kvm" in name else "ptrace")
    resident = name.startswith("soak")
    expected = (
        {"overlayfs-4"} if resident else {"native-1", "native-4", "overlayfs-1", "overlayfs-2", "overlayfs-4"}
    )
    assert data["resident"] == resident and set(data["profiles"]) == expected
    assert data["wave_size"] == 4 and data["waves_per_profile"] == (80 if resident else 30)
    for profile, body in sorted(data["profiles"].items()):
        waves = body["waves"]
        assert len(waves) == data["waves_per_profile"]
        assert len(body["checks"]) == data["order"].count(profile) == (1 if resident else 3)
        for check in body["checks"]:
            assert check["clean"] and check["history"] <= 256
            assert check["warmup"]["requests"][0]["snapshot_inodes"] > 0
        for wave in waves:
            assert len(wave["requests"]) == data["wave_size"]
            assert wave["cycle_ms"] >= wave["activated_ms"] > 0
            assert ("resident_exec_ms" in wave) == resident
            for row in wave["requests"]:
                assert row["first_exec_ms"] >= row["create_ms"] > 0
                assert row["stop_ms"] > 0 and row["peak_bytes"] > 0
        summary = summarize(waves)
        assert summary == body["summary"], name + ": summary mismatch"
        line = f"{profile:12} n={summary['success']}  首条命令 P95 {summary['first_exec_ms']['p95']:.2f} ms  {summary['cycles_per_second']:.2f} 次/秒"
        if resident:
            line += f"  常驻命令 P95 {summary['resident_exec_ms']['p95']:.2f} ms"
        print(data["platform"], line)


def rollback(binary):
    baseline = read("rollback-control.json")
    current = read("rollback.json")
    assert baseline["complete"] and current["complete"]
    assert current["binary_sha256"] == binary
    assert current["max_sandboxes"] == baseline["max_sandboxes"] == 1
    assert len(baseline["trials"]) == 3 and len(current["trials"]) == 30
    for t in baseline["trials"]:
        last = t["observation"][-1]
        assert last["elapsed_ms"] >= 92000 and last["task"] == "STOPPED" and last["netns"]
        assert t["replacement"] == 429 and "deadline exceeded" in t["error"]
    for t in current["trials"]:
        assert t["replacement"] == 201 and t["clean"] and "exec format error" in t["error"]
        assert t["after_failure"] == {
            "manager": "stopped",
            "task": "absent",
            "netns": False,
            "workspace": False,
        }
    print(
        "单槽回滚",
        len(current["trials"]),
        "次恢复，毫秒",
        percentiles([t["response_ms"] for t in current["trials"]]),
    )


def control(binary):
    data = read("control-latency.json")
    assert data["release"]["binary_sha256"] == binary
    for key in ("baseline", "candidate", "release"):
        profile = data[key]
        assert profile["clean_batches"] == data["batches"]
        for condition in ("idle", "overlap"):
            results = profile[condition]
            samples = results["samples"]
            n = data["batches"] * data["pairs_per_batch"]
            assert all(len(entries) == n for entries in samples.values())
            for col, entries in samples.items():
                if col.endswith("_ms"):
                    assert percentiles(entries) == results["summary"][col], (key, col)
            assert samples["status_after_put"].count("403") == n
            assert samples["status_at_200ms"].count("403") == results["summary"]["denied_at_200ms"]
        print(key, "并发创建期间断网 P95", profile["overlap"]["summary"]["policy_ms"]["p95"], "ms")


def kvm_replay(data, mode, recorded):
    replay = data[mode]
    assert set(replay["trials"]) == set(recorded)
    runs = [v for case in replay["calibration"].values() for v in case.values()]
    for key, item in replay["trials"].items():
        trial = recorded[key]
        assert trial["patch_sha256"] == item["patch_sha256"]
        assert trial["grade"]["passed"] == item["passed"]
        assert sorted(trial["grade"]["failed"]) == sorted(item["failed"])
        runs.append(item["run_id"])
    assert len(runs) == len(set(runs)) == replay["released"] == 15
    example = data["example"]
    if example["group"] == mode:
        result = replay["trials"][example["id"]]
        checks = dict(example["results"])
        assert len(checks) == len(example["results"]) == 57
        assert sum(status == "passed" for status in checks.values()) == result["passed"]
        assert sorted(k for k, v in checks.items() if v == "failed") == sorted(result["failed"])
    return runs


def coding(binary):
    demo = read("coding/demo.json")
    assert demo["agentbox_sha256"] == binary
    assert demo["demo"]["exit_before"] == 1 and demo["demo"]["exit_after"] == 0
    cancellations = demo["demo"]["cancellation"]
    assert len({c["run_id"] for c in cancellations}) == len(cancellations) == 30
    print(
        "MCP 取消至资源检查完成，毫秒", percentiles([c["cancel_through_cleanup_ms"] for c in cancellations])
    )
    patches = set()
    run_ids = set()
    attempts = []
    kvm = read("coding/kvm.json")
    assert kvm["platform"] == "kvm" and kvm["example"]["group"] == "regression"
    review = kvm["coding"]["review"]
    assert review["lines"] == 17002 and review["check"]["exit_code"] == 0
    kvm_ids = []
    for mode in ("issue", "regression"):
        source = "coding/" + mode + "/"
        original, replay = (read(source + f + ".json") for f in ("report", "replay"))
        assert original["model"] and original.get("with_regressions", False) == (mode == "regression")
        assert replay["agentbox_sha256"] == binary and not replay["model"]
        assert replay["mcp_sha256"] == demo["mcp_sha256"]
        assert replay["with_regressions"] == (mode == "regression")
        cases = {c["id"]: c for c in original["cases"]}
        assert len(cases) == len(original["cases"]) == len(replay["cases"]) == 3
        assert sum(c["reference"]["passed"] for c in cases.values()) == 128
        for profile in (original, replay):
            ids = []
            assert {c["id"] for c in profile["cases"]} == set(cases)
            for case in profile["cases"]:
                original_case = cases[case["id"]]
                assert case["commit"] == original_case["commit"]
                assert len(case["base"]["failed"]) == case["fail_to_pass"]
                assert not case["reference"]["failed"]
                assert len(case["trials"]) == 3
                reports = [case["base"], case["reference"], *(t["grade"] for t in case["trials"])]
                for report in reports:
                    assert report["passed"] + len(report["failed"]) == original_case["reference"]["passed"]
                    ids.append(report["run_id"])
                for t in case["trials"]:
                    ids.extend(e["run_id"] for e in t["trace"] if e["tool"] == "run_command")
            assert len(set(ids)) == len(ids) == profile["released"] and run_ids.isdisjoint(ids)
            run_ids.update(ids)
        repeated = {t["id"]: t for c in replay["cases"] for t in c["trials"]}
        trials = [t for case in cases.values() for t in case["trials"]]
        attempts.extend(trials)
        assert set(repeated) == {t["id"] for t in trials}
        assert len(repeated) == len(trials) == original["attempted"] == replay["attempted"] == 9
        kvm_ids.extend(kvm_replay(kvm, mode, repeated))
        events = [e for t in trials for e in t["trace"] if e["tool"] != "finish"]
        assert all(e["status"] == "ok" for e in events)
        for case in cases.values():
            for trial in case["trials"]:
                patches.add(rebuild(mode, case, trial))
        for trial in trials:
            expected = trial["grade"]
            duplicate = repeated[trial["id"]]
            assert trial["state"] == "submitted" and duplicate["state"] == "replayed"
            assert trial["resolved"] == duplicate["resolved"] == (not expected["failed"])
            assert duplicate["matches_recording"] and trial["patch_sha256"] == duplicate["patch_sha256"]
            assert duplicate["grade"]["passed"] == expected["passed"]
            assert sorted(duplicate["grade"]["failed"]) == sorted(expected["failed"])
        solved = sum(t["resolved"] for t in trials)
        assert solved == original["resolved"] == replay["resolved"]
        print(mode, f"修复 {solved}/{len(trials)}，MCP 调用 {len(events)} 次，编辑重放 {len(repeated)} 份")
    assert len(set(kvm_ids)) == 30 and run_ids.isdisjoint(kvm_ids)
    print(f"离线重建 {len(attempts)} 份编辑记录，共 {len(patches)} 份不同补丁。ptrace 与 KVM 重放结果一致")
    stats = tool_stats(attempts)
    assert (stats["zero"], stats["rejected"]) == (14, 6)
    assert (stats["distinct_zero"], stats["distinct_rejected"]) == (13, 5)
    print(
        f"最后试跑退出码为 0 且验收失败 {stats['rejected']}/{stats['zero']}，"
        f"按补丁去重 {stats['distinct_rejected']}/{stats['distinct_zero']}"
    )
    for name, values in stats["wait_ms"].items():
        print(name, "调用耗时（毫秒）", values)


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Run without -O to enable evidence checks.")
    digest = integrations()
    for report in ("startup.json", "startup-kvm.json", "soak.json", "soak-kvm.json"):
        workload(report, digest)
    rollback(digest)
    control(digest)
    coding(digest)
    print("原始样本与汇总一致")
