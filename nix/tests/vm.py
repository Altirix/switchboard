# The script of the VM test (nix/tests/vm.nix). `machine` and `start_all` come from the NixOS test driver. vm.nix
# sets RUNNER.
import json
import shlex

MCP = "http://127.0.0.1:8411/app/mcp"
PORTAL = "http://127.0.0.1:8413"
READY = "http://127.0.0.1:8411/readyz"
HEADERS = "-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream'"


def portal(method, path, body=None):
    data = "" if body is None else " -d " + shlex.quote(json.dumps(body))
    return machine.succeed(
        f"curl -sf -X {method} -H 'X-Forwarded-User: owner' -H 'X-Portal-Request: 1' "
        f"-H 'Content-Type: application/json'{data} {PORTAL}{path}"
    )


def handle(sid):
    # The Mcp-Session-Id is the session's handle, a dot and its secret. Paths, units and the portal use the handle.
    return sid.split(".")[0]


def open_session(branch, mcp=MCP):
    body = {
        "jsonrpc": "2.0",
        "id": 0,
        "method": "initialize",
        "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "vm-test", "version": "1"}},
    }
    out = machine.succeed(
        f"curl -sf -D - -o /dev/null {HEADERS} -d {shlex.quote(json.dumps(body))} '{mcp}?branch={branch}'"
    )
    for line in out.splitlines():
        if line.lower().startswith("mcp-session-id:"):
            return line.split(":", 1)[1].strip()
    raise Exception("no session id in: " + out)


def check(key, path):
    """The edge's check of a scope key: gives the status and the scope header."""
    auth = f"-H 'Authorization: Bearer {key}' " if key else ""
    out = machine.succeed(
        f"curl -s -D - -o /dev/null {auth}-H 'X-Original-URI: {path}' {PORTAL}/_scope/check"
    )
    status = int(out.split()[1])
    scope = ""
    for line in out.splitlines():
        if line.lower().startswith("x-switchboard-scope:"):
            scope = line.split(":", 1)[1].strip()
    return status, scope


def initialize_as(scope):
    """Sends initialize to app with a scope from the edge, and gives the HTTP status."""
    body = {
        "jsonrpc": "2.0",
        "id": 0,
        "method": "initialize",
        "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "vm-test", "version": "1"}},
    }
    return machine.succeed(
        f"curl -s -o /dev/null -w '%{{http_code}}' {HEADERS} -H 'X-Switchboard-Scope: {scope}' "
        f"-d {shlex.quote(json.dumps(body))} '{MCP}?branch=agent/scoped'"
    ).strip()


def rpc(sid, method, params, mcp=MCP):
    body = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
    return json.loads(
        machine.succeed(f"curl -sf {HEADERS} -H 'Mcp-Session-Id: {sid}' -d {shlex.quote(json.dumps(body))} {mcp}")
    )


def call(sid, tool, args, mcp=MCP):
    reply = rpc(sid, "tools/call", {"name": tool, "arguments": args}, mcp)
    assert "result" in reply and not reply["result"].get("isError"), reply
    return reply["result"]["content"][0]["text"]


def remote_file(branch, path):
    return machine.succeed(f"git --git-dir=/srv/remote.git show {branch}:{path}").strip()


start_all()

with subtest("the stand-in for GitHub"):
    machine.succeed(
        "git init -q --bare -b main /srv/remote.git",
        "git init -q -b main /tmp/seed",
        "echo hello > /tmp/seed/README",
        "git -C /tmp/seed add README",
        "git -C /tmp/seed -c user.name=t -c user.email=t@example.com commit -q -m first",
        "git -C /tmp/seed push -q /srv/remote.git main",
        "chown -R switchboard-relay /srv/remote.git",
    )

with subtest("the services start"):
    machine.wait_for_unit("switchboard-gateway.service")
    machine.wait_for_unit("switchboard-relay.service")
    machine.wait_for_open_port(8411)
    machine.wait_for_open_port(8413)

with subtest("a project is data"):
    created = json.loads(portal("POST", "/api/v1/projects", {"name": "app", "kind": "code", "repo": "/srv/remote.git"}))
    machine.wait_until_succeeds("test -e /var/lib/switchboard/projects/app/cache.git/refs/heads/main", timeout=60)
    KEY = created["scope"]["key"]
    assert created["scope"]["scope"]["name"] == "app", created
    assert KEY.startswith("sbk_"), created

