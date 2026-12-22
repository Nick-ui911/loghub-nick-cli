"""Fake OTLP/HTTP receiver for docker-smoke.sh: prints "OTLP <method> <path> <bytes>" per request, answers 200.

Also prints "SPAN <name>" when an uncompressed protobuf body contains one of the MARKERS span names.
"""

MARKERS = (b"GET /", b"job heartbeat", b"app.tick")
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n)
        print(f"OTLP {self.command} {self.path} {n}", flush=True)
        for m in MARKERS:
            if m in body:
                print(f"SPAN {m.decode()}", flush=True)
        self.send_response(200)
        self.send_header("Content-Type", "application/x-protobuf")
        self.send_header("Content-Length", "0")  # empty body = empty Export*ServiceResponse
        self.end_headers()

    def log_message(self, *args):
        pass


print("receiver listening on :4318", flush=True)
ThreadingHTTPServer(("0.0.0.0", 4318), Handler).serve_forever()
