# NixOS module

This document tells you how to run the gateway and the relay on NixOS. The flake gives the module as `nixosModules.default`.

## 1. Add the flake

```nix
{
  inputs.switchboard.url = "github:Altirix/switchboard";

  outputs = { nixpkgs, switchboard, ... }: {
    nixosConfigurations.hub = nixpkgs.lib.nixosSystem {
      system = "x86_64-linux";
      modules = [ switchboard.nixosModules.default ./switchboard.nix ];
    };
  };
}
```

## 2. The gateway

```nix
{ lib, pkgs, ... }:
{
  services.switchboard.gateway = {
    enable = true;
    relaySecretFile = "/run/secrets/switchboard-relay";
    settings = {
      listen = "127.0.0.1:8411";
      relay.listen = "10.0.0.5:8412";
      portal = {
        listen = "127.0.0.1:8413";
        trustedProxies = [ "127.0.0.1" ];
        publicNames = [ "portal.example" ];
      };
      kinds.firmware = {
        capabilities = [ "workspace" "relay" ];
        workspace = "git";
        projects = true;
        server.command = [ (lib.getExe pkgs.my-mcp-server) "--root" "{workspace}" ];
      };
    };
  };
}
```

| Option | Default | Meaning |
|---|---|---|
| `gateway.enable` | `false` | Runs the `switchboard-gateway` service as the user `switchboard` |
| `gateway.settings` | None | The config of [gateway.md](gateway.md), section 3, as Nix |
| `gateway.relaySecretFile` | None | A file outside the Nix store with the relay's secret. Set it with `settings.relay.listen`. |
| `gateway.hubTokenFile` | None | On a peer: a file outside the Nix store with the hub's token. Set it with `settings.portal.hub`. |
| `gateway.peerTokenFiles` | None | On the hub: for each peer of `settings.portal.peers`, a file outside the Nix store with its token |
| `gateway.hostTokenDir` | `/var/lib/switchboard-host-tokens` | On the hub: the folder of the token files of the hosts that the Hosts page adds. It must be outside the Nix store. The module sets `settings.portal.hostTokenDir` to it. |
| `gateway.profiles` | None | On the hub: the servers outside Switchboard that a scope's key may also open. Each has `description`, `paths`, `web` and `data`. The module puts them in `settings.portal.profiles`. See [gateway.md](gateway.md), section 10.4. |
| `gateway.path` | None | More packages on the gateway's `PATH` |
| `gateway.stopTimeout` | `5min` | The time for a stop. Each live session pushes its work first. |

The module sets `stateDir` to `/var/lib/switchboard` and `git` to the git of nixpkgs. You can change both.

### Config check at build time

The module checks the config of each service when the system builds. It runs `switchboard <service> -check` on the gateway, runner and relay configs. Thus a bad `settings` fails `nixos-rebuild`, and the build log names each problem. The service still starts from the same config file in the Nix store.

The check runs in the build sandbox, so it checks only the config. The secret files, the state folders, the sockets and the ports are checked when the service starts. See [gateway.md](gateway.md), section 2.1.

| Option | Default | Meaning |
|---|---|---|
| `checkConfig` | `true` | Checks each config when the system builds. The check runs the package on the build machine, so set `false` when you cross-compile. |

### Warning: run only servers that you trust

Without the runner (section 4), each session server runs in the gateway's service, as the user `switchboard`. The gateway puts each server in its own process group, and does nothing more to isolate it. Thus a server can do all that the gateway can do:

- Read the relay's secret in `/run/credentials/switchboard-gateway.service`, and call the relay API with it
- Read and change the whole state directory: every project, session, workspace, sample and the audit log
- Send signals to the gateway and to the servers of other sessions

Thus a server must be trusted code. To run a server that you do not fully trust, turn on the runner.

### Upgrade to scopes

Version 0.5 adds scopes (see [gateway.md](gateway.md), section 10.4). An upgrade breaks no agent: `scopes` is `optional` by default. A request with no scope from the edge works as before.

1. Upgrade the hub and the peers. The hub sends each peer its scopes at its next read.
2. On the hub, add a scope for each project that exists. A new project gets its own scope with a key.
3. Give each agent its scope's key. On the edge, add the check of each MCP location, as in the nginx example.
4. Set the edge to pass `X-Switchboard-Scope`, and list the edge in `settings.trustedProxies`.
5. When every agent uses a key, set `settings.scopes = "required"` on each gateway. Then a request with no scope from the edge gets HTTP 403.

