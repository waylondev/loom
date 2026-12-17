#!/usr/bin/env python3
"""验收夹具：一个只实现 petstore 那四个 operation 的极简服务端。

用途不是"模拟一个真实 API"，而是让 `loom http <operation>` 的整条链路
（声明 → flag → 请求构造 → 原文透传）有一个**能对照的**对端：
它把收到的 method/path/query/header/body 原样回显在响应头里，
测试据此断言"发出去的到底是什么"，而不是只看 200。
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):  # 静音：stderr 是断言输出，不掺访问日志
        pass

    def _echo(self, body: bytes):
        payload = json.dumps({
            "ok": True,
            "method": self.command,
            "path": self.path,
            "trace": self.headers.get("X-Trace", ""),
            "cookie": self.headers.get("Cookie", ""),
            "ctype": self.headers.get("Content-Type", ""),
            "payload": body.decode("utf-8", "replace"),
            "body": body.decode("utf-8", "replace"),
        }, ensure_ascii=False).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("X-Seen-Trace", self.headers.get("X-Trace", ""))
        self.send_header("X-Seen-Cookie", self.headers.get("Cookie", ""))
        self.send_header("X-Seen-Content-Type", self.headers.get("Content-Type", ""))
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self):
        self._echo(b"")

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        self._echo(self.rfile.read(n) if n else b"")

    def do_DELETE(self):
        self._echo(b"")


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18080
    ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()
