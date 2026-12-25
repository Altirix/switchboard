"""A small MCP server for the VM tests. "write" writes a file in the work directory. With "private",
only the user of the server may use the file and its folder. "look" gives the user, the
working directory and the names in a folder, or null when the folder cannot be read. "dial" gives what the sidecar
"engine" answers on its socket. "open" and "rename" are what a reverse engineering server has: a tool that reads a
sample, and one that names an address."""

import json
import os
import pwd
import socket
import sys

TOOLS = [
    {
        "name": "write",
        "description": "Write a file in the workspace.",
        "inputSchema": {
            "type": "object",
            "properties": {"path": {"type": "string"}, "content": {"type": "string"}, "private": {"type": "boolean"}},
            "required": ["path", "content"],
        },
    },
    {
        "name": "look",
        "description": "Give the user, the working directory and the names in a folder.",
        "inputSchema": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]},
    },
    {
        "name": "dial",
        "description": "Give what the sidecar engine answers on its socket.",
        "inputSchema": {"type": "object", "properties": {}},
    },
    {
        "name": "open",
        "description": "Give the text of a sample.",
        "inputSchema": {"type": "object", "properties": {"sample": {"type": "string"}}, "required": ["sample"]},
    },
    {
        "name": "rename",
        "description": "Name an address.",
        "inputSchema": {
            "type": "object",
            "properties": {"address": {"type": "string"}, "name": {"type": "string"}},
            "required": ["address", "name"],
        },
    },
]


def dial():
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
        s.connect(os.environ["SWITCHBOARD_SIDECAR_ENGINE"])
        return s.makefile().readline().strip()


def look(path):
    try:
        names = sorted(os.listdir(path))
    except OSError:
        names = None
    return {"user": pwd.getpwuid(os.getuid()).pw_name, "cwd": os.getcwd(), "names": names}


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
        if args.get("private"):
            os.mkdir(os.path.dirname(path), 0o700)
        with open(path, "w", encoding="utf-8") as f:
            f.write(args["content"])
        if args.get("private"):
            os.chmod(path, 0o600)
        return {"content": [{"type": "text", "text": "wrote " + path}]}
    if method == "tools/call" and params.get("name") == "look":
        text = json.dumps(look((params.get("arguments") or {})["path"]))
        return {"content": [{"type": "text", "text": text}]}
    if method == "tools/call" and params.get("name") == "dial":
        return {"content": [{"type": "text", "text": dial()}]}
    if method == "tools/call" and params.get("name") == "open":
        path = os.path.join(os.environ["SWITCHBOARD_SAMPLES"], params["arguments"]["sample"])
        with open(path, encoding="utf-8") as f:
            return {"content": [{"type": "text", "text": f.read()}]}
    if method == "tools/call" and params.get("name") == "rename":
        return {"content": [{"type": "text", "text": "renamed " + params["arguments"]["address"]}]}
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