```nix
services.switchboard.gateway = {
  profiles.docs = {
    description = "Datasheets";
    paths = [ "/docs/" ];
  };
  settings = {
    trustedProxies = [ "192.0.2.1" ];
    scopes = "required";
  };
};
```

The hub keeps the scopes in `state.db` in its state folder. Back it up with the state folder. It holds no key, only the hash of each key.

## 3. The relay

Run the relay where the deploy keys are.

```nix
{
  services.switchboard.relay = {
    enable = true;
    secretFile = "/run/secrets/switchboard-relay";
    supplementaryGroups = [ "deploy-keys" ];
    settings = {
      gateway = "http://10.0.0.5:8412";
      sshCommand = "ssh -i /run/secrets/deploy-key -o IdentitiesOnly=yes";
    };
  };
}
```

To let the relay make a key for each project, set `settings.deployKeys = true` and leave `-i` out of `sshCommand`. See [relay.md](relay.md), section 5.

| Option | Default | Meaning |
|---|---|---|
| `relay.enable` | `false` | Runs the `switchboard-relay` service as the user `switchboard-relay` |
| `relay.settings` | None | The config of [relay.md](relay.md), section 2, as Nix |
| `relay.secretFile` | Required | A file outside the Nix store with the secret of the gateway's relay listener |
| `relay.supplementaryGroups` | None | Groups of the relay's user, such as a group that may read the deploy keys |

## 4. The runner

The runner starts each session's server in a transient systemd unit of its own. Turn it on with the gateway:

```nix
{
  services.switchboard.runner = {
    enable = true;
    kinds.firmware = {
      memoryMax = "2G";
      tasksMax = "512";
    };
  };
}
```

| Option | Default | Meaning |
|---|---|---|
| `runner.enable` | `false` | Runs the `switchboard-runner` service as root. It dials a socket of the gateway. |
| `runner.user` | `switchboard-server` | The user of each server. The module makes it, in the group `switchboard-units`. |
| `runner.kinds.<name>.user` | `runner.user` | The user of this kind's servers. You make this user, in the group `switchboard-units`. It cannot be root or `switchboard`. |
| `runner.kinds.<name>.lan` | `false` for a kind with `web`, else `true` | The kind's servers may reach the local network, each port of this host, and any DNS server. See "Kinds that read the web" below. |
| `runner.localNetworks` | The private, link-local and multicast ranges | The networks that a kind without `lan` cannot reach |
| `runner.nameservers` | The local resolver of this host, else `networking.nameservers` | The DNS servers that a kind without `lan` may ask |
| `runner.kinds.<name>.memoryMax` | None | The cap of `MemoryMax` of each unit of the kind. The owner can set a lower limit in the portal. |
| `runner.kinds.<name>.tasksMax` | None | The cap of `TasksMax` of each unit of the kind. The owner can set a lower limit in the portal. |
| `runner.slice.memoryMax` | `80%` | The `MemoryMax` of `switchboard.slice`, for all the runner's units together. `null` sets no limit. |
| `runner.slice.tasksMax` | None | The `TasksMax` of `switchboard.slice` |
| `runner.slice.cpuWeight` | None | The `CPUWeight` of `switchboard.slice`, against the other slices |
| `runner.slice.cpuQuota` | None | The `CPUQuota` of `switchboard.slice`, such as `400%` for four CPUs |
| `runner.firewall` | `true` | The units' users cannot connect to the gateway's ports on this host. It needs nftables or the NixOS firewall. |

The gateway listens on `/run/switchboard-gateway/runner.sock`. Only the user `switchboard` and root may enter that folder. The runner dials the socket as root, so root listens on no socket. The unit `switchboard-runner-token` makes a new token for the runner at each boot. The gateway and the runner each get it as a credential. The runner starts after the gateway, and stops before it. A stopping runner stops its units. The gateway then commits and pushes the work of each session. The runner checks each request against its config. The config comes from the module, not from the gateway. The runner then starts the unit `switchboard-<session>.service`:

- The server runs as the user of its kind, not as the user `switchboard`.
- The state directory is an empty tmpfs. The server sees only its own session folder and the samples, read only.
- The unit has the usual systemd hardening, and no capabilities. It has its own PID namespace, so it cannot see the processes of other units.
- The unit cannot connect to the gateway's ports (`runner.firewall`).
- The gateway can stop the unit through the runner. The runner stops only the units that it started.
- The unit is in `switchboard.slice`. The module makes this slice with the limits of `runner.slice`.

Thus a server cannot read the relay's secret, other sessions, or the audit log. It cannot send signals to the gateway.

The gateway trusts the edge by its address, such as `127.0.0.1`. The servers run on the same host, in the host's network. Without `runner.firewall`, a server could connect to the portal as the edge and act as the owner. With nftables, the module adds the table `switchboard-units`. Else it adds the iptables chain `switchboard-units` to the NixOS firewall. Each refuses the units' users the ports of `listen`, `portal.listen`, `relay.listen` and `runners.listen`. The same table or chain holds the rules for the kinds that read the web.

The module copies the commands of each kind from `gateway.settings.kinds` into the runner's config. These are the server, the servers of the endpoints, the sidecars, the cache's builder and a render view's builder. The runner starts only these commands, with only their `env` and the gateway's `SWITCHBOARD_` variables. You write each command once, in the gateway's settings. A kind of a remote runner is not in the local runner's config.

The units have the group `switchboard-units`. The gateway is in that group too, but its own group is `switchboard`. Thus no unit can open a file of the gateway through its group. The gateway shares only the folder `projects` of its state folder. At its first start, it gives that folder an ACL for `switchboard-units`. With many files on a slow disk, this can take minutes. Each new file in it gets the ACL too.

The file system of the state folder must support POSIX ACLs. ext4, XFS and Btrfs do. On ZFS, set `acltype=posixacl` on the dataset first. Without ACLs, the gateway does not start, and its log says why.

#### Kinds that read the web

A browser opens pages that you do not trust. A hostile page could use it to attack the other machines of your network, such as the router. So a kind with `web = true` cannot reach these from the runner of the gateway's host:

- The networks of `runner.localNetworks`
- Each port of this host, on each of its addresses
- Each DNS server that is not in `runner.nameservers`

So a server of such a kind cannot speak to its own helper processes on a port. Use pipes or a unix socket, as Playwright and the browser preset do. If the host gets its DNS servers from DHCP, set `runner.nameservers`. The build fails while the list is empty.

The firewall knows a unit by its user. So such a kind runs as the user `switchboard-web`, not as `runner.user`. When you set its `user`, no kind that may reach the local network can have the same user.

To allow a kind to reach the local network, set `lan`:

```nix
services.switchboard.runner.kinds.playwright.lan = true;
```

You can set `lan = false` for another kind too. The build warns when `runner.kinds` names a kind that this runner does not run, as the setting then does nothing. If your network has public addresses, such as an IPv6 prefix of your provider, add them to `runner.localNetworks`. The option replaces the default list, so give the whole list. The rule is a part of `runner.firewall`. A remote runner has the same rules (section 4.1).

With the runner, each sidecar also runs in a unit of its own, as the servers' user. See docs/gateway.md, section 15.

The limits of a kind apply to each unit. The limits of `runner.slice` apply to all the units together: servers, sidecars, the probe and the cache builds. Set the slice's `memoryMax` below the memory of the machine. Then the sessions cannot take memory from the gateway, the relay and the system. At the limit, the kernel kills a process in the slice. See docs/gateway.md, section 15.2.

A sidecar can give a session's display to the portal on its socket (docs/gateway.md, section 10.3). The module needs nothing more for it. Set `view.web` to the noVNC folder, `"${pkgs.novnc}/share/webapps/novnc"`. The socket folder belongs to the group `switchboard-units`. Give websockify `--unix-listen-mode=0660`, so that the group can connect to the socket.

### 4.1 A remote runner

A remote runner runs kinds on another host than the gateway. It dials the gateway, so the gateway's host opens no connection. See [gateway.md](gateway.md), section 16.

On the gateway's host, set `settings.runners` and the secret files of the runners:

```nix
{
  services.switchboard.gateway = {
    runnerTokenFiles.web = "/run/secrets/switchboard-runner-web";
    runnersCertFile = "/run/secrets/switchboard-runners.crt";
    runnersKeyFile = "/run/secrets/switchboard-runners.key";
    settings = {
      kinds.browser.capabilities = [ "sidecars" ];
      runners = {
        listen = "0.0.0.0:8403";
        remote.web.kinds = [ "browser" ];
      };
    };
  };
}
```