with subtest("a scope key: the edge's check opens its project only"):
    portal("POST", "/api/v1/projects", {"name": "other", "kind": "code"})
    assert check(KEY, "/app/mcp") == (200, "app"), check(KEY, "/app/mcp")
    assert check(KEY, "/other/mcp")[0] == 403
    assert check("", "/app/mcp")[0] == 401
    assert check("sbk_not-a-key", "/app/mcp")[0] == 401
    # The store holds only the key's hash, in the database or its write-ahead log.
    machine.fail(f"grep -qF -- '{KEY}' /var/lib/switchboard/state.db*")
    assert machine.succeed("stat -c %a /var/lib/switchboard/state.db").strip() == "600"

with subtest("a scope cannot mix web reading with a project that pushes to git"):
    reply = machine.succeed(
        "curl -s -X POST -H 'X-Forwarded-User: owner' -H 'X-Portal-Request: 1' -H 'Content-Type: application/json' "
        f"""-d '{{"name":"mixed","members":[{{"host":"local","project":"app"}}],"profiles":["web"]}}' {PORTAL}/api/v1/scopes"""
    )
    assert "cannot mix web reading" in reply and "pushes to git" in reply, reply

with subtest("the gateway refuses a scope that does not hold the project"):
    assert initialize_as("other") == "403"
    assert initialize_as("app") == "200"

with subtest("the readiness probe passes, and its relay warning passes once the relay calls"):
    machine.wait_until_succeeds(f"curl -sf {READY} | jq -e '.warnings[] | select(.name == \"relay\") | .ok'", timeout=60)
    ready = json.loads(machine.succeed(f"curl -sf {READY}"))
    names = [c["name"] for c in ready["checks"]]
    assert ready["ready"] and ("runner" in names) == RUNNER, ready

with subtest("a host's token file: the gateway's file in a folder of root is taken, a file of root is not"):
    portal("POST", "/api/v1/hosts", {"name": "rea", "url": "http://192.0.2.14:8102", "tokenFile": "of-gateway"})
    reply = machine.succeed(
        "curl -s -X POST -H 'X-Forwarded-User: owner' -H 'X-Portal-Request: 1' -H 'Content-Type: application/json' "
        f"""-d '{{"name":"kicad","url":"http://192.0.2.15:8102","tokenFile":"of-root"}}' {PORTAL}/api/v1/hosts"""
    )
    assert "token file of-root: cannot open it" in reply, reply

if RUNNER:
    with subtest("the owner sets a limit below the cap of Nix"):
        limits = json.loads(portal("PUT", "/api/v1/kinds/code/limits", {"memoryMax": "", "tasksMax": "256"}))
        assert limits == {"cap": {"tasksMax": 512}, "set": {"tasksMax": 256}}, limits
        machine.fail(
            "curl -sf -X PUT -H 'X-Forwarded-User: owner' -H 'X-Portal-Request: 1' -H 'Content-Type: application/json' "
            f"""-d '{{"tasksMax":"513"}}' {PORTAL}/api/v1/kinds/code/limits"""
        )

with subtest("a save reaches the remote through the relay"):
    sid = open_session("agent/vm")
    call(sid, "write", {"path": "a.txt", "content": "one"})
    assert "Saved" in call(sid, "workspace_save", {"message": "add a"})
    machine.wait_until_succeeds("git --git-dir=/srv/remote.git rev-parse --verify agent/vm", timeout=60)
    assert remote_file("agent/vm", "a.txt") == "one"
    # The gateway made this file. With the runner, the server is another user, and writes it through its group.
    call(sid, "write", {"path": "README", "content": "changed"})
    call(sid, "workspace_save", {"message": "change README"})
    machine.wait_until_succeeds("git --git-dir=/srv/remote.git show agent/vm:README | grep -qx changed", timeout=60)

with subtest("the server reaches its sidecar"):
    assert call(sid, "dial", {}) == ("switchboard-server" if RUNNER else "switchboard"), call(sid, "dial", {})

