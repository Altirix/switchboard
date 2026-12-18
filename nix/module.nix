# The NixOS module: the gateway, the runner and the relay as systemd services (docs/nixos.md).
#
# Each service gets its config as one JSON file in the Nix store. Secrets never go in it: the module loads each
# secret file as a systemd credential, and the config names the credential's path.
{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.services.switchboard;
  json = pkgs.formats.json { };

  gatewayUnit = "switchboard-gateway";
  relayUnit = "switchboard-relay";
  runnerUnit = "switchboard-runner";
  runnerSocket = "/run/${runnerUnit}/runner.sock";
  credential = unit: name: "/run/credentials/${unit}.service/${name}";

  # The hub's token on a peer, and each peer's token on the hub (docs/gateway.md, section 10.1).
  portalSettings = cfg.gateway.settings.portal or { };
  hubTokens = lib.optionalAttrs (cfg.gateway.hubTokenFile != null) {
    "hub-token" = cfg.gateway.hubTokenFile;
  };
  peerTokens = lib.mapAttrs' (
    name: file: lib.nameValuePair "peer-${name}-token" file
  ) cfg.gateway.peerTokenFiles;
  # Each part sets values that the module owns. foldl' with recursiveUpdate keeps the parts that share a key.
  gatewaySettings = lib.foldl' lib.recursiveUpdate cfg.gateway.settings [
    (lib.optionalAttrs (cfg.gateway.relaySecretFile != null) {
      relay.secretFile = credential gatewayUnit "relay-secret";
    })
    (lib.optionalAttrs (portalSettings ? hub) {
      portal.hub.tokenFile = credential gatewayUnit "hub-token";
    })
    # The hub reads the token files of the hosts that the owner adds in the portal from this folder.
    (lib.optionalAttrs (portalSettings != { }) {
      portal.hostTokenDir = cfg.gateway.hostTokenDir;
    })
    # The profiles that a scope may open, on the hub (docs/gateway.md, section 10.4).
    (lib.optionalAttrs (cfg.gateway.profiles != { }) {
      portal.profiles = cfg.gateway.profiles;
    })
    (lib.optionalAttrs (portalSettings ? peers) {
      portal.peers = lib.mapAttrs (name: _: {
        tokenFile = credential gatewayUnit "peer-${name}-token";
      }) portalSettings.peers;
    })
    # The gateway gets the runner's caps, to check the owner's limits and to show them.
    (lib.optionalAttrs cfg.runner.enable {
      runner = {
        socket = runnerSocket;
        caps = lib.mapAttrs (
          _:
          builtins.intersectAttrs {
            memoryMax = null;
            tasksMax = null;
          }
        ) cfg.runner.kinds;
      };
    })
  ];
  # The runner's config (docs/nixos.md, section 4): each kind of the gateway, with its user and limits.
  runnerSettings = {
    socket = runnerSocket;
    socketGroup = "switchboard";
    inherit (cfg.gateway.settings) stateDir;
    group = "switchboard";
    systemdRun = "${config.systemd.package}/bin/systemd-run";
    systemctl = "${config.systemd.package}/bin/systemctl";
    kinds = lib.mapAttrs (name: _: { user = cfg.runner.user; } // (cfg.runner.kinds.${name} or { })) (
      cfg.gateway.settings.kinds or { }
    );
  };
  relaySettings = cfg.relay.settings // {
    secretFile = credential relayUnit "relay-secret";
  };

  # The config file of each service, in the Nix store.
  gatewayConfig = json.generate "gateway.json" gatewaySettings;
  runnerConfig = json.generate "runner.json" runnerSettings;
  relayConfig = json.generate "relay.json" relaySettings;

  # A build step that checks a config file with `-check`, so a bad config fails the build of the system, not the
  # start of the service. It runs in the build sandbox, so it checks the config only: the service checks the host
  # (files, sockets, ports) when it starts.
  checkConfig =
    role: file:
    pkgs.runCommandLocal "switchboard-${role}-config-check" { } ''
      ${lib.getExe cfg.package} ${role} -check -config ${file}
      touch $out
    '';

  # Settings that both services share. Each service may run a child as its own user, so it gets a private /tmp.
  hardening = {
    NoNewPrivileges = true;
    PrivateTmp = true;
    PrivateDevices = true;
    ProtectSystem = "strict";
    ProtectHome = true;
    ProtectKernelTunables = true;
    ProtectKernelModules = true;
    ProtectKernelLogs = true;
    ProtectControlGroups = true;
    ProtectClock = true;
    ProtectHostname = true;
    RestrictSUIDSGID = true;
    RestrictRealtime = true;
    RestrictNamespaces = true;
    LockPersonality = true;
    RestrictAddressFamilies = [
      "AF_UNIX"
      "AF_INET"
      "AF_INET6"
    ];
    SystemCallArchitectures = "native";
    UMask = "0077";
  };
