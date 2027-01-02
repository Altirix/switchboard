"""A small MCP server over HTTP for the VM test of the edge. It keeps its sessions in memory, so a restart ends them. The
tool "echo" gives its arguments and the headers of the request. The tool "wipe" is the one that the edge denies."""

import json
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TOOLS = [{"name": n, "description": n, "inputSchema": {"type": "object"}} for n in ("echo", "wipe")]
sessions = set()


class Handler(BaseHTTPRequestHandler):
    def reply(self, status, body=None, **headers):
        data = json.dumps(body).encode() if body is not None else b""
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        for name, value in headers.items():
            self.send_header(name.replace("_", "-"), value)
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        msg = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        method = msg["method"]
        if method == "initialize":
            sid = uuid.uuid4().hex
            sessions.add(sid)
            result = {"protocolVersion": "2025-06-18", "capabilities": {"tools": {}}, "serverInfo": {"name": "fake", "version": "1"}}
            self.reply(200, {"jsonrpc": "2.0", "id": msg["id"], "result": result}, Mcp_Session_Id=sid)
            return
        if self.headers["Mcp-Session-Id"] not in sessions:
            self.reply(404)
            return
        if "id" not in msg:
            self.reply(202)
            return
        result = {"tools": TOOLS}
        if method == "tools/call":
            text = json.dumps({"params": msg["params"], "headers": {k.lower(): v for k, v in self.headers.items()}})
            result = {"content": [{"type": "text", "text": text}]}
        self.reply(200, {"jsonrpc": "2.0", "id": msg["id"], "result": result})


ThreadingHTTPServer(("0.0.0.0", 8090), Handler).serve_forever()
