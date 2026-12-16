# The NixOS module: the gateway and the relay as two systemd services (docs/nixos.md).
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
  credential = unit: name: "/run/credentials/${unit}.service/${name}";

  gatewaySettings = lib.recursiveUpdate cfg.gateway.settings (
    lib.optionalAttrs (cfg.gateway.relaySecretFile != null) {
      relay.secretFile = credential gatewayUnit "relay-secret";
    }
  );
  relaySettings = cfg.relay.settings // {
    secretFile = credential relayUnit "relay-secret";
  };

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
      ];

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

      # Trust: in this version, each session server runs in this unit, as the gateway's user. The gateway gives a
      # server its own process group only. So a server can read the relay-secret credential and the whole state
      # directory, and send signals to the gateway. Session servers must be trusted code (docs/nixos.md, section 2).
      systemd.services.${gatewayUnit} = {
        description = "Switchboard gateway";
        wantedBy = [ "multi-user.target" ];
        after = [ "network-online.target" ];
        wants = [ "network-online.target" ];
        path = [ pkgs.git ] ++ cfg.gateway.path;
        serviceConfig = hardening // {
          ExecStart = "${lib.getExe cfg.package} gateway -config ${json.generate "gateway.json" gatewaySettings}";
          User = "switchboard";
          Group = "switchboard";
          StateDirectory = lib.mkIf (cfg.gateway.settings.stateDir == "/var/lib/switchboard") "switchboard";
          StateDirectoryMode = "0700";
          ReadWritePaths = [ "-${cfg.gateway.settings.stateDir}" ];
          LoadCredential = lib.optional (
            cfg.gateway.relaySecretFile != null
          ) "relay-secret:${cfg.gateway.relaySecretFile}";
          Restart = "on-failure";
          RestartSec = "5s";
          # SIGTERM to the gateway only: it stops each session's server itself, after the WIP push.
          KillMode = "mixed";
          TimeoutStopSec = cfg.gateway.stopTimeout;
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
          ExecStart = "${lib.getExe cfg.package} relay -config ${json.generate "relay.json" relaySettings}";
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
