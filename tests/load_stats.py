"""Offline statistics over completed, equally sized bursts."""

import math
import statistics


def percentiles(values):
    data = sorted(values)
    return {"p50": round(statistics.median(data), 2), "p95": data[math.ceil(0.95 * len(data)) - 1]}


def summarize(waves):
    samples = [s for w in waves for s in w["requests"]]
    fields = (
        "queue_ms",
        "network_ms",
        "image_ms",
        "snapshot_ms",
        "task_ms",
        "ready_ms",
        "create_ms",
        "first_exec_ms",
        "stop_ms",
        "peak_bytes",
    )
    stats = {name: percentiles([s.get(name, 0) for s in samples]) for name in fields}
    stats["success"] = len(samples)
    stats["activated_ms"] = percentiles([w["activated_ms"] for w in waves])
    stats["cycles_per_second"] = round(1000 * len(samples) / sum(w["cycle_ms"] for w in waves), 2)
    stats["lab_cpu_ms_per_request"] = round(sum(w["cpu_us"] for w in waves) / len(samples) / 1000, 2)
    if "resident_exec_ms" in waves[0]:
        stats["resident_exec_ms"] = percentiles([w["resident_exec_ms"] for w in waves])
    return stats