| Option | Default | Meaning |
|---|---|---|
| `gateway.runnerTokenFiles.<name>` | None | A file outside the Nix store with the token of the runner `<name>`, at least 32 characters. Name each runner of `settings.runners.remote`. |
| `gateway.runnersCertFile`, `gateway.runnersKeyFile` | None | The certificate and key of `settings.runners.listen`, in PEM, outside the Nix store |
| `gateway.openRunnersFirewall` | `true` | Opens the TCP port of `settings.runners.listen` in the firewall |

On the runner's host, set `runner.remote`. The kinds have their commands here, not in the gateway's config:

```nix
{
  services.switchboard.runner.remote = {
    enable = true;
    gateway = "https://gateway.example.internal:8403";
    name = "web";
    tokenFile = "/run/secrets/switchboard-runner-web";
    caFile = "/etc/ssl/switchboard-ca.pem";
    kinds.browser = {
      memoryMax = "1500M";
      server.command = [ "/run/current-system/sw/bin/browser-mcp" ];
    };
  };
}
```

| Option | Default | Meaning |
|---|---|---|
| `runner.remote.enable` | `false` | Runs the `switchboard-remote-runner` service as root |
| `runner.remote.gateway` | Required | The gateway's `https://host:port` |
| `runner.remote.name` | Required | The runner's name in the gateway's `settings.runners.remote` |
| `runner.remote.tokenFile` | Required | A file outside the Nix store with the same token as the gateway's |
| `runner.remote.caFile`, `runner.remote.certSha256` | None | How the runner checks the gateway's certificate. Set one of them. |
| `runner.remote.insecure` | `false` | Plain TCP, for tests only |
| `runner.remote.stateDir` | `/var/lib/switchboard-runner` | The sessions' folders and sockets |
| `runner.remote.reconnectGrace` | `2m` | How long the sessions wait for the gateway when the connection drops |
| `runner.remote.user` | `switchboard-server` | The user of the kinds with `lan`, unless a kind sets its own. The module makes it, in the group `switchboard-runner`. |
| `runner.remote.kinds.<name>` | None | `user`, `memoryMax`, `tasksMax`, `server`, `sidecars` and `sharedTmp`, as in gateway.md, section 16 |
| `runner.remote.kinds.<name>.lan` | `false` | The kind's servers may reach the local network, each port of this host, and any DNS server |
| `runner.remote.firewall` | `true` | The units' users cannot connect to the gateway's port, and the kinds without `lan` cannot reach the local network. It needs nftables or the NixOS firewall. |

The runner opens no port. It loads the token and the CA file as systemd credentials. Its units are in `switchboard.slice`, with the limits of `runner.slice`. The build checks the runner's config with `switchboard remote-runner -check`.

The firewall rejects each connection to the gateway's port from the users of the kinds. Thus a session's server cannot speak to the gateway in the runner's place. With nftables, the rules are in the table `switchboard-runner`. Else they are in a chain of the NixOS firewall with that name. With neither, the build fails until you set `runner.remote.firewall = false`.

The runner's host does not know which kinds read the web: only the gateway's config says it. So no kind of a remote runner can reach the local network, unless you set its `lan`. The rules are those of "Kinds that read the web" in section 4, with the same `runner.localNetworks` and `runner.nameservers`. Such a kind runs as the user `switchboard-web`.

### 4.2 A browser kind from the preset

`services.switchboard.presets.browser` makes a browser kind with a live view of each session (docs/design.md,
section 14d). It is for a server such as Playwright's MCP server, in headed mode.

| The preset sets | Value |
|---|---|
| Workspace | `scratch`, with projects |
| `web` | `true`, so a scope with it cannot hold data or git (gateway.md, section 10.4) |
| Display | The sidecar `display` runs `switchboard-display`: Xvnc on a free display, then websockify on the sidecar's socket |
| View | `vnc` with the sidecar, and noVNC's files |
| `sharedTmp` | `true`. The display's socket and its X cookie are in the session's own `/tmp`. |
| Servers | Each server runs through `switchboard-display run`. It sets `DISPLAY` and `XAUTHORITY`. |

Xvnc listens on no TCP port and no abstract socket. A server needs the session's X cookie to use the display.