if RUNNER:
    with subtest("the runner: the server has its own user and sees only its own session folder"):
        seen = json.loads(call(sid, "look", {"path": "/var/lib/switchboard/projects/app"}))
        assert seen["user"] == "switchboard-server", seen
        assert seen["cwd"].endswith(f"/sessions/{handle(sid)}/work"), seen
        assert seen["names"] == ["sessions"], seen
        seen = json.loads(call(sid, "look", {"path": "/var/lib/switchboard/projects/app/sessions"}))
        assert seen["names"] == [handle(sid)], seen
        seen = json.loads(call(sid, "look", {"path": "/var/lib/switchboard"}))
        assert seen["names"] == ["projects", "sock"], seen
        seen = json.loads(call(sid, "look", {"path": "/var/lib/switchboard/sock"}))
        assert seen["names"] == [handle(sid)], seen
        machine.succeed(f"systemctl is-active switchboard-{handle(sid).lower()}.service")
        machine.succeed(f"systemctl is-active switchboard-sidecar-{handle(sid).lower()}-engine.service")

    with subtest("the runner: the units' group is not the gateway's, and opens only the files of the projects"):
        for unit in [f"switchboard-{handle(sid).lower()}", f"switchboard-sidecar-{handle(sid).lower()}-engine"]:
            got = machine.succeed(f"systemctl show -p Group --value {unit}.service").strip()
            assert got == "switchboard-units", (unit, got)
        assert machine.succeed("id -Gn switchboard-server").split() == ["switchboard-units"]
        work = f"/var/lib/switchboard/projects/app/sessions/{handle(sid)}/work"
        assert "group:switchboard-units:rw" in machine.succeed(f"getfacl -cp {work}/README")
        # The runner makes the folders sock and probe for the units.
        got = machine.succeed(
            "cd /var/lib/switchboard && find . \\( -path ./projects -o -path ./sock -o -path ./probe \\) -prune "
            "-o -type f -perm /060 -print"
        ).strip()
        assert got == "", got

    with subtest("the runner: each unit has its own processes, so it cannot open another unit's /proc/<pid>/root"):
        seen = json.loads(call(sid, "look", {"path": "/proc"}))
        pids = sorted(int(n) for n in seen["names"] if n.isdigit())
        assert 1 in pids, seen
        sidecar = handle(sid).lower()
        sidecar_pid = int(machine.succeed(f"systemctl show -p MainPID --value switchboard-sidecar-{sidecar}-engine.service").strip())
        server_pid = int(machine.succeed(f"systemctl show -p MainPID --value switchboard-{sidecar}.service").strip())
        assert server_pid not in pids and sidecar_pid not in pids, (pids, server_pid, sidecar_pid)

    with subtest("the runner: a server's user cannot reach the gateway's runner socket"):
        # The runner of the host dials the gateway, so root listens on no socket. Only the gateway's user and root
        # may enter the folder of the gateway's socket.
        probe = (
            "import socket; s = socket.socket(socket.AF_UNIX)\n"
            "try: s.connect('/run/switchboard-gateway/runner.sock'); print('open')\nexcept PermissionError: print('denied')"
        )
        unit_user = "setpriv --reuid=switchboard-server --regid=switchboard-units --clear-groups"
        got = machine.succeed(f"{unit_user} {PYTHON} -c \"{probe}\"").strip()
        assert got == "denied", f"a server's user reached the runner socket: {got}"
        machine.fail("test -e /run/switchboard-runner/runner.sock")

    with subtest("the runner: a server's user cannot reach the gateway's ports, so it cannot act as the edge"):
        # The gateway trusts 127.0.0.1 as the edge. runner.firewall refuses the units' users its ports.
        for port in [8411, 8412, 8413]:
            machine.fail(f"{unit_user} curl -s -m 5 -o /dev/null http://127.0.0.1:{port}/")
        machine.succeed(f"curl -s -m 5 -o /dev/null {READY}")

    with subtest("the runner: the server and its sidecar share one private /tmp"):
        seen = json.loads(call(sid, "look", {"path": "/tmp"}))
        assert "from-sidecar" in seen["names"], seen
        machine.fail("test -e /tmp/from-sidecar")
        tmp = f"/var/lib/switchboard/sock/{handle(sid)}/tmp"
        assert machine.succeed(f"stat -c %a {tmp}").strip() == "1770"
        # The sticky bit of the socket folder keeps the units from swapping tmp for a link before systemd binds it.
        assert machine.succeed(f"stat -c %a /var/lib/switchboard/sock/{handle(sid)}").strip() == "1770"
        machine.succeed(f"test -e {tmp}/from-sidecar")

    with subtest("the runner: the session's units get the owner's limit"):
        for unit in [f"switchboard-{handle(sid).lower()}", f"switchboard-sidecar-{handle(sid).lower()}-engine"]:
            tasks = machine.succeed(f"systemctl show -p TasksMax --value {unit}.service").strip()
            assert tasks == "256", (unit, tasks)

    with subtest("the runner: the session's units sit in one slice, which has the total limits of Nix"):
        for unit in [f"switchboard-{handle(sid).lower()}", f"switchboard-sidecar-{handle(sid).lower()}-engine"]:
            got = machine.succeed(f"systemctl show -p Slice --value {unit}.service").strip()
            assert got == "switchboard.slice", (unit, got)
            # The Resources page reads the unit's cgroup in the slice's folder.
            machine.succeed(f"test -e /sys/fs/cgroup/switchboard.slice/{unit}.service/memory.current")
        memory = machine.succeed("systemctl show -p MemoryMax --value switchboard.slice").strip()
        assert memory.isdigit(), memory
        tasks = machine.succeed("systemctl show -p TasksMax --value switchboard.slice").strip()
        assert tasks == "4096", tasks

