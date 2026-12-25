# The script of the VM test of the presets (nix/tests/vm-presets.nix). `machine` and `start_all` come from the NixOS
# test driver.
import hashlib
import json
import shlex

GATEWAY = "http://127.0.0.1:8411"
PORTAL = "http://127.0.0.1:8413"
OWNER = "-H 'X-Forwarded-User: owner' -H 'X-Portal-Request: 1'"
HEADERS = "-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream'"
SAMPLE = "a sample of firmware"
SHA8 = hashlib.sha256(SAMPLE.encode()).hexdigest()[:8]


def portal(method, path, body=None):
    data = "" if body is None else " -d " + shlex.quote(json.dumps(body))
    return machine.succeed(f"curl -sf -X {method} {OWNER} -H 'Content-Type: application/json'{data} {PORTAL}{path}")


def open_session(project, branch):
    body = {
        "jsonrpc": "2.0",
        "id": 0,
        "method": "initialize",
        "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "vm-test", "version": "1"}},
    }
    # Until the gateway has probed the kind through the runner, initialize gets HTTP 503.
    out = machine.wait_until_succeeds(
        f"curl -sf -D - -o /dev/null {HEADERS} -d {shlex.quote(json.dumps(body))} '{GATEWAY}/{project}/mcp?branch={branch}'",
        timeout=120,
    )
    for line in out.splitlines():
        if line.lower().startswith("mcp-session-id:"):
            return line.split(":", 1)[1].strip()
    raise Exception("no session id in: " + out)


def result(project, sid, tool, args):
    """Gives the text of a tool's result, and whether it is an error."""
    body = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": tool, "arguments": args}}
    reply = json.loads(
        machine.succeed(
            f"curl -sf {HEADERS} -H 'Mcp-Session-Id: {sid}' -d {shlex.quote(json.dumps(body))} {GATEWAY}/{project}/mcp"
        )
    )
    assert "result" in reply, reply
    return "\n".join(c.get("text", "") for c in reply["result"]["content"]), bool(reply["result"].get("isError"))


def call(project, sid, tool, args):
    text, failed = result(project, sid, tool, args)
    assert not failed, text
    return text


def refused(project, sid, tool, args):
    text, failed = result(project, sid, tool, args)
    assert failed, text
    return text


def add_project(name, kind, files):
    """Makes the stand-in for the project's repository, with its first files, and adds the project."""
    seed, remote = f"/tmp/seed-{name}", f"/srv/{name}.git"
    machine.succeed(f"git init -q --bare -b main {remote}", f"git init -q -b main {seed}")
    for path, text in files.items():
        machine.succeed(f"install -D /dev/null {seed}/{path}", f"printf %s {shlex.quote(text)} > {seed}/{path}")
    machine.succeed(
        f"git -C {seed} add .",
        f"git -C {seed} -c user.name=t -c user.email=t@example.com commit -q -m first",
        f"git -C {seed} push -q {remote} main",
        f"chown -R switchboard-relay {remote}",
    )
    portal("POST", "/api/v1/projects", {"name": name, "kind": kind, "repo": remote})
    machine.wait_until_succeeds(f"test -e /var/lib/switchboard/projects/{name}/cache.git/refs/heads/main", timeout=60)


def remote_file(project, branch, path):
    return machine.succeed(f"git --git-dir=/srv/{project}.git show {branch}:{path}")


start_all()
machine.wait_for_unit("switchboard-gateway.service")
machine.wait_for_unit("switchboard-relay.service")
machine.wait_for_open_port(8411)
machine.wait_for_open_port(8413)

with subtest("reverseEngineering: a session opens a sample of the project, and holds it"):
    add_project("firmware", "re", {"README": "hello"})
    machine.succeed(f"curl -sf -X PUT {OWNER} --data-binary {shlex.quote(SAMPLE)} {PORTAL}/api/v1/projects/firmware/samples/boot.bin")
    first = open_session("firmware", "agent/first")
    # A tool in no list needs a unit, so a new tool of the server fails closed.
    assert "needs a unit" in refused("firmware", first, "rename", {"address": "0x8000", "name": "reset"})
    assert SAMPLE in call("firmware", first, "open", {"sample": "boot.bin"})
    second = open_session("firmware", "agent/second")
    assert "sample:boot.bin is held by branch agent/first" in refused("firmware", second, "open", {"sample": "boot.bin"})

with subtest("reverseEngineering: a call becomes a record in the notes of the sample, and reaches the remote"):
    call("firmware", first, "rename", {"address": "0x8000", "name": "reset"})
    call("firmware", first, "unit_submit", {"unit": "sample:boot.bin"})
    name = f"notes/{SHA8}/{first.split('.')[0]}.jsonl"
    record = json.loads(remote_file("firmware", "agent/first", name).splitlines()[0])
    assert (record["addr"], record["kind"], record["value"]) == ("0x8000", "name", "reset"), record

with subtest("eda: a session holds the board that it edits, and no other session can"):
    add_project(
        "deck",
        "eda",
        {"boards/main/main.kicad_pcb": "main 1", "boards/io/io.kicad_pcb": "io 1", "interfaces/link.json": "{}"},
    )
    first = open_session("deck", "agent/main")
    listed = call("deck", first, "list_units", {})
    for unit in ["board:main", "board:io", "iface:link"]:
        assert unit in listed, listed
    call("deck", first, "write", {"path": "boards/main/main.kicad_pcb", "content": "main 2"})
    second = open_session("deck", "agent/io")
    edit = {"path": "boards/main/main.kicad_pcb", "content": "main 3"}
    assert "board:main is held by branch agent/main" in refused("deck", second, "write", edit)
    call("deck", second, "write", {"path": "boards/io/io.kicad_pcb", "content": "io 2"})

with subtest("eda: an interface is shared state, and its owner gets the change requests"):
    call("deck", second, "request_change", {"target": "iface:link", "text": "Add a pin"})
    assert "Add a pin" in call("deck", first, "list_changes", {})

with subtest("eda: a submit runs the check through the engine, and the board reaches the remote"):
    assert "switchboard-server" in call("deck", first, "dial", {})
    call("deck", first, "unit_submit", {"unit": "board:main"})
    assert remote_file("deck", "agent/main", "boards/main/main.kicad_pcb") == "main 2"

with subtest("eda: the portal renders the commit"):
    commit = machine.succeed("git --git-dir=/srv/deck.git rev-parse agent/main").strip()
    portal("POST", f"/api/v1/projects/deck/renders/{commit}")
    machine.wait_until_succeeds(
        f"curl -sf {OWNER} {PORTAL}/api/v1/projects/deck/renders/{commit} | grep -q '\"state\":\"ready\"'", timeout=60
    )
    assert "main 2" in portal("GET", f"/local/views/eda/images/deck/{commit}/main.svg")