| Argument | Default | Meaning |
|---|---|---|
| `server` | Required | The server of the project's own endpoint: an absolute path, then the arguments |
| `endpoints` | None | More endpoints, by name, each with its own server command |
| `geometry` | `1280x800` | The size of the display |
| `env` | None | The servers' environment. The preset adds `HOME`. |
| `extra` | None | More values of the gateway's kind, such as `maxSessions` |

The result has `kind`, the whole kind for the runner of the gateway's host. It also has `gateway` and `runner`, the two
halves for a remote runner:

```nix
{ config, pkgs, ... }:
let
  browser = config.services.switchboard.presets.browser {
    server = [ "${pkgs.playwright-mcp}/bin/mcp-server-playwright" "--browser" "chromium" ];
    endpoints.firefox = [ "${pkgs.playwright-mcp}/bin/mcp-server-playwright" "--browser" "firefox" ];
  };
in
{
  # On the gateway's host:
  services.switchboard.gateway.settings.kinds.playwright = browser.gateway;
  # On the runner's host:
  services.switchboard.runner.remote.kinds.playwright = browser.runner // { memoryMax = "2G"; };
}
```

Check the server's own arguments for headed mode.

### 4.3 A reverse engineering kind from the preset

`services.switchboard.presets.reverseEngineering` makes a kind for a server such as REA (docs/design.md, section 14d).
Its result has only `kind`: a git workspace cannot run on a remote runner.

| The preset sets | Value |
|---|---|
| Workspace | `git`, with projects and the relay. The gateway needs `relay.listen`. |
| `store` | The owner uploads the samples, and each session reads them in the folder `SWITCHBOARD_SAMPLES` |
| `data` | `true`, so a scope with it cannot read the web (gateway.md, section 10.4) |
| `units` | One for each sample, with the folder `notes/<first 8 of its sha256>/` |

| Argument | Default | Meaning |
|---|---|---|
| `server` | Required | The server: an absolute path, then the arguments |
| `endpoints` | None | More endpoints, by name, each with its own server command |
| `env` | None | The servers' environment. The preset adds `HOME`. |
| `claims`, `readOnly` | None | The tools whose argument a claim must cover, and the tools that change nothing (gateway.md, section 11) |
| `records` | None | The tools whose calls become records in the sample's notes. It is `records.tools` of gateway.md, section 11.5. |
| `cache` | None | How to build the analysis cache of a sample (gateway.md, section 9.1) |
| `extra` | None | More values of the kind. They win over the preset's. |

```nix
services.switchboard.gateway.settings.kinds.rea =
  (config.services.switchboard.presets.reverseEngineering {
    server = [ "${rea}/bin/rea" "mcp" ];
    env.GHIDRA_HEADLESS_MAXMEM = "2G";
    extra.maxSessions = 4;
  }).kind;
```

Without `claims` and `readOnly`, a session can call each tool of the server with no unit. It then calls `claim_unit`
before it writes the notes of a sample. With `readOnly`, a tool in neither list needs a unit.

A capability with a section of its own comes with that section. For example, `extra.sidecars` also turns on `sidecars`.
A list in `extra` replaces the preset's list.

### 4.4 An EDA kind from the preset

`services.switchboard.presets.eda` makes a kind for a server such as KiCad's. Its result has only `kind`, too. It sets
a `git` workspace, with projects and the relay. It also takes `server`, `endpoints`, `env`, `claims`, `readOnly` and
`extra`, as in section 4.3.

| Argument | Default | Meaning |
|---|---|---|
| `engine` | None | The headless engine of each session, as a sidecar: `command`, and `env`, `ready` or `startTimeout`. Its socket is `{sidecar.engine.socket}`. |
| `boards` | None | Patterns of the board files. Each board gives the unit `board:<file name without its ending>`, which covers the board's folder. |
| `interfaces` | None | Patterns of the interface files. Each file is the shared unit `iface:<file name without its ending>`, which every board needs. |
| `checks` | None | The server's tools that must pass before a unit is ready (gateway.md, section 11.3) |
| `render` | None | How to draw the images of a commit: `command`, `env` and `version` (gateway.md, section 10.3) |

