"""Pinned sources, tests and offline dependencies for the Flask task subset."""

import argparse
import hashlib
import io
import json
from pathlib import Path, PurePosixPath
import subprocess
import tarfile
import urllib.request
import zipfile
from concurrent.futures import ThreadPoolExecutor

LOCK = json.loads(Path(__file__).with_name("flask.lock.json").read_bytes())
CACHE = Path(".cache/coding")
GUEST = Path("/var/lib/agentbox/rootfs/opt/agentbox-python")


def sha(data):
    return hashlib.sha256(data).hexdigest()


def resources():
    yield "test.parquet", LOCK["dataset"]
    for name, entry in LOCK["flask"].items():
        yield (
            name + ".tar.gz",
            dict(entry, url="https://codeload.github.com/pallets/flask/tar.gz/" + entry["commit"]),
        )
    for wheel in LOCK["wheels"]:
        yield wheel["url"].split("/")[-1], wheel


def checked(name, entry, directory=CACHE):
    data = (directory / name).read_bytes()
    if sha(data) != entry["sha256"]:
        raise ValueError(f"unexpected digest: {name}")
    return data


def download(item):
    name, entry = item
    dest = CACHE / name
    if dest.exists():
        checked(name, entry)
        return
    request = urllib.request.Request(entry["url"], headers={"User-Agent": "AgentBox-lab/1"})
    with urllib.request.urlopen(request, timeout=90) as response:
        data = response.read(8 << 20)
    if sha(data) != entry["sha256"]:
        raise ValueError(f"download failed integrity check: {name}")
    dest.write_bytes(data)


def install():
    # The isolated lab has no external network. Keep both Werkzeug builds
    # out of the default sys.path and select one explicitly for each task.
    for name, entry in resources():
        if not name.endswith(".whl"):
            continue
        data = checked(name, entry, Path("/wheels"))
        target = name.split("-")[1] if name.lower().startswith("werkzeug-") else "common"
        with zipfile.ZipFile(io.BytesIO(data)) as archive:
            archive.extractall(GUEST / target)


def dataset():
    import duckdb

    checked("test.parquet", LOCK["dataset"])
    query = duckdb.sql(
        "SELECT * FROM read_parquet(?) WHERE repo = 'pallets/flask' ORDER BY instance_id",
        params=[str(CACHE / "test.parquet")],
    )
    rows = [dict(zip(query.columns, row)) for row in query.fetchall()]
    assert [r["instance_id"] for r in rows] == list(LOCK["flask"])
    for row in rows:
        fixture = LOCK["flask"][row["instance_id"]]
        assert row["base_commit"] == fixture["commit"]
        row["pythonpath"] = (
            "/work/src:/opt/agentbox-python/" + fixture["werkzeug"] + ":/opt/agentbox-python/common"
        )
    return rows


def stage(row, root, *, tests=False, reference=False):
    """Extract only pinned source and test files. Only dataset patches reach git."""
    name = row["instance_id"]
    data = checked(name + ".tar.gz", LOCK["flask"][name])
    root.mkdir(parents=True)
    with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as archive:
        for item in archive:
            path = PurePosixPath(item.name)
            if not item.isfile() or len(path.parts) < 3 or path.parts[1] not in {"src", "tests"}:
                continue
            if path.parts[0] != "flask-" + row["base_commit"] or ".." in path.parts:
                raise ValueError("unexpected archive structure")
            dest = root.joinpath(*path.parts[1:])
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.write_bytes(archive.extractfile(item).read())
    source = LOCK["flask"][name]["source"]
    checked(source["path"], source, root)
    for patch in (row["test_patch"] if tests else "", row["patch"] if reference else ""):
        if patch:
            subprocess.run(
                ["git", "apply", "--no-index", "--whitespace=nowarn", "-"],
                cwd=root,
                input=patch.encode(),
                check=True,
            )


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=("download", "install"))
    if parser.parse_args().mode == "install":
        install()
    else:
        CACHE.mkdir(parents=True, exist_ok=True)
        with ThreadPoolExecutor(max_workers=4) as pool:
            list(pool.map(download, resources()))
        print("Flask tasks:", [row["instance_id"] for row in dataset()])