with subtest("an endpoint of the project: its own server, only its listed tools, its own workspace"):
    cli = "http://127.0.0.1:8411/app/cli/mcp"
    cli_sid = open_session("agent/cli", cli)
    names = [t["name"] for t in rpc(cli_sid, "tools/list", {}, cli)["result"]["tools"]]
    assert "look" in names and "write" not in names, names
    refused = rpc(cli_sid, "tools/call", {"name": "write", "arguments": {"path": "x", "content": "x"}}, cli)
    assert refused["error"]["code"] == -32602, refused
    seen = json.loads(call(cli_sid, "look", {"path": "."}, cli))
    assert seen["cwd"].endswith(f"/sessions/{handle(cli_sid)}/work"), seen
    if RUNNER:
        assert seen["user"] == "switchboard-server", seen
        machine.succeed(f"systemctl is-active switchboard-{handle(cli_sid).lower()}.service")
        machine.succeed("journalctl -u switchboard-probe-code_cli.service | grep -q .")
    sessions = json.loads(portal("GET", "/api/v1/projects/app/sessions"))
    assert any(s["session"] == handle(cli_sid) and s.get("endpoint") == "cli" for s in sessions), sessions
    machine.succeed(f"curl -sf -X DELETE -H 'Mcp-Session-Id: {cli_sid}' {cli}")

with subtest("a crash: the restarted gateway pushes the orphan's work"):
    call(sid, "write", {"path": "b.txt", "content": "two"})
    machine.succeed("systemctl kill -s KILL switchboard-gateway.service")
    machine.wait_until_succeeds("systemctl is-active switchboard-gateway.service", timeout=60)
    machine.wait_until_succeeds("git --git-dir=/srv/remote.git show agent/vm:b.txt", timeout=120)
    machine.wait_until_succeeds("test ! -e /var/lib/switchboard/projects/app/sessions/" + handle(sid), timeout=60)
    # A new session of a kind on the runner gets HTTP 503 until the restarted gateway has probed the kind.
    machine.wait_until_succeeds(
        f"curl -sf -H 'X-Forwarded-User: owner' {PORTAL}/api/v1/kinds | jq -e '.[] | select(.name == \"code\") | .tools > 0'", timeout=60
    )