```nix
services.switchboard.gateway.settings.kinds.kicad =
  (config.services.switchboard.presets.eda {
    server = [ "${kicad-mcp}/bin/kicad-mcp" ];
    env.KICAD_API_SOCKET = "ipc://{sidecar.engine.socket}";
    claims = [ { tool = "file_write"; arg = "path"; kind = "path"; } ];
    engine = {
      command = [ "${kicad}/bin/kicad-cli" "api-server" "--socket" "{sidecar.engine.socket}" ];
      startTimeout = "2m";
    };
    boards = [ "boards/*/*.kicad_pcb" ];
    interfaces = [ "interfaces/*.json" ];
  }).kind;
```

Rules for the files:

1. Give each board a folder of its own. Two boards in one folder give units that overlap.
2. Put each board and interface file in a folder. A file at the top of the repository gives no unit, so nothing guards
   it.
3. Give each board its own file name, and each interface too. Of two files with one name, only the first gives a unit.

## 5. Secrets

The module writes each config to the Nix store. Every user of the host can read the Nix store, so put no secret in `settings`. The module loads each secret file as a systemd credential. The config then names the credential's path in `/run/credentials`. A secret file must not be in the Nix store: the module refuses it.

The tokens of the hosts that the Hosts page adds are not credentials. They are files in `gateway.hostTokenDir`, so you can add a host with no rebuild. With the default, systemd makes the folder with mode 0700, and the user `switchboard` owns it. Write each file with mode 0600 or 0400, owned by `switchboard`. With a secrets tool, set the file's path in that folder and its owner to `switchboard`. The file can be a link to the tool's own folder. For example, with sops-nix:

```nix
sops.secrets."host-lab4" = {
  owner = "switchboard";
  mode = "0400";
  path = "/var/lib/switchboard-host-tokens/lab4";
};
```

Then give `lab4` as the token file on the Hosts page. The gateway also writes to the folder once, to move the tokens of an older `hosts.json`. See [gateway.md](gateway.md), section 10.1.

## 6. Stop and reset

When the gateway stops, each live session makes a WIP commit and pushes it. Then the gateway stops each server. Before a host reset, drain the host in the portal. When the portal says "Safe to reset", no work is left on the host.

When the gateway stops without its end path, the next start ends the orphaned sessions. See [gateway.md](gateway.md), section 13.

### 6.1 A health check at the edge

The gateway's `GET /readyz` on `settings.listen` gives HTTP 503 when a new session cannot start, or while the host drains. See [gateway.md](gateway.md), section 12.3. The module does not use it. Give it to the edge, so that the edge stops sending sessions to a host that is not ready. For example, with Caddy:

```nix
services.caddy.virtualHosts."mcp.example.com".extraConfig = ''
  reverse_proxy 127.0.0.1:8411 {
    health_uri /readyz
    health_interval 10s
  }
'';
```

A relay that does not call is only a warning in the body. It does not give HTTP 503, as new sessions still start. Watch `warnings` in your monitoring to see it. The probe needs no token, and it tells only the names and the states of its checks. To see why a check fails, run `curl http://127.0.0.1:8411/readyz?verbose` on the host. Set `settings.minFreeSpace` to change the free space that the `space` check asks for.

## 7. The VM test

`nix flake check` runs `checks.<system>.vm`, `checks.<system>.vm-runner`, `checks.<system>.vm-remote`, `checks.<system>.vm-presets`, `checks.<system>.vm-edge` and `checks.<system>.vm-browser`. It also runs `checks.<system>.config-check`, with no VM. That check builds a system with a good config of each service, and one with a bad config. The bad config must fail the build, and the log must name each problem. One VM runs the gateway, the relay and a bare repository for the remote. In `vm-runner`, the runner starts each server.

| Step | Check |
|---|---|
| 1 | The portal API adds a project. Then `GET /readyz` gives HTTP 200. |
| 2 | The new project has a scope and a key. The edge's check answers 200 on its path, 403 on another project's path, and 401 with no key. A scope with a web profile and a project that pushes is refused. The gateway refuses a scope that does not hold the project. |
| 3 | A save reaches the remote through the relay |
| 4 | Only in `vm-runner`: the server runs as `switchboard-server` in the group `switchboard-units`, and sees only its own session folder. That group can open no file outside the shared folders. |
| 5 | After a SIGKILL of the gateway, the restarted gateway pushes the orphan's work |
| 6 | A drain ends the live session with a push, then says that the host is safe to reset. `GET /readyz` gives HTTP 503 during the drain, and HTTP 200 after the resume. |
| 7 | The audit log has the owner's actions and the sessions |
| 8 | Only in `vm-runner`: a save reads a folder with mode 0700 that the server made, and the end of the session deletes it. After a SIGKILL of the runner, its next run stops the units that it left. |

