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
| `gateway.path` | None | More packages on the gateway's `PATH` |
| `gateway.stopTimeout` | `5min` | The time for a stop. Each live session pushes its work first. |

The module sets `stateDir` to `/var/lib/switchboard` and `git` to the git of nixpkgs. You can change both.

### Warning: run only servers that you trust

In this version, each session server runs in the gateway's service, as the user `switchboard`. The gateway puts each server in its own process group, and does nothing more to isolate it. Thus a server can do all that the gateway can do:

- Read the relay's secret in `/run/credentials/switchboard-gateway.service`, and call the relay API with it
- Read and change the whole state directory: every project, session, workspace, sample and the audit log
- Send signals to the gateway and to the servers of other sessions

Thus a server must be trusted code. Do not use a server that runs code from an untrusted agent or repository. Isolation of each server under a separate user is not in this version.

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

| Option | Default | Meaning |
|---|---|---|
| `relay.enable` | `false` | Runs the `switchboard-relay` service as the user `switchboard-relay` |
| `relay.settings` | None | The config of [relay.md](relay.md), section 2, as Nix |
| `relay.secretFile` | Required | A file outside the Nix store with the secret of the gateway's relay listener |
| `relay.supplementaryGroups` | None | Groups of the relay's user, such as a group that may read the deploy keys |

## 4. Secrets

The module writes each config to the Nix store. Every user of the host can read the Nix store, so put no secret in `settings`. The module loads each secret file as a systemd credential. The config then names the credential's path in `/run/credentials`. A secret file must not be in the Nix store: the module refuses it.

## 5. Stop and reset

When the gateway stops, each live session makes a WIP commit and pushes it. Then the gateway stops each server. Before a host reset, drain the host in the portal. When the portal says "Safe to reset", no work is left on the host.

When the gateway stops without its end path, the next start ends the orphaned sessions. See [gateway.md](gateway.md), section 13.

## 6. The VM test

`nix flake check` runs `checks.<system>.vm`. One VM runs the gateway, the relay and a bare repository for the remote.

| Step | Check |
|---|---|
| 1 | The portal API adds a project |
| 2 | A save reaches the remote through the relay |
| 3 | After a SIGKILL of the gateway, the restarted gateway pushes the orphan's work |
| 4 | A drain ends the live session with a push, then says that the host is safe to reset |
| 5 | The audit log has the owner's actions and the sessions |

The test needs KVM. On a host without KVM, it is very slow.
