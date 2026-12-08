#!/usr/bin/env python3
"""Minimal Coding Agent tool: argv -> isolated execution -> structured result."""
import base64
import http.client
import json
import socket
import sys


class UnixHTTP(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("agentbox", timeout=60)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.path)


class Agentbox:
    def __init__(self, socket_path="/run/agentbox/api.sock"):
        self.socket_path = socket_path

    def request(self, method, path, payload=None):
        connection = UnixHTTP(self.socket_path)
        try:
            connection.request(method, path, json.dumps(payload) if payload is not None else None,
                               {"Content-Type": "application/json"})
            response = connection.getresponse()
            data = response.read()
            if response.status >= 300:
                raise RuntimeError(f"agentbox {response.status}: {data.decode()}")
            return json.loads(data) if data else None
        finally:
            connection.close()

    def run(self, sandbox_id, argv, timeout_ms=30000):
        path = f"/v1/sandboxes/{sandbox_id}/sessions"
        session = self.request("POST", path, {"args": argv, "timeout_ms": timeout_ms})
        path += "/" + session["id"]
        connection = UnixHTTP(self.socket_path)
        result = {"stdout": "", "stderr": "", "exit_code": None, "reason": "disconnected"}
        try:
            connection.request("GET", path + "/events")
            response = connection.getresponse()
            if response.status != 200:
                raise RuntimeError(response.read().decode())
            for line in response:
                event = json.loads(line)
                if event["type"] == "output":
                    result[event["stream"]] += base64.b64decode(event["data"]).decode(errors="replace")
                elif event["type"] == "gap":
                    result["output_truncated"] = True
                elif event["type"] == "exit":
                    result.update(exit_code=event["code"], reason=event["reason"])
            return result
        finally:
            connection.close()
            try:
                self.request("DELETE", path)
            except (OSError, RuntimeError):
                pass


if __name__ == "__main__":
    client = Agentbox()
    sandbox = client.request("POST", "/v1/sandboxes", {"ttl_seconds": 120, "network_policy": {"mode": "public"}})
    try:
        command = sys.argv[1:] or ["/usr/local/bin/python3", "-c", "print(sum(range(100)))"]
        print(json.dumps(client.run(sandbox["id"], command), ensure_ascii=False, indent=2))
    finally:
        client.request("DELETE", "/v1/sandboxes/" + sandbox["id"])
