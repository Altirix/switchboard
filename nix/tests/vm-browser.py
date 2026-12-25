# The script of the browser smoke test (nix/tests/vm-browser.nix). `machine`, `website` and `start_all` come from
# the NixOS test driver. vm-browser.nix sets REMOTE, and `host`: the machine that runs the browser.
import json
import shlex

# The runner's service, its table or chain in the firewall, and the group of its units.
RUNNER, CHAIN, GROUP = (
    ("switchboard-remote-runner.service", "switchboard-runner", "switchboard-runner")
    if REMOTE
    else ("switchboard-runner.service", "switchboard-units", "switchboard-units")
)
GATEWAY = "http://127.0.0.1:8411"
PORTAL = "http://127.0.0.1:8413"
HEADERS = "-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream'"


def portal(method, path, body=None):
    data = "" if body is None else " -d " + shlex.quote(json.dumps(body))
    return machine.succeed(
        f"curl -sf -X {method} -H 'X-Forwarded-User: owner' -H 'X-Portal-Request: 1' "
        f"-H 'Content-Type: application/json'{data} {PORTAL}{path}"
    )


def mcp_json(out):
    # The gateway may answer in an event stream: take the data of its last event.
    out = out.strip()
    if out.startswith("{"):
        return json.loads(out)
    data = [line[5:].strip() for line in out.splitlines() if line.startswith("data:")]
    return json.loads(data[-1])


def open_session(mcp):
    body = {
        "jsonrpc": "2.0",
        "id": 0,
        "method": "initialize",
        "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "vm-test", "version": "1"}},
    }
    # The gateway probes the kind, and its display sidecar, when the runner connects. Until then, initialize gets 503.
    out = machine.wait_until_succeeds(
        f"curl -sf -D - -o /dev/null {HEADERS} -d {shlex.quote(json.dumps(body))} '{mcp}'", timeout=120
    )
    for line in out.splitlines():
        if line.lower().startswith("mcp-session-id:"):
            sid = line.split(":", 1)[1].strip()
            note = {"jsonrpc": "2.0", "method": "notifications/initialized"}
            machine.succeed(f"curl -sf {HEADERS} -H 'Mcp-Session-Id: {sid}' -d {shlex.quote(json.dumps(note))} '{mcp}'")
            return sid
    raise Exception("no session id in: " + out)


def result(mcp, sid, tool, args):
    """Gives the text of a tool's result, and whether it is an error."""
    body = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": tool, "arguments": args}}
    reply = mcp_json(
        machine.succeed(
            f"curl -sf --max-time 120 {HEADERS} -H 'Mcp-Session-Id: {sid}' -d {shlex.quote(json.dumps(body))} '{mcp}'"
        )
    )
    assert "result" in reply, reply
    return "\n".join(c.get("text", "") for c in reply["result"]["content"]), bool(reply["result"].get("isError"))


def call(mcp, sid, tool, args):
    text, failed = result(mcp, sid, tool, args)
    assert not failed, text
    return text


def navigate(mcp, sid, url):
    """Opens a page. After a refused page, Chromium still loads its own error page, which can interrupt the next one.

    An interrupted try goes on in the browser and can interrupt the try after it. So each one gets time to end first.
    """
    for _ in range(10):
        text, failed = result(mcp, sid, "browser_navigate", {"url": url})
        if "interrupted by another navigation" not in text:
            break
        machine.sleep(1)
    return text, failed


start_all()

with subtest("the gateway and the page start"):
    machine.wait_for_unit("switchboard-gateway.service")
    host.wait_for_unit(RUNNER)
    machine.wait_for_open_port(8411)
    machine.wait_for_open_port(8413)
    host.wait_for_open_port(8099)
    host.wait_for_open_port(40099)
    website.wait_for_open_port(8099)
    website.wait_for_open_port(53)
    portal("POST", "/api/v1/projects", {"name": "web", "kind": "playwright"})

mcp = f"{GATEWAY}/web/mcp"

with subtest("the browser opens a page through MCP, on the session's display"):
    sid = open_session(mcp)
    text = call(mcp, sid, "browser_navigate", {"url": "http://smoke.test:8099/"})
    assert "Switchboard smoke" in text, text
    snap = call(mcp, sid, "browser_snapshot", {})
    assert "Hello from the smoke page" in snap, snap

