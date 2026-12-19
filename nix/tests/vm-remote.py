# The script of the remote runner's VM test (nix/tests/vm-remote.nix). `gateway`, `remote` and `start_all` come from
# the NixOS test driver.
import json
import shlex

MCP = "http://127.0.0.1:8411/web/mcp"
PORTAL = "http://127.0.0.1:8413"
HEADERS = "-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream'"
INIT = {
    "jsonrpc": "2.0",
    "id": 0,
    "method": "initialize",
    "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "vm-test", "version": "1"}},
}


def portal(path):
    return gateway.succeed(f"curl -sf -H 'X-Forwarded-User: owner' {PORTAL}{path}")


def handle(sid):
    # The Mcp-Session-Id is the session's handle, a dot and its secret. Paths, units and the portal use the handle.
    return sid.split(".")[0]


def open_session():
    # The gateway probes the kind when the runner connects. Until then, initialize gets 503.
    out = gateway.wait_until_succeeds(
        f"curl -sf -D - -o /dev/null {HEADERS} -d {shlex.quote(json.dumps(INIT))} {MCP}", timeout=120
    )
    for line in out.splitlines():
        if line.lower().startswith("mcp-session-id:"):
            return line.split(":", 1)[1].strip()
    raise Exception("no session id in: " + out)


def call(sid, tool, args):
    body = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": tool, "arguments": args}}
    out = gateway.succeed(f"curl -sf {HEADERS} -H 'Mcp-Session-Id: {sid}' -d {shlex.quote(json.dumps(body))} {MCP}")
    reply = json.loads(out)
    assert "result" in reply and not reply["result"].get("isError"), out
    return reply["result"]["content"][0]["text"]


start_all()

with subtest("the runner dials the gateway over TLS, and the portal shows it"):
    gateway.wait_for_unit("switchboard-gateway.service")
    remote.wait_for_unit("switchboard-remote-runner.service")
    gateway.wait_until_succeeds(
        f"curl -sf -H 'X-Forwarded-User: owner' {PORTAL}/api/v1/host | jq -e '.runners[0].connected'", timeout=120
    )
    gateway.wait_until_succeeds(
        "curl -s http://127.0.0.1:8411/readyz | jq -e '.checks[] | select(.name == \"runners\") | .ok'", timeout=60
    )
    kinds = json.loads(portal("/api/v1/kinds"))
    assert [k.get("runner") for k in kinds if k["name"] == "web"] == ["web"], kinds

with subtest("the runner listens on no port"):
    remote.fail("ss -Hltnp | grep -q switchboard")

with subtest("a session of the remote kind runs on the runner's host"):
    sid = open_session()
    seen = json.loads(call(sid, "look", {"path": "/var/lib/switchboard-runner"}))
    assert seen["user"] == "switchboard-server", seen
    assert seen["cwd"] == f"/var/lib/switchboard-runner/sessions/{handle(sid)}/work", seen
    assert call(sid, "dial", {}) == "switchboard-server"
    remote.succeed(f"systemctl is-active switchboard-{handle(sid).lower()}.service")
    remote.succeed(f"systemctl is-active switchboard-sidecar-{handle(sid).lower()}-engine.service")
    gateway.fail(f"systemctl is-active switchboard-{handle(sid).lower()}.service")

with subtest("the session's units have the runner's cap and sit in its slice"):
    unit = f"switchboard-{handle(sid).lower()}.service"
    assert remote.succeed(f"systemctl show -p TasksMax --value {unit}").strip() == "512"
    assert remote.succeed(f"systemctl show -p Slice --value {unit}").strip() == "switchboard.slice"

with subtest("the units' user cannot reach the gateway's port; the runner can"):
    print(remote.succeed("nft list table inet switchboard-runner"))
    # curl exits with 7 when it cannot connect. The driver runs each command with errexit, so the exit code is kept.
    remote.succeed(
        "rc=0; runuser -u switchboard-server -- curl -sk --max-time 5 -o /dev/null https://gateway:8403/ || rc=$?; "
        + "test $rc -eq 7"
    )
    remote.succeed("rc=0; curl -sk --max-time 5 -o /dev/null https://gateway:8403/ || rc=$?; test $rc -ne 7")

with subtest("the end of the session stops its units and deletes its folders on the runner"):
    gateway.succeed(f"curl -sf -X DELETE -H 'Mcp-Session-Id: {sid}' {MCP}")
    remote.wait_until_succeeds(f"test ! -e /var/lib/switchboard-runner/sessions/{handle(sid)}", timeout=60)
    remote.wait_until_fails(f"systemctl is-active switchboard-{handle(sid).lower()}.service", timeout=60)

with subtest("the audit names the runner of the session"):
    audit = portal("/api/v1/audit")
    assert '"target":"runner web"' in audit, audit