`vm-remote` has two machines. The machine `gateway` runs the gateway. The machine `remote` runs a remote runner that dials the gateway over TLS:

| Step | Check |
|---|---|
| 1 | The runner connects. The portal shows it and its kind, and the `runners` check of `GET /readyz` passes. |
| 2 | The runner listens on no port |
| 3 | A session's server and sidecar run on `remote`, as `switchboard-server`, in the runner's folders. Nothing runs on `gateway`. |
| 4 | The units have the runner's cap of `tasksMax` and are in `switchboard.slice` |
| 5 | The units' user cannot connect to the gateway's port. The runner's own user can. |
| 6 | The end of the session stops its units and deletes its folders on `remote` |
| 7 | The audit names the runner of the session |

`vm-presets` runs a kind of `presets.reverseEngineering` and one of `presets.eda`, with the relay and the local runner.
Small servers stand in for REA and KiCad:

| Step | Check |
|---|---|
| 1 | The portal API adds a project of each kind |
| 2 | A session opens a sample and holds its unit. Another session cannot open it. A tool in no list needs a unit. |
| 3 | A call of a mapped tool becomes a record in the sample's notes. A submit brings it to the remote. |
| 4 | A session holds the board that it edits. Another session cannot edit it, but can edit the other board. |
| 5 | A change request for an interface shows in the other session |
| 6 | A submit runs the check through the engine, and the board reaches the remote |
| 7 | The portal renders the commit |

`vm-edge` has nginx and the edge on one machine, and two small MCP servers on two others:

| Step | Check |
|---|---|
| 1 | A call goes through nginx and the edge to its server. No header of the client goes with it. |
| 2 | A denied tool is not in the list, and a call to it is refused |
| 3 | Only the group of a socket can connect |
| 4 | The edge cannot reach a server that is not in `allowedAddresses` |
| 5 | The journal and the metrics name the client and the tool |
| 6 | A request to a stopped edge starts it. After a restart of the server, the next call works. |

`vm-browser` runs a browser kind from `presets.browser`, with Playwright's MCP server and the local runner:

| Step | Check |
|---|---|
| 1 | The portal API adds a project of the kind |
| 2 | Through MCP, the browser opens a page of a second machine, and its snapshot holds the page's text |
| 3 | The browser cannot open that page at an address of the local network, or a page of its own host |
| 4 | Step 3 again, with the rules of nftables in place of those of iptables |
| 5 | The portal passes the session's display WebSocket on to its sidecar: HTTP 101 |
| 6 | Xvnc has no abstract X socket and no TCP port |

The test needs KVM. On a host without KVM, it is very slow.

## 8. The edge

The edge serves MCP servers outside Switchboard, behind the reverse proxy ([edge.md](edge.md)). Run it on the host of the reverse proxy.

```nix
{
  services.switchboard.edge = {
    enable = true;
    sockets.mcp.group = "nginx";
    sockets.probe = {
      group = "probe";
      client = "probe";
    };
    allowedAddresses = [ "192.0.2.20" ];
    settings = {
      metrics = "127.0.0.1:15020";
      servers.time.url = "http://192.0.2.20:8090/mcp";
      paths."/time/mcp" = {
        servers = [ "time" ];
        requestsPerMinute = 120;
      };
    };
  };
}
```

| Option | Default | Meaning |
|---|---|---|
| `edge.enable` | `false` | Runs the `switchboard-edge` service as a dynamic user |
| `edge.settings` | None | The config of [edge.md](edge.md), section 2, as Nix, without `listeners` |
| `edge.sockets.<name>.group` | Required | The group that can connect to `/run/switchboard-edge/<name>.sock` |
| `edge.sockets.<name>.client` | `null` | The name of each caller of the socket. `null` takes it from `X-MCP-Client`. |
| `edge.allowedAddresses` | `null` | The addresses that the edge may reach. `null` sets no limit. Add your DNS server when a `url` has a host name. |

systemd holds the sockets. During a restart of the edge, new requests wait, and running calls get 30 seconds to end.