lan = website.succeed("ip -4 -o addr show dev eth1 | grep -o '192\\.168\\.[0-9.]*' | head -n 1").strip()
lan6 = "[fd00::2]"


def check_firewall():
    """Checks what the browser, and the user of the units, can reach."""
    host.succeed("ip addr replace fd00::1/64 dev eth1 nodad")
    website.succeed("ip addr replace fd00::2/64 dev eth1 nodad")
    own = [f"{address}:{port}" for address in ["127.0.0.1", "[::1]", "203.0.113.1"] for port in [8099, 40099]]
    for address in [f"{lan}:8099", f"{lan6}:8099", *own]:
        # The page is there for another user of the host, but not for the browser.
        host.succeed(f"curl -sfg -m 10 -o /dev/null http://{address}/")
        text, failed = navigate(mcp, sid, f"http://{address}/")
        assert failed and "net::ERR_" in text, (address, text)
    # The name shows that the browser still has the host's DNS server.
    text, failed = navigate(mcp, sid, "http://smoke.test:8099/")
    assert not failed and "Switchboard smoke" in text, text
    for user in ["switchboard-server", "switchboard-web"]:
        unit_user = f"setpriv --reuid={user} --regid={GROUP} --clear-groups"
        for address in ["machine:8403"] if REMOTE else ["127.0.0.1:8411", "127.0.0.1:8413"]:
            # curl exits with 7 when it cannot connect. The runners' port closes a connection that is no runner's.
            dial = f"curl -s -m 5 -o /dev/null http://{address}/ || rc=$?"
            host.succeed(f"rc=0; {dial}; test $rc -ne 7")
            host.succeed(f"rc=0; {unit_user} {dial}; test $rc -eq 7")
    web_user = f"setpriv --reuid=switchboard-web --regid={GROUP} --clear-groups"
    for proto in ["+notcp", "+tcp"]:
        dig = f"dig {proto} +short +tries=1 +time=5 smoke.test"
        assert host.succeed(f"{web_user} {dig} @{lan}").strip() == "203.0.113.2", proto
        # The same server on another address answers another user of the host only.
        for server in ["203.0.113.2", "fd00::2"]:
            assert host.succeed(f"{dig} @{server}").strip() == "203.0.113.2", (proto, server)
            host.fail(f"{web_user} {dig} @{server}")


with subtest("the browser cannot reach the local network or this host"):
    check_firewall()
    unit = f"switchboard-{sid.split('.')[0].lower()}.service"
    assert host.succeed(f"systemctl show -p User --value {unit}").strip() == "switchboard-web"

with subtest("the same with nftables"):
    host.fail(f"nft list table inet {CHAIN}")
    host.succeed("/run/current-system/specialisation/nftables/bin/switch-to-configuration test")
    host.wait_for_unit("nftables.service")
    host.succeed(f"nft list table inet {CHAIN} | grep -q skuid")
    # The rules of iptables are gone, so the checks show what those of nftables do.
    host.fail(f"nft list ruleset | grep -q 'chain {CHAIN}'")
    check_firewall()

with subtest("the portal passes the session's display WebSocket on"):
    handle = sid.split(".")[0]
    out = machine.succeed(
        # A fresh random handshake key, as a real client sends.
        "curl -s --http1.1 --max-time 5 -o /dev/null -w '%{http_code}' "
        "-H 'X-Forwarded-User: owner' -H 'Origin: http://127.0.0.1:8413' "
        "-H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' "
        "-H \"Sec-WebSocket-Key: $(head -c 16 /dev/urandom | base64)\" -H 'Sec-WebSocket-Protocol: binary' "
        f"{PORTAL}/local/views/playwright/{handle}/display/websockify || true"
    )
    assert out.strip() == "101", out

with subtest("the display takes no client without the session's cookie"):
    # Xvnc has no TCP port and no abstract socket.
    host.fail("ss -lx | grep -q '@/tmp/.X11-unix'")
    host.fail("ss -ltn | grep -q ':60[0-9][0-9] '")
