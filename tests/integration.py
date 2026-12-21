#!/usr/bin/env python3
"""Real runsc acceptance suite. Run inside the dedicated lab container."""
import base64
import http.client
import json
import os
import socket
import struct
import subprocess
import statistics
import hashlib
import time
import traceback
from pathlib import Path
from network_policy import run_network_policy_checks
from containerd_runtime import run_containerd_checks
from admission import run_admission_checks

SOCKET = "/run/agentbox/api.sock"
ROOT = Path("/var/lib/agentbox")
BACKEND = os.environ.get("AGENTBOX_LAB_BACKEND", "containerd")
SNAPSHOTTER = os.environ.get("AGENTBOX_LAB_SNAPSHOTTER", "native")
CTR = ["ctr", "--address", "/run/agentbox-containerd/containerd.sock", "--namespace", "agentbox"]

class UnixHTTP(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(SOCKET)

def api(method, path, body=None, status=200):
    c = UnixHTTP("agentbox", timeout=65)
    try:
        c.request(method, path, None if body is None else json.dumps(body),
                  {"Content-Type": "application/json"})
        r = c.getresponse()
        data = r.read()
        assert r.status == status, (method, path, r.status, data.decode(errors="replace"))
        if not data:
            return None
        return json.loads(data) if "application/json" in r.getheader("Content-Type", "") else data.decode()
    finally:
        c.close()

def start_daemon():
    log = open("artifacts/daemon.log", "ab", buffering=0)
    p = subprocess.Popen(["agentbox", "serve", "--config", os.environ["AGENTBOX_CONFIG"]],
                         stdout=log, stderr=log)
    log.close()
    for _ in range(100):
        if p.poll() is not None:
            raise RuntimeError(Path("artifacts/daemon.log").read_text())
        try:
            api("GET", "/health")
            # A prior daemon's socket can briefly coexist with a new process.
            if Path(SOCKET).stat().st_mtime > time.time() - 5:
                return p
        except (OSError, http.client.HTTPException):
            time.sleep(.1)
    raise TimeoutError("daemon startup")

def create(**kw):
    return api("POST", "/v1/sandboxes", kw, 201)["id"]

def execute(sid, args, timeout_ms=10000, pty=False):
    path = f"/v1/sandboxes/{sid}/sessions"
    session = api("POST", path, {"args": args, "timeout_ms": timeout_ms, "pty": pty}, 201)
    c = UnixHTTP("agentbox", timeout=timeout_ms / 1000 + 10)
    c.request("GET", path + "/" + session["id"] + "/events")
    r = c.getresponse()
    assert r.status == 200
    events = [json.loads(line) for line in r if line.strip()]
    c.close()
    out = b"".join(base64.b64decode(e["data"]) for e in events if e["type"] == "output")
    exits = [e for e in events if e["type"] == "exit"]
    assert len(exits) == 1, events
    api("DELETE", path + "/" + session["id"], status=204)
    return exits[0], out.decode(errors="replace")

def py(sid, code, **kw):
    return execute(sid, ["/usr/local/bin/python3", "-c", code], **kw)

class WS:
    """Small RFC 6455 test client; frames are always masked on the client side."""
    def __init__(self, path):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(15)
        self.sock.connect(SOCKET)
        key = base64.b64encode(os.urandom(16)).decode()
        self.sock.sendall((f"GET {path} HTTP/1.1\r\nHost: agentbox\r\n"
                           "Upgrade: websocket\r\nConnection: Upgrade\r\n"
                           f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n").encode())
        self.reader = self.sock.makefile("rb")
        assert b"101" in self.reader.readline()
        while self.reader.readline() != b"\r\n":
            pass
    def send(self, value, opcode=1):
        data = json.dumps(value).encode() if opcode == 1 else value
        n = len(data)
        assert n < 65536
        head = bytes([128 | opcode, 128 | n]) if n < 126 else bytes([128 | opcode, 254]) + struct.pack("!H", n)
        mask = os.urandom(4)
        self.sock.sendall(head + mask + bytes(c ^ mask[i % 4] for i, c in enumerate(data)))
    def recv(self):
        while True:
            head = self.reader.read(2)
            assert len(head) == 2, "WebSocket closed before exit"
            opcode, n = head[0] & 15, head[1] & 127
            if n == 126:
                n = struct.unpack("!H", self.reader.read(2))[0]
            elif n == 127:
                n = struct.unpack("!Q", self.reader.read(8))[0]
            assert n <= 1 << 20
            data = self.reader.read(n)
            if opcode == 9:
                self.send(data, 10)
                continue
            assert opcode == 1, (opcode, data)
            return json.loads(data)
    def close(self):
        self.reader.close()
        self.sock.close()

def wait_state(sid, target, timeout=15):
    until = time.monotonic() + timeout
    while time.monotonic() < until:
        state = api("GET", f"/v1/sandboxes/{sid}")
        if state["state"] == target:
            return state
        time.sleep(.15)
    raise AssertionError(state)

def assert_clean(sid):
    assert not Path("/sys/fs/cgroup/agentbox", sid).exists(), "cgroup leaked"
    assert not Path("/run/netns/ab-" + sid).exists(), "network namespace leaked"
    nft = subprocess.run(["nft", "list", "tables"], capture_output=True, text=True, check=True).stdout
    assert "ab_" + sid not in nft, "firewall leaked"
    mounts = Path("/proc/self/mountinfo").read_text()
    assert str(ROOT / "sandboxes" / sid / "work") not in mounts, "workspace mount leaked"
    assert not list((ROOT / "runsc").glob(sid + "*.state")), "runsc state leaked"
    if BACKEND == "containerd":
        for kind in ["containers", "tasks", "leases"]:
            listing = subprocess.check_output(CTR + [kind, "list"], text=True)
            assert sid not in listing, (kind, listing)
        listing = subprocess.check_output(CTR + ["snapshots", "--snapshotter", SNAPSHOTTER, "list"], text=True)
        assert sid not in listing, ("snapshot", listing)
    for lease in (ROOT / "ipam" / "agentbox").glob("*"):
        if lease.is_file():
            assert sid not in lease.read_text(errors="replace"), "IPAM lease leaked"

def main():
    Path("artifacts").mkdir(exist_ok=True)
    results = []
    daemon = None
    try:
        daemon = start_daemon()
        before = time.monotonic()
        sid = create()
        results.append({"name": "sandbox_create", "seconds": time.monotonic()-before, "id": sid})
        seed_path = f"/v1/sandboxes/{sid}/workspace"
        files = {"files": [{"path": "src/a.py", "data": base64.b64encode(b"print('seeded')").decode()}]}
        api("POST", seed_path, {"files": [{"path": "../private", "data": "YQ=="}]}, 400)
        api("POST", seed_path, files, 204)
        api("POST", seed_path, files, 409)
        if BACKEND == "containerd":
            info = api("GET", f"/v1/sandboxes/{sid}")
            assert info["runtime_backend"] == "containerd" and info["image_digest"].startswith("sha256:"), info
            runtime_info = json.loads(subprocess.check_output(CTR + ["containers", "info", sid], text=True))
            assert runtime_info["Runtime"]["Name"] == "io.containerd.runsc.v1", runtime_info
            cg = Path("/sys/fs/cgroup/agentbox") / sid
            assert (cg/"memory.max").read_text().strip() == "536870912"
            assert (cg/"memory.swap.max").read_text().strip() == "0"
            assert (cg/"memory.oom.group").read_text().strip() == "1"
            assert (cg/"pids.max").read_text().strip() == "256"
            assert (cg/"cpu.max").read_text().strip() == "100000 100000"
            results.append({"name": "containerd_task_and_oci_resources", "runtime": runtime_info["Runtime"]["Name"], "image_digest": info["image_digest"]})
        e, out = execute(sid, ["/bin/sh", "-c", "id; uname -a; echo hello-agentbox; echo stderr >&2"])
        assert e["code"] == 0 and "hello-agentbox" in out and "uid=10001" in out, (e, out)
        results.append({"name": "isolated_execution", "output": out})
        e, output = execute(sid, ["/usr/local/bin/python3", "src/a.py"])
        assert e["code"] == 0 and output.strip() == "seeded", (e, output)
        api("POST", seed_path, files, 409)
        results.append({"name": "workspace_seed", "before_first_session_only": True, "file": "src/a.py"})
        st = api("GET", f"/v1/sandboxes/{sid}/stats")
        assert st["host"]["memory_current_bytes"] > 0 and "sentry" in st, st
        results.append({"name": "dual_stats", "stats": st})

        # Code has no access to control sockets, host environment or root writes.
        e, out = py(sid, """
import os, socket
assert os.geteuid() != 0
assert 'AGENTBOX_TEST_SECRET' not in os.environ
assert not os.path.exists('/var/run/docker.sock')
for path in ['/etc/agentbox-test', '/run/agentbox/executor.sock']:
    try:
        if path.endswith('.sock'):
            socket.socket(socket.AF_UNIX).connect(path)
        else:
            open(path, 'w')
    except (PermissionError, OSError):
        pass
    else:
        raise AssertionError(path)
assert 'CapEff:\\t0000000000000000' in open('/proc/self/status').read()
print('identity/filesystem/control isolation passed')
""")
        assert e["code"] == 0, (e, out)
        results.append({"name": "identity_and_control_isolation", "output": out})

        e, out = py(sid, """
import os, socket, ssl, urllib.request, urllib.error
from urllib.parse import urlsplit
proxy=urlsplit(os.environ['HTTP_PROXY'])
for host,port in [('1.1.1.1',443), ('169.254.169.254',80), (proxy.hostname,22)]:
    try:
        socket.create_connection((host,port), .5)
    except OSError:
        pass
    else:
        raise AssertionError((host,port))
for url in ['http://example.org/', 'http://127.0.0.1/', 'http://169.254.169.254/', 'http://example.com:1234/']:
    try:
        urllib.request.urlopen(url,timeout=5)
    except urllib.error.HTTPError as e:
        assert e.code == 403, (url,e.code)
    else:
        raise AssertionError(url)
print('direct access and forbidden proxy targets blocked')
for url in ['http://example.com/', 'https://example.com/']:
    response=urllib.request.urlopen(url,timeout=20)
    assert response.status == 200
    print(url,response.status)
for url in ['http://private.example.com/', 'http://example.com/redirect']:
    try:
        urllib.request.urlopen(url,timeout=5)
    except urllib.error.HTTPError as e:
        assert e.code == 403, (url,e.code)
    else:
        raise AssertionError(url)
req=urllib.request.Request('http://broker.agentbox/test', data=b'{}', headers={'Content-Type':'application/json'})
response=urllib.request.urlopen(req,timeout=10)
assert response.read() == b'credential accepted'
assert 'AGENTBOX_TEST_SECRET' not in os.environ
print('DNS policy, redirect policy, credential broker passed')
# A CONNECT request for an allowed name must carry matching TLS SNI.
conn=socket.create_connection((proxy.hostname,proxy.port),3)
conn.sendall(b'CONNECT example.com:443 HTTP/1.1\\r\\nHost: example.com:443\\r\\n\\r\\n')
head=b''
while b'\\r\\n\\r\\n' not in head: head+=conn.recv(1)
assert b'200' in head
try:
    ssl.create_default_context().wrap_socket(conn,server_hostname='api.example.com')
except (ssl.SSLError,OSError):
    pass
else:
    raise AssertionError('SNI mismatch accepted')
print('CONNECT SNI mismatch blocked')
""", timeout_ms=60000)
        assert e["code"] == 0, (e, out)
        results.append({"name": "network_enforcement", "output": out})

        # Slow and disconnected clients retain a bounded history with sequence cursors.
        path = f"/v1/sandboxes/{sid}/sessions"
        sess = api("POST", path, {"args": ["/bin/sh"], "pty": True, "timeout_ms": 30000}, 201)
        session_path = path + "/" + sess["id"]
        ws = WS(session_path + "/ws")
        ws.send({"type": "stdin", "data": base64.b64encode(b"export VALUE=42; cd /tmp; echo READY\n").decode()})
        text, cursor = "", 0
        while "READY\r\n" not in text:
            event = ws.recv()
            cursor = event.get("seq", cursor)
            text += base64.b64decode(event.get("data", "")).decode(errors="replace")
        ws.close()
        ws = WS(session_path + f"/ws?after={cursor}")
        ws.send({"type": "resize", "rows": 37, "cols": 111})
        ws.send({"type": "stdin", "data": base64.b64encode(b"echo value:$VALUE; pwd; stty size; exit\n").decode()})
        text = ""
        while True:
            event = ws.recv()
            text += base64.b64decode(event.get("data", "")).decode(errors="replace")
            if event["type"] == "exit":
                assert event["code"] == 0
                break
        ws.close()
        assert "value:42" in text and "/tmp" in text and "37 111" in text, text
        api("DELETE", session_path, status=204)
        results.append({"name": "pty_reconnect_resize", "output": text})

        e, out = execute(sid, ["/bin/sh", "-c", "trap '' TERM; sleep 60 & wait"], timeout_ms=150)
        assert e["reason"] == "timeout" and e["code"] != 0, e
        results.append({"name": "timeout_process_group", "exit": e})

        # Detached descendants have a different session ID, but retain their UID.
        e, out = py(sid, """
import os,time
p=os.fork()
if p==0:
    os.setsid()
    open('/work/escaped.pid','w').write(str(os.getpid()))
    while True: time.sleep(1)
time.sleep(.1)
""")
        e, out = py(sid, """
import os
pid=int(open('/work/escaped.pid').read())
assert not os.path.exists('/proc/%d'%pid), open('/proc/%d/status'%pid).read()
print('setsid descendant reclaimed')
""")
        assert e["code"] == 0, (e, out)
        results.append({"name": "detached_descendant_cleanup", "output": out})

        e, out = execute(sid, ["/bin/sh", "-c", "yes flood"], timeout_ms=10000)
        assert e["reason"] == "output_limit", e
        results.append({"name": "bounded_output", "reason": e["reason"]})

        # Repeated calls and an ordinary runsc exec baseline share one sandbox.
        durations = []
        fd_before = len(list(Path(f"/proc/{daemon.pid}/fd").iterdir()))
        for _ in range(30):
            t = time.monotonic()
            e, _ = execute(sid, ["/bin/true"])
            assert e["code"] == 0
            durations.append((time.monotonic()-t)*1000)
        fd_after = len(list(Path(f"/proc/{daemon.pid}/fd").iterdir()))
        assert fd_after <= fd_before + 4, (fd_before, fd_after)
        direct = []
        for _ in range(10):
            t = time.monotonic()
            if BACKEND == "containerd":
                command = CTR + ["tasks", "exec", "--exec-id", "baseline", sid, "/bin/true"]
            else:
                command = ["/opt/gvisor/runsc", "--root=/var/lib/agentbox/runsc", "exec", sid, "/bin/true"]
            subprocess.run(command, check=True, capture_output=True)
            direct.append((time.monotonic()-t)*1000)
        results.append({"name": "repeated_calls", "calls": 30, "daemon_fd_before": fd_before,
                        "daemon_fd_after": fd_after, "executor_ms": durations,
                        "executor_p50_ms": statistics.median(durations),
                        "runtime_exec_command": "ctr tasks exec" if BACKEND == "containerd" else "runsc exec",
                        "runtime_exec_ms": direct, "runtime_exec_p50_ms": statistics.median(direct)})

        sess = api("POST", path, {"args": ["/bin/sh"], "pty": True, "timeout_ms": 30000}, 201)
        shell_path = path + "/" + sess["id"]
        ws = WS(shell_path + "/ws")
        samples = []
        for i in range(30):
            marker = f"AB_DONE_{i}"
            # Split the marker in the command so terminal echo cannot satisfy it.
            command = "printf 'AB_%s_%s\\n' DONE " + str(i) + "\n"
            t = time.monotonic()
            ws.send({"type": "stdin", "data": base64.b64encode(command.encode()).decode()})
            text = ""
            while marker + "\r\n" not in text:
                ev = ws.recv()
                text += base64.b64decode(ev.get("data", "")).decode(errors="replace")
            samples.append((time.monotonic()-t)*1000)
        ws.close()
        api("DELETE", shell_path, status=204)
        results.append({"name": "persistent_shell_calls", "calls": 30, "roundtrip_ms": samples,
                        "p50_ms": statistics.median(samples), "p95_ms": sorted(samples)[28]})

        api("DELETE", f"/v1/sandboxes/{sid}", status=204)
        assert_clean(sid)
        results.append({"name": "cleanup", "state": api("GET", f"/v1/sandboxes/{sid}")})

        results.extend(run_network_policy_checks(api, create, py, assert_clean))
        if BACKEND == "containerd":
            results.extend(run_containerd_checks(api, create, py, assert_clean, CTR, wait_state))

        sid = create(ttl_seconds=12 if BACKEND == "containerd" else 1)
        state = wait_state(sid, "stopped")
        assert state["stop_reason"] in ("expired", "runtime_exit"), state
        assert_clean(sid)
        results.append({"name": "ttl_cleanup", "state": state["state"]})

        sid = create(limits={"cpu_millis": 100})
        e, out = py(sid, "import time\nend=time.monotonic()+1.5\nn=0\nwhile time.monotonic()<end: n+=1\nprint(n)", timeout_ms=10000)
        assert e["code"] == 0, (e, out)
        stats = api("GET", f"/v1/sandboxes/{sid}/stats")
        assert stats["host"]["cpu_throttled_usec"] > 0, stats
        api("DELETE", f"/v1/sandboxes/{sid}", status=204)
        assert_clean(sid)
        results.append({"name": "cpu_quota", "host": stats["host"]})

        sid = create(limits={"memory_bytes": 128 << 20, "cpu_millis": 1000, "pids": 256})
        api("POST", f"/v1/sandboxes/{sid}/sessions", {"args": ["/usr/local/bin/python3", "-c", "x=[]\nwhile True: x.append(bytearray(4*1024*1024))"], "timeout_ms": 20000}, 201)
        state = wait_state(sid, "oom_killed", timeout=30)
        assert state["oom_kills"] > 0
        assert_clean(sid)
        results.append({"name": "oom_recovery", "state": state,
                        "stats": api("GET", f"/v1/sandboxes/{sid}/stats")})

        restart_policy={"mode":"denylist","egress":[{"action":"deny","target":"*.example.com"}]}
        sid = create(network_policy=restart_policy)
        daemon.kill()
        daemon.wait(timeout=10)
        os.unlink(SOCKET)
        daemon = start_daemon()
        state = wait_state(sid, "stopped")
        assert state["network_policy"] == restart_policy, state
        assert_clean(sid)
        results.append({"name": "daemon_crash_recovery", "state": state})

        # A broken CNI plugin tests rollback after cgroup + netns allocation.
        plugin = Path("/opt/cni/bin/ptp")
        plugin.rename(plugin.with_suffix(".saved"))
        try:
            api("POST", "/v1/sandboxes", {}, 409)
        finally:
            plugin.with_suffix(".saved").rename(plugin)
        states = api("GET", "/v1/sandboxes")
        failed = states[-1]
        wait_state(failed["id"], "stopped")
        assert_clean(failed["id"])
        results.append({"name": "partial_creation_rollback", "state": "stopped"})
        daemon.terminate()
        daemon.wait(timeout=60)
        results.extend(run_admission_checks(start_daemon, api, UnixHTTP, assert_clean, execute, wait_state))
    finally:
        if daemon and daemon.poll() is None:
            daemon.terminate()
            try:
                daemon.wait(timeout=50)
            except subprocess.TimeoutExpired:
                daemon.kill()
                daemon.wait()
        report = {"timestamp": time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime()),
                  "runtime_backend": BACKEND,
                  "snapshotter": SNAPSHOTTER if BACKEND == "containerd" else None,
                  "create_concurrency": json.loads(Path(os.environ["AGENTBOX_CONFIG"]).read_text())["create_concurrency"],
                  "containerd": subprocess.check_output(["containerd", "--version"], text=True).strip() if BACKEND == "containerd" else None,
                  "platform": os.environ.get("AGENTBOX_LAB_PLATFORM", "ptrace"),
                  "runsc": subprocess.check_output(["/opt/gvisor/runsc", "--version"], text=True).strip(),
                  "kernel": os.uname().release, "binary_sha256": hashlib.sha256(Path("/usr/local/bin/agentbox").read_bytes()).hexdigest(),
                  "network_targets": "controlled HTTP/TLS fixture at 93.184.216.34 in the lab namespace",
                  "checks": results}
        Path("artifacts/integration.json").write_text(json.dumps(report, indent=2))
        Path(f"artifacts/integration-{BACKEND}.json").write_text(json.dumps(report, indent=2))
        for state in (ROOT / "sandboxes").glob("*/state.json"):
            Path("artifacts/" + state.parent.name + "-state.json").write_bytes(state.read_bytes())
        for runtime_log in (ROOT / "sandboxes").glob("*/runsc.log*"):
            Path("artifacts/" + runtime_log.parent.name + "-" + runtime_log.name).write_bytes(runtime_log.read_bytes())
    print(json.dumps(results, indent=2), flush=True)

if __name__ == "__main__":
    main()
