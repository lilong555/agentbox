"""Build a self-contained report and README graphic from the checked-in samples."""

import json
from pathlib import Path
import statistics
import sys

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "tests"))
from recordings import rebuild, tool_stats  # noqa: E402

DATA = ROOT / "docs/evidence"
OUTPUT = ROOT / "artifacts"
PROFILES = ["native-1", "native-4", "overlayfs-1", "overlayfs-2", "overlayfs-4"]


def read(name):
    return json.loads((DATA / name).read_bytes())


def runtime(suffix):
    source = read(f"startup{suffix}.json")
    soak = read(f"soak{suffix}.json")["profiles"]["overlayfs-4"]["summary"]
    profiles = {}
    for key in PROFILES:
        profile = source["profiles"][key]
        warm = [check["warmup"]["requests"][0] for check in profile["checks"]]
        profiles[key] = {
            **profile["summary"],
            "bytes": int(statistics.median(x["snapshot_bytes"] for x in warm)),
            "inodes": int(statistics.median(x["snapshot_inodes"] for x in warm)),
        }
    return {"profiles": profiles, "resident": soak["resident_exec_ms"], "churn": soak["success"]}


def experiment(name):
    record = read(f"coding/{name}/report.json")
    replay = read(f"coding/{name}/replay.json")
    checked = {t["id"]: t["matches_recording"] for c in replay["cases"] for t in c["trials"]}
    trials = []
    for case in record["cases"]:
        for t in case["trials"]:
            trials.append(
                {
                    "case": case["id"].split("-")[-1],
                    "trial": t["id"].split("-")[-1],
                    "resolved": t["resolved"],
                    "replayed": checked[t["id"]],
                    "passed": t["grade"]["passed"],
                    "failed": t["grade"]["failed"],
                    "initial": case["base"]["failed"],
                    "patch": rebuild(name, case, t),
                    "sha256": t["patch_sha256"],
                    "commit": case["commit"],
                    "path": t["files"][0],
                    "calls": [[e["tool"], e.get("exit_code")] for e in t["trace"] if e["tool"] != "finish"],
                }
            )
    return {"model": record["model"], "trials": trials, "released": record["released"]}


def summary():
    trials = [
        t
        for mode in ("issue", "regression")
        for case in read(f"coding/{mode}/report.json")["cases"]
        for t in case["trials"]
    ]
    return {
        "commit": read("startup.json")["source_commit"],
        "ptrace": runtime(""),
        "kvm": runtime("-kvm"),
        "issue": experiment("issue"),
        "regression": experiment("regression"),
        "trial_stats": tool_stats(trials),
        "license": (DATA / "coding/FLASK-LICENSE.txt").read_text(encoding="utf-8"),
        "before": [row["response_ms"] for row in read("rollback-control.json")["trials"]],
        "after": [row["response_ms"] for row in read("rollback.json")["trials"]],
        "replacement": [row["replacement_ms"] for row in read("rollback.json")["trials"]],
        "admission": next(
            c for c in read("integration-overlayfs.json")["checks"] if c["name"] == "aggregate_admission"
        ),
    }


def svg(data):
    rows = data["ptrace"]["profiles"]
    top = max(s["first_exec_ms"]["p95"] for s in rows.values())
    bars = []
    for i, (key, row) in enumerate(rows.items()):
        label, workers = key.split("-")
        title = "OverlayFS" if label == "overlayfs" else "native"
        p50, p95 = (row["first_exec_ms"][p] for p in ("p50", "p95"))
        y = 104 + 46 * i
        bars.append(f"""  <g transform="translate(0,{y})">
    <text x="32" y="5">{title} · {workers} 路</text>
    <rect x="174" y="-10" width="{520 * p95 / top:.2f}" height="20" rx="3" fill="#b8d8da"/>
    <rect x="174" y="-10" width="{520 * p50 / top:.2f}" height="20" rx="3" fill="#086b70"/>
    <text x="790" y="5" class="n">{p50:,.2f}</text><text x="896" y="5" class="n">{p95:,.2f}</text>
  </g>""")
    return (
        """<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 928 350" width="928" height="350" role="img" aria-labelledby="title desc">
  <title id="title">创建请求发出至首条命令完成的延迟</title>
  <desc id="desc">同机对比不同快照后端及创建并行度，单位为毫秒。每批四个请求，每种配置一百二十次。</desc>
  <style>text{font:15px system-ui,'Microsoft YaHei',sans-serif;fill:#173241}.n{text-anchor:end;font-variant-numeric:tabular-nums}.title{font-size:20px;font-weight:700}.note{font-size:13px;fill:#526976}</style>
  <rect x=".5" y=".5" width="927" height="349" rx="14" fill="#fbfdfc" stroke="#ccdbde"/>
  <text x="32" y="37" class="title">首条命令完成时间</text>
  <text x="32" y="65" class="note">WSL2 · ptrace · 缓存镜像 · 每批 4 个请求 · 每种配置 120 次</text>
  <rect x="706" y="53" width="13" height="12" rx="2" fill="#086b70"/>
  <text x="790" y="64" class="n">P50 / ms</text>
  <rect x="812" y="53" width="13" height="12" rx="2" fill="#b8d8da"/>
  <text x="896" y="64" class="n">P95 / ms</text>
  <path d="M32 78H896M32 312H896" stroke="#d2e1e2"/>
"""
        + "\n".join(bars)
        + """
  <text x="32" y="336" class="note">包含创建、执行 /bin/true、读取退出事件与回收会话。沙箱销毁单独计时。</text>
</svg>
"""
    )


if __name__ == "__main__":
    data = summary()
    OUTPUT.mkdir(exist_ok=True)
    target = OUTPUT / "agentbox-report.html"
    template = Path(__file__).with_name("report.html.in").read_text(encoding="utf-8")
    payload = json.dumps(data, ensure_ascii=False, separators=(",", ":")).replace("<", "\\u003c")
    target.write_text(template.replace("__REPORT_DATA__", payload), encoding="utf-8", newline="\n")
    (OUTPUT / "startup.svg").write_text(svg(data), encoding="utf-8", newline="\n")
    print(target)
