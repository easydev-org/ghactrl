#!/usr/bin/env python3
"""A one-route HTTP service for the e2e: GET returns a fixed string, so the proxy test can assert it."""
import http.server as h
import socketserver as s


class H(h.BaseHTTPRequestHandler):
    def do_GET(self):
        b = b"hello from the local service\n"
        self.send_response(200)
        self.send_header("content-length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

    def log_message(self, *a):
        pass


if __name__ == "__main__":
    s.TCPServer(("127.0.0.1", 18099), H).serve_forever()
