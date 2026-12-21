"""Controlled public-address endpoints in the disposable lab network namespace."""
import http.server
import ssl
import threading
import time
import io
import zipfile
import json
import shutil
from pathlib import Path

wheel_name = "agentbox_policy_fixture-1.0-py3-none-any.whl"
wheel_buffer = io.BytesIO()
with zipfile.ZipFile(wheel_buffer, "w") as archive:
    archive.writestr("agentbox_policy_fixture.py", "VALUE = 42\n")
    archive.writestr("agentbox_policy_fixture-1.0.dist-info/METADATA", "Metadata-Version: 2.1\nName: agentbox-policy-fixture\nVersion: 1.0\n")
    archive.writestr("agentbox_policy_fixture-1.0.dist-info/WHEEL", "Wheel-Version: 1.0\nGenerator: agentbox-fixture\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
    archive.writestr("agentbox_policy_fixture-1.0.dist-info/RECORD", "")
wheel_bytes = wheel_buffer.getvalue()

class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def registry(self, head=False):
        path=self.path.split("?",1)[0]
        if not path.startswith('/v2/'):
            return False
        if path == '/v2/':
            self.send_response(200)
            self.send_header('Content-Length','0')
            self.end_headers()
            return True
        if path.startswith('/v2/paused/'):
            Path('/tmp/paused-pull').touch()
            for _ in range(200):
                if not Path('/tmp/paused-pull').exists():
                    break
                time.sleep(.05)
            self.send_error(404)
            return True
        if not path.startswith('/v2/agentbox-lab/'):
            self.send_error(404)
            return True
        if Path('/tmp/agentbox-registry-disabled').exists():
            self.send_error(503)
            return True
        root=Path('/tmp/agentbox-oci')
        if not root.exists():
            self.send_error(404)
            return True
        manifest=json.loads((root/'registry.json').read_text())
        if '/manifests/' in path:
            if head and path.endswith("/manifests/latest"):
                with Path("/tmp/agentbox-registry-heads").open("a") as log:
                    log.write("resolve\n")
            digest=manifest['digest']
            media='application/vnd.oci.image.manifest.v1+json'
        elif '/blobs/sha256:' in path:
            digest='sha256:'+path.rsplit('sha256:',1)[1]
            media='application/octet-stream'
        else:
            self.send_error(404)
            return True
        if len(digest)!=71 or any(c not in '0123456789abcdef' for c in digest[7:]):
            self.send_error(404)
            return True
        blob=root/'blobs'/'sha256'/digest[7:]
        if not blob.is_file():
            self.send_error(404)
            return True
        self.send_response(200)
        self.send_header('Content-Type',media)
        self.send_header('Docker-Content-Digest',digest)
        self.send_header('Content-Length',str(blob.stat().st_size))
        self.end_headers()
        if not head:
            with blob.open('rb') as source:
                shutil.copyfileobj(source,self.wfile)
        return True
    def do_HEAD(self):
        if not self.registry(head=True):
            self.send_error(404)
    def do_GET(self):
        if self.registry():
            return
        if self.path == "/simple/agentbox-policy-fixture/":
            body = f'<a href="https://new.example.org/packages/{wheel_name}">{wheel_name}</a>'.encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/html")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if self.path == "/packages/" + wheel_name:
            self.send_response(200)
            self.send_header("Content-Length", str(len(wheel_bytes)))
            self.end_headers()
            self.wfile.write(wheel_bytes)
            return
        if self.path == "/stream":
            self.send_response(200)
            self.send_header("Content-Length", str(1 << 30))
            self.end_headers()
            try:
                for _ in range(100):
                    self.wfile.write(b"x")
                    self.wfile.flush()
                    time.sleep(.1)
            except (OSError, ssl.SSLError):
                pass
            return
        if self.path == "/redirect":
            self.send_response(302)
            self.send_header("Location", "http://127.0.0.1/private")
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        body = b"agentbox controlled upstream"
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", "0")))
        ok = self.path == "/credential" and self.headers.get("Authorization") == "Bearer synthetic-host-secret-for-test"
        body = b"credential accepted" if ok else b"denied"
        self.send_response(200 if ok else 403)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args):
        pass

plain = http.server.ThreadingHTTPServer(("93.184.216.34", 80), Handler)
secure = http.server.ThreadingHTTPServer(("93.184.216.34", 443), Handler)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain("/tmp/lab-cert.pem", "/tmp/lab-key.pem")
secure.socket = ctx.wrap_socket(secure.socket, server_side=True)
threading.Thread(target=plain.serve_forever, daemon=True).start()
secure.serve_forever()
