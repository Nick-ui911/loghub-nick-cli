"""Fake OTLP/HTTP receiver for docker-smoke.sh: prints "OTLP <method> <path> <bytes>" per request, answers 200."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        self.rfile.read(n)
        print(f"OTLP {self.command} {self.path} {n}", flush=True)
        self.send_response(200)
        self.send_header("Content-Type", "application/x-protobuf")
        self.send_header("Content-Length", "0")  # empty body = empty Export*ServiceResponse
        self.end_headers()

    def log_message(self, *args):
        pass


print("receiver listening on :4318", flush=True)
ThreadingHTTPServer(("0.0.0.0", 4318), Handler).serve_forever()
