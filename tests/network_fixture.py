"""Controlled public-address endpoints in the disposable lab network namespace."""
import http.server
import ssl
import threading
import time
import io
import zipfile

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
    def do_GET(self):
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
