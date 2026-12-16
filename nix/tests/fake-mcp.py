"""A small MCP server for the VM test: one tool, "write", that writes a file in the work directory."""

import json
import os
import sys

TOOLS = [
    {
        "name": "write",
        "description": "Write a file in the workspace.",
        "inputSchema": {
            "type": "object",
            "properties": {"path": {"type": "string"}, "content": {"type": "string"}},
            "required": ["path", "content"],
        },
    }
]


def answer(msg):
    method, params = msg.get("method"), msg.get("params") or {}
    if method == "initialize":
        return {
            "protocolVersion": params.get("protocolVersion", "2025-06-18"),
            "capabilities": {"tools": {}},
            "serverInfo": {"name": "fake-mcp", "version": "1"},
        }
    if method == "tools/list":
        return {"tools": TOOLS}
    if method == "tools/call" and params.get("name") == "write":
        args = params.get("arguments") or {}
        path = os.path.normpath(args["path"])
        if path.startswith("..") or os.path.isabs(path):
            return {"content": [{"type": "text", "text": "bad path"}], "isError": True}
        with open(path, "w", encoding="utf-8") as f:
            f.write(args["content"])
        return {"content": [{"type": "text", "text": "wrote " + path}]}
    if method == "ping":
        return {}
    return None


for line in sys.stdin:
    msg = json.loads(line)
    if "id" not in msg:
        continue
    result = answer(msg)
    if result is None:
        reply = {"jsonrpc": "2.0", "id": msg["id"], "error": {"code": -32601, "message": "unknown method"}}
    else:
        reply = {"jsonrpc": "2.0", "id": msg["id"], "result": result}
    sys.stdout.write(json.dumps(reply) + "\n")
    sys.stdout.flush()
