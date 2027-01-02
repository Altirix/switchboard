# The script of the edge's VM test (nix/tests/vm-edge.nix). `edge`, `tools`, `other` and `start_all` come from the NixOS
# test driver.
import json
import shlex

SOCKETS = "/run/switchboard-edge"


def curl(method, params=None, path="/tools/mcp"):
    body = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params or {}}
    return f"curl -sf -H 'Content-Type: application/json' -d {shlex.quote(json.dumps(body))} http://localhost{path}"


def ask(method, params=None, path="/tools/mcp"):
    return json.loads(edge.succeed(curl(method, params, path)))


def echo():
    reply = ask("tools/call", {"name": "echo", "arguments": {"a": 1}})
    return json.loads(reply["result"]["content"][0]["text"])


start_all()
edge.wait_for_unit("nginx.service")
edge.wait_for_unit("switchboard-edge.service")
for machine in (tools, other):
    machine.wait_for_open_port(8090)

with subtest("a call goes through nginx and the edge, with no header of the client"):
    got = echo()
    assert got["params"] == {"name": "echo", "arguments": {"a": 1}}, got
    assert "x-mcp-client" not in got["headers"], got

with subtest("a denied tool is hidden and refused"):
    names = [t["name"] for t in ask("tools/list")["result"]["tools"]]
    assert names == ["echo"], names
    assert "error" in ask("tools/call", {"name": "wipe"})

with subtest("only the group of a socket can connect, and the probe has its own name"):
    probe = curl("tools/list").replace("curl", f"curl --unix-socket {SOCKETS}/probe.sock")
    edge.succeed(f"su -s /bin/sh probe -c {shlex.quote(probe)}")
    edge.fail(f"su -s /bin/sh stranger -c {shlex.quote(probe)}")
    edge.fail(f"su -s /bin/sh probe -c {shlex.quote(probe.replace('probe.sock', 'mcp.sock'))}")
    call = curl("tools/call", {"name": "echo"}).replace("curl", f"curl --unix-socket {SOCKETS}/probe.sock")
    edge.succeed(f"su -s /bin/sh probe -c {shlex.quote(call)}")

with subtest("the edge reaches the allowed address only"):
    assert "error" in ask("tools/list", path="/other/mcp")
    edge.succeed("curl -sf --max-time 5 -o /dev/null -X POST -d '{\"method\":\"initialize\",\"id\":1}' http://other:8090/mcp")

with subtest("the journal and the metrics name the client and the tool"):
    journal = edge.succeed("journalctl -u switchboard-edge -o cat")
    calls = [json.loads(line) for line in journal.splitlines() if '"msg":"tool call"' in line]
    assert {c["client"] for c in calls} == {"alice", "probe"}, calls
    metrics = edge.succeed("curl -sf http://127.0.0.1:15020/metrics")
    assert 'tool="echo",client="alice",result="ok"' in metrics, metrics

with subtest("a request to a stopped edge starts it, and a call after a restart of the server works"):
    edge.succeed("systemctl stop switchboard-edge.service")
    echo()
    tools.succeed("systemctl restart fake-mcp.service")
    tools.wait_for_open_port(8090)
    echo()
