"""Per-sandbox network policy acceptance against the real runsc lab."""
import json
import subprocess
import time


def run_network_policy_checks(api, create, py, assert_clean):
    specs = {
        "disabled": {"mode": "disabled"},
        "allowlist": {"mode": "allowlist", "egress": [
            {"action": "allow", "target": "*.example.com"},
            {"action": "deny", "target": "blocked.example.com"}]},
        "public": {"mode": "public"},
        "denylist": {"mode": "denylist", "egress": [
            {"action": "deny", "target": "api.example.com"},
            {"action": "deny", "target": "*.api.example.com"},
            {"action": "deny", "target": "blocked.example.com"}]},
    }
    allowed = {
        "disabled": [],
        "allowlist": ["api.example.com", "nested.api.example.com"],
        "public": ["example.com", "api.example.com", "nested.api.example.com", "blocked.example.com", "new.example.org"],
        "denylist": ["example.com", "new.example.org"],
    }
    boxes = {}
    results = []
    try:
        # All four bindings coexist, so permission checks exercise shared daemon state.
        for mode, spec in specs.items():
            boxes[mode] = create(network_policy=spec)
        for mode, sid in boxes.items():
            assert api("GET", f"/v1/sandboxes/{sid}")["network_policy"] == specs[mode]
            code = "allowed=" + repr(allowed[mode]) + "\n" + r'''
import json,os,socket,urllib.request,urllib.error
from urllib.parse import urlsplit
hosts=['example.com','api.example.com','nested.api.example.com','blocked.example.com','new.example.org']
observed={}
for host in hosts+['private.example.com','metadata.example.com','127.0.0.1','169.254.169.254']:
    for scheme in ['http','https']:
        url=scheme+'://'+host+'/'
        try:
            with urllib.request.urlopen(url,timeout=5) as response:
                response.read()
                status=response.status
        except urllib.error.HTTPError as error:
            status=error.code
        except urllib.error.URLError as error:
            assert '403' in str(error), (url,error)
            status=403
        expected=200 if host in allowed else 403
        assert status==expected,(url,status,expected)
        observed[url]=status
proxy=urlsplit(os.environ['HTTP_PROXY'])
for host,port in [('93.184.216.34',80),('169.254.169.254',80),(proxy.hostname,22)]:
    try:
        socket.create_connection((host,port),.2)
    except OSError:
        pass
    else:
        raise AssertionError(('direct access',host,port))
request=urllib.request.Request('http://broker.agentbox/test',data=b'{}')
try:
    with urllib.request.urlopen(request,timeout=5) as response:
        assert response.read()==b'credential accepted'
        status=response.status
except urllib.error.HTTPError as error:
    status=error.code
assert status==(200 if 'api.example.com' in allowed else 403),('broker',status)
observed['broker']=status
print(json.dumps(observed,sort_keys=True))
'''
            event, output = py(sid, code, timeout_ms=30000)
            assert event["code"] == 0, (mode, event, output)
            results.append({"name": "network_mode_"+mode, "policy": specs[mode], "observed": json.loads(output)})

        broker_code = """
import urllib.request, urllib.error
try:
    with urllib.request.urlopen('http://broker.agentbox/test', data=b'{}', timeout=5) as response:
        print(response.status)
except urllib.error.HTTPError as error:
    print(error.code)
"""
        public = {"mode": "public"}
        for routes in [[{"name": "absent", "max_calls": 1}], [{"name": "test", "max_calls": 0}]]:
            api("POST", "/v1/sandboxes", {"credential_routes": routes}, 400)
        boxes["scoped"] = create(network_policy=public, credential_routes=[{"name": "test", "max_calls": 2}])
        boxes["empty"] = create(network_policy=public, credential_routes=[])
        scoped, empty = boxes["scoped"], boxes["empty"]
        assert py(empty, broker_code)[1].strip() == "403"
        assert py(scoped, broker_code)[1].strip() == "200"
        api("PUT", f"/v1/sandboxes/{scoped}/network-policy", public)
        assert py(scoped, broker_code)[1].strip() == "200"
        assert py(scoped, broker_code)[1].strip() == "403"
        revoked = api("DELETE", f"/v1/sandboxes/{boxes['public']}/credential-routes")
        assert revoked["credential_routes"] == []
        api("PUT", f"/v1/sandboxes/{boxes['public']}/network-policy", public)
        assert py(boxes["public"], broker_code)[1].strip() == "403"
        results.append({"name": "credential_grants", "budget": 2, "empty_denied": True, "revoked_denied": True})

        # Prove the service is reachable inside its own sandbox before
        # checking that a second public sandbox cannot connect to it.
        listener = """
import socket
with socket.socket() as server:
    server.bind(('0.0.0.0', 18765))
    server.listen()
    with socket.create_connection(('127.0.0.1', 18765), 2):
        server.accept()[0].close()
    open('/work/listening', 'w').close()
    server.accept()
"""
        peer = api("POST", f"/v1/sandboxes/{empty}/sessions", {
            "args": ["/usr/local/bin/python3", "-c", listener], "timeout_ms": 15000}, 201)
        for _ in range(20):
            if py(empty, "open('/work/listening')")[0]["code"] == 0:
                break
            time.sleep(.05)
        else:
            raise AssertionError("peer listener failed")
        peer_ip = api("GET", f"/v1/sandboxes/{empty}")["ip"]
        probe = f"""
import socket
try:
    socket.create_connection(({peer_ip!r}, 18765), .5)
except OSError:
    pass
else:
    raise AssertionError('unexpected direct connection')
"""
        event, output = py(scoped, probe)
        assert event["code"] == 0, output
        peer_path = f"/v1/sandboxes/{empty}/sessions/{peer['id']}"
        assert not api("GET", peer_path)["done"]
        api("DELETE", peer_path, status=204)
        results.append({"name": "peer_isolation", "local_reachable": True, "peer_blocked": True})

        # A real package manager uses a domain absent from the default allowlist.
        event, output = py(boxes["public"], r'''
import os,subprocess,sys
env=dict(os.environ,PIP_CERT='/etc/ssl/certs/ca-certificates.crt')
subprocess.run([sys.executable,'-m','pip','install','--disable-pip-version-check','--no-cache-dir','--no-deps','--target','/work/deps','--index-url','https://new.example.org/simple/','agentbox-policy-fixture==1.0'],env=env,check=True)
sys.path.insert(0,'/work/deps')
import agentbox_policy_fixture
assert agentbox_policy_fixture.VALUE==42
print('installed package imported: VALUE=42')
''', timeout_ms=30000)
        assert event["code"] == 0, (event, output)
        results.append({"name": "public_package_install", "index": "https://new.example.org/simple/", "output": output})

        # Keep HTTP and CONNECT streams alive while policy is replaced.
        sid = boxes["public"]
        stream_code = r'''
import json,threading,time,urllib.request
ready=[]
closed=[]
def read(scheme):
    response=urllib.request.urlopen(scheme+'://example.com/stream',timeout=8)
    assert response.read(1)==b'x'
    ready.append(scheme)
    try:
        while response.read(1): pass
    except (OSError,ValueError):
        pass
    finally:
        response.close()
    closed.append(scheme)
threads=[threading.Thread(target=read,args=(scheme,)) for scheme in ['http','https']]
for thread in threads: thread.start()
end=time.monotonic()+5
while len(ready)<2 and time.monotonic()<end: time.sleep(.02)
assert len(ready)==2,ready
open('/work/streams-ready','w').write('ready')
for thread in threads: thread.join(7)
assert sorted(closed)==['http','https'],closed
print(json.dumps({'closed':closed}))
'''
        session = api("POST", f"/v1/sandboxes/{sid}/sessions", {
            "args": ["/usr/local/bin/python3", "-c", stream_code], "timeout_ms": 20000}, 201)
        for _ in range(40):
            event, _ = py(sid, "import os;raise SystemExit(0 if os.path.exists('/work/streams-ready') else 1)")
            if event["code"] == 0:
                break
            time.sleep(.05)
        else:
            raise AssertionError("upstream streams did not start")
        invalid = api("GET", f"/v1/sandboxes/{sid}")["network_policy"]
        # Invalid requests preserve the active policy.
        api("PUT", f"/v1/sandboxes/{sid}/network-policy", {"mode": "typo"}, 400)
        assert api("GET", f"/v1/sandboxes/{sid}")["network_policy"] == invalid
        started = time.monotonic()
        updated = api("PUT", f"/v1/sandboxes/{sid}/network-policy", {"mode": "disabled"})
        assert updated["network_policy"] == {"mode": "disabled"}
        path = f"/v1/sandboxes/{sid}/sessions/{session['id']}"
        for _ in range(40):
            state = api("GET", path)
            if state["done"]:
                break
            time.sleep(.05)
        assert state["done"] and state["exit_code"] == 0, state
        elapsed = time.monotonic()-started
        assert elapsed < 3, elapsed
        api("DELETE", path, status=204)
        event, output = py(sid, r'''
import urllib.request,urllib.error
try: urllib.request.urlopen('http://example.com/',timeout=3)
except urllib.error.HTTPError as e: assert e.code==403
else: raise AssertionError('disabled policy accepted request')
''')
        assert event["code"] == 0, (event, output)
        # Re-enable through CLI, then enforce denylist on this same sandbox.
        changed = subprocess.check_output(["agentbox", "network", "--network", "denylist", "--deny-domain", "example.com", sid], text=True)
        assert json.loads(changed)["network_policy"]["mode"] == "denylist"
        event, output = py(sid, r'''
import urllib.request,urllib.error
with urllib.request.urlopen('https://new.example.org/',timeout=5) as r: assert r.status==200
try: urllib.request.urlopen('http://example.com/',timeout=3)
except urllib.error.HTTPError as e: assert e.code==403
else: raise AssertionError('denylist accepted blocked host')
''')
        assert event["code"] == 0, (event, output)
        results.append({"name": "network_policy_live_update", "closed_protocols": ["http", "https_connect"], "update_to_stream_exit_seconds": elapsed, "invalid_update_preserved_policy": True})

        created = json.loads(subprocess.check_output(["agentbox", "create", "--network", "public", "--ttl", "30"], text=True))
        boxes["cli"] = created["id"]
        assert created["network_policy"] == {"mode": "public"}
        before = len(api("GET", "/v1/sandboxes"))
        api("POST", "/v1/sandboxes", {"network_policy": {"mode":"public","egress":[{"action":"deny","target":"example.com"}]}}, 400)
        assert len(api("GET", "/v1/sandboxes")) == before
        results.append({"name": "network_cli_and_validation", "create_mode": "public", "invalid_create_allocated_resources": False})
    finally:
        for sid in boxes.values():
            api("DELETE", f"/v1/sandboxes/{sid}", status=204)
            assert_clean(sid)
    return results