in
{
  options.services.switchboard = {
    package = lib.mkOption {
      type = lib.types.package;
      description = "The switchboard package.";
    };

    checkConfig = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Check the config of each service with `-check` when the system builds, so a bad `settings` fails the build.
        The check runs the package on the build machine: turn it off when you cross-compile.
      '';
    };

    gateway = {
      enable = lib.mkEnableOption "the Switchboard gateway";

      settings = lib.mkOption {
        inherit (json) type;
        default = { };
        description = ''
          The gateway's config, as in docs/gateway.md, section 3. The module sets `stateDir` and `git`.
          Put no secret here: the config goes in the Nix store.
        '';
      };

      relaySecretFile = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
        example = "/run/secrets/switchboard-relay";
        description = ''
          A file outside the Nix store with the relay's shared secret. Set it when `settings.relay.listen` is set.
        '';
      };

      hubTokenFile = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
        example = "/run/secrets/switchboard-hub";
        description = ''
          On a peer: a file outside the Nix store with the token that the hub sends. Set it when `settings.portal.hub`
          is set.
        '';
      };

      peerTokenFiles = lib.mkOption {
        type = lib.types.attrsOf lib.types.str;
        default = { };
        example = {
          rea = "/run/secrets/switchboard-peer-rea";
        };
        description = ''
          On the hub: for each peer in `settings.portal.peers`, a file outside the Nix store with the token that the
          peer expects.
        '';
      };

      hostTokenDir = lib.mkOption {
        type = lib.types.str;
        default = "/var/lib/switchboard-host-tokens";
        description = ''
          On the hub: the folder outside the Nix store with a token file for each host that the owner adds in the
          portal. The Hosts page names a file in it. Each file holds one token, with mode 0600 or 0400, and the
          gateway's user must read it. The module makes the default folder with mode 0700.
        '';
      };

      profiles = lib.mkOption {
        type = lib.types.attrsOf (
          lib.types.submodule {
            options = {
              description = lib.mkOption {
                type = lib.types.str;
                default = "";
                description = "What the server does, for the scope forms.";
              };
              paths = lib.mkOption {
                type = lib.types.listOf lib.types.str;
                description = ''
                  The edge's paths of the server. A path matches from its start, and `*` matches any characters, `/`
                  too. End a prefix with `/`.
                '';
              };
              web = lib.mkOption {
                type = lib.types.bool;
                default = false;
                description = "The server's tools read untrusted content from the web.";
              };
              data = lib.mkOption {
                type = lib.types.bool;
                default = false;
                description = "The server's tools reach the owner's private data.";
              };
            };
          }
        );
        default = { };
        example = {
          docs = {
            description = "Datasheets";
            paths = [ "/docs/" ];
          };
          web = {
            description = "Fetch web pages";
            paths = [ "/fetch/mcp" ];
            web = true;
          };
        };
        description = ''
          On the hub: the privileged servers outside Switchboard that a scope's key may also open. The owner picks
          them for each scope in the portal. A scope cannot mix a `web` profile with a `data` profile, or with a
          project that pushes to git or holds data.
        '';
      };

      path = lib.mkOption {
        type = lib.types.listOf lib.types.package;
        default = [ ];
        description = "Packages on the gateway's PATH. A kind's server gets only its own `server.env`.";
      };

      stopTimeout = lib.mkOption {
        type = lib.types.str;
        default = "5min";
        description = "The time that a stop may take. Each live session makes a WIP commit and a push first.";
      };
    };

    runner = {
      enable = lib.mkEnableOption ''
        the Switchboard runner. It starts each session's server as a systemd unit, as its own user, with only its
        own session folder in view
      '';

      user = lib.mkOption {
        type = lib.types.str;
        default = "switchboard-server";
        description = "The user of each server. The module makes it, in the group switchboard.";
      };

      kinds = lib.mkOption {
        type = lib.types.attrsOf (
          lib.types.submodule {
            options = {
              user = lib.mkOption {
                type = lib.types.nullOr lib.types.str;
                default = null;
                description = "The user of this kind's servers, instead of `runner.user`. You make it.";
              };
              memoryMax = lib.mkOption {
                type = lib.types.nullOr lib.types.str;
                default = null;
                example = "2G";
                description = "The cap of MemoryMax of each server's unit. The owner can set a lower limit in the portal.";
              };
              tasksMax = lib.mkOption {
                type = lib.types.nullOr lib.types.str;
                default = null;
                example = "512";
                description = "The cap of TasksMax of each server's unit. The owner can set a lower limit in the portal.";
              };
            };
          }
        );
        default = { };
        description = "Limits for each kind of the gateway, by name.";
        apply = lib.mapAttrs (_: k: lib.filterAttrs (_: v: v != null) k);
      };

      slice = {
        memoryMax = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = "80%";
          example = "16G";
          description = ''
            The MemoryMax of `switchboard.slice`, as systemd writes it. All the runner's units together get no more.
            At the limit, the kernel kills a process in the slice. null sets no limit.
          '';
        };
        tasksMax = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "4096";
          description = "The TasksMax of `switchboard.slice`: the processes and threads of all the runner's units together.";
        };
        cpuWeight = lib.mkOption {
          type = lib.types.nullOr lib.types.ints.positive;
          default = null;
          example = 50;
          description = "The CPUWeight of `switchboard.slice`, against the other slices of the machine.";
        };
        cpuQuota = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "400%";
          description = "The CPUQuota of `switchboard.slice`. 100% is one CPU.";
        };
      };
    };

    relay = {
      enable = lib.mkEnableOption "the Switchboard relay";

      settings = lib.mkOption {
        inherit (json) type;
        default = { };
        description = ''
          The relay's config, as in docs/relay.md, section 2. The module sets `stateDir`, `git` and `secretFile`.
          Put no secret here: the config goes in the Nix store.
        '';
      };

      secretFile = lib.mkOption {
        type = lib.types.str;
        example = "/run/secrets/switchboard-relay";
        description = "A file outside the Nix store with the shared secret of the gateway's relay listener.";
      };

      supplementaryGroups = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [ ];
        description = "Groups of the relay's user, such as a group that may read the deploy keys.";
      };
    };
  };

  config = lib.mkMerge [
    (lib.mkIf cfg.gateway.enable {
      assertions = [
        {
          assertion = (cfg.gateway.settings.relay or { } ? listen) == (cfg.gateway.relaySecretFile != null);
          message = "services.switchboard.gateway: set relaySecretFile when, and only when, settings.relay.listen is set.";
        }
        {
          assertion =
            cfg.gateway.relaySecretFile == null || !lib.hasPrefix builtins.storeDir cfg.gateway.relaySecretFile;
          message = "services.switchboard.gateway.relaySecretFile must not be in the Nix store.";
        }
        {
          assertion = (portalSettings ? hub) == (cfg.gateway.hubTokenFile != null);
          message = "services.switchboard.gateway: set hubTokenFile when, and only when, settings.portal.hub is set.";
        }
        {
          assertion = lib.attrNames (portalSettings.peers or { }) == lib.attrNames cfg.gateway.peerTokenFiles;
          message = "services.switchboard.gateway: peerTokenFiles must name each peer of settings.portal.peers, and no other.";
        }
        {
          assertion = lib.all (f: !lib.hasPrefix builtins.storeDir f) (
            lib.attrValues (hubTokens // peerTokens)
          );
          message = "services.switchboard.gateway: hubTokenFile and peerTokenFiles must not be in the Nix store.";
        }
        {
          assertion =
            lib.hasPrefix "/" cfg.gateway.hostTokenDir
            && !lib.hasPrefix builtins.storeDir cfg.gateway.hostTokenDir;
          message = "services.switchboard.gateway.hostTokenDir must be an absolute path outside the Nix store.";
        }
      ];

      system.checks = lib.optional cfg.checkConfig (checkConfig "gateway" gatewayConfig);

      services.switchboard.gateway.settings = {
        stateDir = lib.mkDefault "/var/lib/switchboard";
        git = lib.mkDefault (lib.getExe pkgs.git);
      };

      users.users.switchboard = {
        isSystemUser = true;
        group = "switchboard";
        home = cfg.gateway.settings.stateDir;
      };
      users.groups.switchboard = { };

      # Trust: without the runner, each session server runs in this unit, as the gateway's user. The gateway gives a
      # server its own process group only. So a server can read the relay-secret credential and the whole state
      # directory, and send signals to the gateway. Session servers must then be trusted code (docs/nixos.md,
      # section 2). With the runner, each server runs in a unit of its own (section 4).
      systemd.services.${gatewayUnit} = {
        description = "Switchboard gateway";
        wantedBy = [ "multi-user.target" ];
        after = [ "network-online.target" ] ++ lib.optional cfg.runner.enable "${runnerUnit}.service";
        requires = lib.optional cfg.runner.enable "${runnerUnit}.service";
        wants = [ "network-online.target" ];
        path = [ pkgs.git ] ++ cfg.gateway.path;
        serviceConfig = hardening // {
          ExecStart = "${lib.getExe cfg.package} gateway -config ${gatewayConfig}";
          User = "switchboard";
          Group = "switchboard";
          StateDirectory =
            lib.optional (cfg.gateway.settings.stateDir == "/var/lib/switchboard") "switchboard"
            ++ lib.optional (
              portalSettings != { } && cfg.gateway.hostTokenDir == "/var/lib/switchboard-host-tokens"
            ) "switchboard-host-tokens";
          StateDirectoryMode = "0700";
          # The gateway writes the token folder only to move the tokens of an older hosts.json (docs/nixos.md).
          ReadWritePaths = [
            "-${cfg.gateway.settings.stateDir}"
          ]
          ++ lib.optional (portalSettings != { }) "-${cfg.gateway.hostTokenDir}";
          # With the runner, the session folders are shared with the servers' group.
          UMask = if cfg.runner.enable then "0007" else "0077";
          LoadCredential =
            lib.optional (cfg.gateway.relaySecretFile != null) "relay-secret:${cfg.gateway.relaySecretFile}"
            ++ lib.mapAttrsToList (name: file: "${name}:${file}") (hubTokens // peerTokens);
          Restart = "on-failure";
          RestartSec = "5s";
          # SIGTERM to the gateway only: it stops each session's server itself, after the WIP push.
          KillMode = "mixed";
          TimeoutStopSec = cfg.gateway.stopTimeout;
        };
      };
    })

    (lib.mkIf cfg.runner.enable {
      assertions = [
        {
          assertion = cfg.gateway.enable;
          message = "services.switchboard.runner needs the gateway on the same machine.";
        }
        {
          assertion = cfg.runner.user != "root";
          message = "services.switchboard.runner.user must not be root.";
        }
      ];

      system.checks = lib.optional cfg.checkConfig (checkConfig "runner" runnerConfig);

      users.users.${cfg.runner.user} = {
        isSystemUser = true;
        group = "switchboard";
      };

      # Each unit of the runner runs in this slice (internal/runner: Slice). Its limits are for all the units
      # together. Each unit has its own limits below them.
      systemd.slices.switchboard = {
        description = "Switchboard sessions, sidecars, probes and cache builds";
        sliceConfig = lib.filterAttrs (_: v: v != null) {
          MemoryMax = cfg.runner.slice.memoryMax;
          TasksMax = cfg.runner.slice.tasksMax;
          CPUWeight = cfg.runner.slice.cpuWeight;
          CPUQuota = cfg.runner.slice.cpuQuota;
        };
      };

      # The runner runs as root, so it can start units as another user. It takes requests only from the group
      # switchboard, and sets each unit's user, limits and mounts from this config (docs/design.md, section 6.5).
      systemd.services.${runnerUnit} = {
        description = "Switchboard runner";
        wantedBy = [ "multi-user.target" ];
        serviceConfig = {
          ExecStart = "${lib.getExe cfg.package} runner -config ${runnerConfig}";
          RuntimeDirectory = runnerUnit;
          RuntimeDirectoryMode = "0755";
          UMask = "0077";
          NoNewPrivileges = true;
          ProtectSystem = "strict";
          ProtectHome = true;
          PrivateTmp = true;
          RestrictAddressFamilies = [ "AF_UNIX" ];
          IPAddressDeny = "any";
          Restart = "on-failure";
          RestartSec = "5s";
        };
      };
    })

    (lib.mkIf cfg.relay.enable {
      assertions = [
        {
          assertion = !lib.hasPrefix builtins.storeDir cfg.relay.secretFile;
          message = "services.switchboard.relay.secretFile must not be in the Nix store.";
        }
      ];

      system.checks = lib.optional cfg.checkConfig (checkConfig "relay" relayConfig);

      services.switchboard.relay.settings = {
        stateDir = lib.mkDefault "/var/lib/switchboard-relay";
        git = lib.mkDefault (lib.getExe pkgs.git);
      };

      users.users.switchboard-relay = {
        isSystemUser = true;
        group = "switchboard-relay";
        home = cfg.relay.settings.stateDir;
      };
      users.groups.switchboard-relay = { };

      systemd.services.${relayUnit} = {
        description = "Switchboard relay";
        wantedBy = [ "multi-user.target" ];
        after = [ "network-online.target" ] ++ lib.optional cfg.gateway.enable "${gatewayUnit}.service";
        wants = [ "network-online.target" ];
        path = [
          pkgs.git
          pkgs.openssh
        ];
        serviceConfig = hardening // {
          ExecStart = "${lib.getExe cfg.package} relay -config ${relayConfig}";
          User = "switchboard-relay";
          Group = "switchboard-relay";
          SupplementaryGroups = cfg.relay.supplementaryGroups;
          StateDirectory = lib.mkIf (
            cfg.relay.settings.stateDir == "/var/lib/switchboard-relay"
          ) "switchboard-relay";
          StateDirectoryMode = "0700";
          ReadWritePaths = [ "-${cfg.relay.settings.stateDir}" ];
          LoadCredential = [ "relay-secret:${cfg.relay.secretFile}" ];
          Restart = "on-failure";
          RestartSec = "5s";
        };
      };
    })
  ];
}