with subtest("a drain ends live sessions with a push, then the host is safe to reset"):
    sid = open_session("agent/drain")
    call(sid, "write", {"path": "c.txt", "content": "three"})
    portal("POST", "/api/v1/drain")
    status = machine.succeed(f"curl -s -o /dev/null -w '%{{http_code}}' {READY}").strip()
    assert status == "503", status
    machine.wait_until_succeeds(
        f"curl -sf -H 'X-Forwarded-User: owner' {PORTAL}/api/v1/drain | jq -e .safe", timeout=120
    )
    assert remote_file("agent/drain", "c.txt") == "three"
    machine.fail(f"curl -sf {HEADERS} -d '{{}}' {MCP}")
    portal("DELETE", "/api/v1/drain")
    machine.succeed(f"curl -sf {READY}")

with subtest("the audit log has the owner's actions and the sessions"):
    audit = portal("GET", "/api/v1/audit")
    for action in ["project.create", "scope.create", "session.start", "session.end", "drain", "drain.resume"]:
        assert f'"action":"{action}"' in audit, action

if RUNNER:
    with subtest("the runner: a save reads the files that a server closed to its group, and the session's folder goes"):
        sid = open_session("agent/closed")
        folder = f"/var/lib/switchboard/projects/app/sessions/{handle(sid)}"
        call(sid, "write", {"path": "first/a.txt", "content": "one", "private": True})
        assert machine.succeed(f"stat -c %a {folder}/work/first").strip() == "700"
        assert "Saved" in call(sid, "workspace_save", {"message": "add a closed folder"})
        # The end path saves the second one, and deletes them both.
        call(sid, "write", {"path": "second/b.txt", "content": "two", "private": True})
        machine.succeed(f"curl -sf -X DELETE -H 'Mcp-Session-Id: {sid}' {MCP}")
        machine.wait_until_succeeds(f"test ! -e {folder}", timeout=60)
        machine.wait_until_succeeds("git --git-dir=/srv/remote.git show agent/closed:second/b.txt", timeout=60)
        assert remote_file("agent/closed", "first/a.txt") == "one"

    with subtest("the runner: after a kill, its next run stops the units that it left"):
        sid = open_session("agent/killed")
        call(sid, "write", {"path": "d.txt", "content": "four"})
        sidecar = f"switchboard-sidecar-{handle(sid).lower()}-engine.service"
        first = machine.succeed(f"systemctl show -p InvocationID --value {sidecar}").strip()
        assert first, sidecar
        machine.succeed("systemctl kill -s KILL switchboard-runner.service")
        machine.succeed(f"systemctl is-active {sidecar}")
        machine.wait_until_succeeds(
            f"test \"$(systemctl show -p InvocationID --value {sidecar})\" != {first}", timeout=60
        )
        machine.wait_until_succeeds("journalctl -u switchboard-runner.service | grep -q 'an earlier run of the runner left'")
        machine.wait_until_succeeds(f"curl -sf {READY}", timeout=60)
        # The session's folder is still there: the end path saves its work.
        machine.succeed(f"curl -s -o /dev/null -X DELETE -H 'Mcp-Session-Id: {sid}' {MCP}")
        machine.wait_until_succeeds("git --git-dir=/srv/remote.git show agent/killed:d.txt", timeout=60)
        assert "wrote" in call(open_session("agent/after"), "write", {"path": "e.txt", "content": "five"})

    with subtest("an upgrade: the first start shares the files of an older version, and no more than their modes give"):
        projects = "/var/lib/switchboard/projects"
        machine.succeed("systemctl stop switchboard-gateway.service")
        # Version 0.8.1 left no ACL.
        machine.succeed(
            f"setfacl -Rb {projects}",
            f"install -d -m 0770 -o switchboard -g switchboard {projects}/app/old",
            f"install -m 0660 -o switchboard -g switchboard /dev/null {projects}/app/old/shared",
            f"install -m 0600 -o switchboard -g switchboard /dev/null {projects}/app/old/private",
        )
        machine.succeed("systemctl start switchboard-gateway.service")
        assert "default:group:switchboard-units:rwx" in machine.succeed(f"getfacl -cp {projects}")
        shared = machine.succeed(f"getfacl -cpE {projects}/app/old/shared").splitlines()
        assert "group:switchboard-units:rw-" in shared and "mask::rw-" in shared, shared
        private = machine.succeed(f"getfacl -cpE {projects}/app/old/private").splitlines()
        assert "mask::---" in private, private
