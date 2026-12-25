# The NixOS module: the gateway, the runner, the relay and the edge as systemd services (docs/nixos.md).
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
  edgeUnit = "switchboard-edge";
  runnerUnit = "switchboard-runner";
  remoteUnit = "switchboard-remote-runner";
  remote = cfg.runner.remote;
  tokenUnit = "switchboard-runner-token";
  # The gateway listens on this socket, and the runner of its host dials it as root (docs/nixos.md, section 4). Only
  # the gateway's user and root may enter the folder.
  runnerSocket = "/run/${gatewayUnit}/runner.sock";
  # The token of the runner of the gateway's host. tokenUnit makes it at each boot, so no one has to set it.
  runnerTokenFile = "/run/${tokenUnit}/token";
  credential = unit: name: "/run/credentials/${unit}.service/${name}";

  # The hub's token on a peer, and each peer's token on the hub (docs/gateway.md, section 10.1).
  portalSettings = cfg.gateway.settings.portal or { };
  hubTokens = lib.optionalAttrs (cfg.gateway.hubTokenFile != null) {
    "hub-token" = cfg.gateway.hubTokenFile;
  };
  peerTokens = lib.mapAttrs' (
    name: file: lib.nameValuePair "peer-${name}-token" file
  ) cfg.gateway.peerTokenFiles;
  # The remote runners' tokens, and the certificate of their listener (docs/gateway.md, section 16).
  runnersSettings = cfg.gateway.settings.runners or { };
  runnerTokens = lib.mapAttrs' (
    name: file: lib.nameValuePair "runner-${name}-token" file
  ) cfg.gateway.runnerTokenFiles;
  runnersCert = lib.optionalAttrs (cfg.gateway.runnersCertFile != null) {
    "runners-cert" = cfg.gateway.runnersCertFile;
    "runners-key" = cfg.gateway.runnersKeyFile;
  };
  # The port of runners.listen, such as 8403 of "0.0.0.0:8403".
  runnersPort = lib.toInt (lib.last (lib.splitString ":" runnersSettings.listen));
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
    # The hub serves noVNC's files for the displays of the peers' sessions itself (docs/design.md, section 12.7).
    (lib.optionalAttrs (portalSettings != { } && !(portalSettings ? viewWeb)) {
      portal.viewWeb = "${pkgs.novnc}/share/webapps/novnc";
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
    (lib.optionalAttrs (runnersSettings ? remote) {
      runners.remote = lib.mapAttrs (name: _: {
        tokenFile = credential gatewayUnit "runner-${name}-token";
      }) runnersSettings.remote;
    })
    (lib.optionalAttrs (cfg.gateway.runnersCertFile != null) {
      runners.certFile = credential gatewayUnit "runners-cert";
      runners.keyFile = credential gatewayUnit "runners-key";
    })
    # The runner of the gateway's host dials this socket. It tells the gateway its caps when it connects.
    (lib.optionalAttrs cfg.runner.enable {
      runner = {
        socket = runnerSocket;
        tokenFile = credential gatewayUnit "runner-local-token";
      };
    })
  ];
  # The commands of a gateway's kind that the runner starts (docs/nixos.md, section 4): the server, each endpoint's
  # own server, each sidecar, the cache's builder and a render view's builder. The gateway sends no command, so the
  # runner takes them from the same settings as the gateway: the owner writes them once.
  commandOf =
    c:
    builtins.intersectAttrs {
      command = null;
      env = null;
    } c;
  runnerCommands =
    k:
    {
      server = commandOf (k.server or { });
    }
    // lib.optionalAttrs (k ? sidecars) {
      sidecars = lib.mapAttrs (
        _:
        builtins.intersectAttrs {
          command = null;
          env = null;
          ready = null;
          startTimeout = null;
        }
      ) k.sidecars;
    }
    // lib.optionalAttrs (k.sharedTmp or false) { sharedTmp = true; }
    // lib.optionalAttrs (k ? endpoints) {
      endpoints = lib.mapAttrs (_: e: { server = commandOf e.server; }) (
        lib.filterAttrs (_: e: (e.server or null) != null) k.endpoints
      );
    }
    // lib.optionalAttrs (k ? cache) { cache = commandOf k.cache; }
    // lib.optionalAttrs ((k.view.type or "") == "render") { view = commandOf k.view; };
  # The ports of the gateway's listeners. The local runner's units must not reach them (runner.firewall).
  portOf = listen: lib.last (lib.splitString ":" listen);
  gatewayPorts = lib.unique (
    map portOf (
      lib.filter (l: l != null) [
        (cfg.gateway.settings.listen or null)
        (portalSettings.listen or null)
        ((cfg.gateway.settings.relay or { }).listen or null)
        (runnersSettings.listen or null)
      ]
    )
  );
  # The group of the local runner's units, and the user of the kinds that cannot reach the local network.
  unitGroup = "switchboard-units";
  webUser = "switchboard-web";
  # The kinds that the local runner runs. A remote runner runs the others.
  localKinds = removeAttrs (cfg.gateway.settings.kinds or { }) remoteKinds;
  runnerKind = name: cfg.runner.kinds.${name} or { };
  # A kind that reads the web cannot reach the local network, unless runner.kinds.<name>.lan says so. It runs as a
  # user of its own, as the firewall knows a unit by its user.
  noLan = name: k: !((runnerKind name).lan or (!(k.web or false)));
  userOf = name: k: (runnerKind name).user or (if noLan name k then webUser else cfg.runner.user);
  noLanKinds = lib.filterAttrs noLan localKinds;
  noLanUsers = lib.unique (lib.mapAttrsToList userOf noLanKinds);
  lanUsers = lib.mapAttrsToList userOf (removeAttrs localKinds (lib.attrNames noLanKinds));
  # The users of the local runner's units.
  localUnitUsers = lib.unique ([ cfg.runner.user ] ++ lib.mapAttrsToList userOf localKinds);
  # The kinds of the remote runner. Its host does not know which of them read the web: the gateway's config says it.
  # So each kind cannot reach the local network, unless remote.kinds.<name>.lan says so.
  remoteNoLan = k: !(k.lan or false);
  remoteUserOf = k: k.user or (if remoteNoLan k then webUser else remote.user);
  remoteUsersOf =
    noLan:
    lib.unique (
      map remoteUserOf (lib.filter (k: remoteNoLan k == noLan) (lib.attrValues remote.kinds))
    );
  isV6 = lib.hasInfix ":";
  # The firewall of one runner's units, local or remote, as a part of the system's config: its assertions, and a
  # table of nftables or a chain of the NixOS firewall.
  # - option: the runner's options, for the messages. on: its option firewall.
  # - chain: the name of the table or chain.
  # - users: the users of all its units. They cannot reach the gateway's ports.
  # - fenced: those that cannot reach the local network. shared: those of the kinds that may.
  fence =
    {
      option,
      on,
      chain,
      ports,
      users,
      fenced,
      shared,
    }:
    let
      nftables = config.networking.nftables.enable;
      networks4 = lib.filter (n: !isV6 n) cfg.runner.localNetworks;
      networks6 = lib.filter isV6 cfg.runner.localNetworks;
      nameservers4 = lib.filter (n: !isV6 n) cfg.runner.nameservers;
      nameservers6 = lib.filter isV6 cfg.runner.nameservers;
      set = items: "{ ${lib.concatStringsSep ", " items} }";
      skuid = names: "meta skuid ${set names}";
      dns = "meta l4proto { tcp, udp } th dport 53";
      nftRules =
        lib.optional (ports != [ ]) "${skuid users} tcp dport ${set ports} reject"
        ++ lib.optionals (fenced != [ ]) (
          map (rule: "${skuid fenced} ${rule}") (
            # The host's DNS servers are often on the local network, or on the host itself. No other one may answer.
            lib.optional (nameservers4 != [ ]) "ip daddr ${set nameservers4} ${dns} accept"
            ++ lib.optional (nameservers6 != [ ]) "ip6 daddr ${set nameservers6} ${dns} accept"
            ++ [ "${dns} reject" ]
            ++ lib.optional (networks4 != [ ]) "ip daddr ${set networks4} reject"
            ++ lib.optional (networks6 != [ ]) "ip6 daddr ${set networks6} reject"
            ++ [ "fib daddr type local reject" ]
          )
        );
      # The same rules for iptables, for one user in each.
      iptablesRules =
        let
          rule = tool: user: match: target: ''
            ${tool} -A ${chain} -m owner --uid-owner ${user} ${match} -j ${target}
          '';
          each = f: lib.concatMapStrings f;
          each6 = f: items: lib.optionalString config.networking.enableIPv6 (each f items);
          protocols = [
            "tcp"
            "udp"
          ];
        in
        each (u: each (port: rule "ip46tables" u "-p tcp --dport ${port}" "REJECT") ports) users
        + each (
          u:
          each (
            p:
            each (n: rule "iptables" u "-d ${n} -p ${p} --dport 53" "RETURN") nameservers4
            + each6 (n: rule "ip6tables" u "-d ${n} -p ${p} --dport 53" "RETURN") nameservers6
            + rule "ip46tables" u "-p ${p} --dport 53" "REJECT"
          ) protocols
          + each (n: rule "iptables" u "-d ${n}" "REJECT") networks4
          + each6 (n: rule "ip6tables" u "-d ${n}" "REJECT") networks6
          + rule "ip46tables" u "-m addrtype --dst-type LOCAL" "REJECT"
        ) fenced;
      removeChain = ''
        ip46tables -D OUTPUT -j ${chain} 2>/dev/null || true
        ip46tables -F ${chain} 2>/dev/null || true
        ip46tables -X ${chain} 2>/dev/null || true
      '';
    in
    {
      assertions = [
        {
          assertion = lib.intersectLists fenced shared == [ ];
          message = ''
            services.switchboard.${option}: a kind that may not reach the local network needs a user that no other kind
            has, as the firewall knows a unit by its user. Leave its `user` out, or give it one of its own.
          '';
        }
        {
          assertion = !on || fenced == [ ] || cfg.runner.nameservers != [ ];
          message = ''
            services.switchboard.runner.nameservers is empty: a kind that may not reach the local network could then
            look up no name. Set it to the DNS servers in this host's /etc/resolv.conf.
          '';
        }
        {
          assertion = !on || nftables || config.networking.firewall.enable;
          message = ''
            services.switchboard.${option}.firewall needs networking.nftables.enable or networking.firewall.enable:
            without it, a session's server can reach the gateway's ports and the local network. Set
            ${option}.firewall = false only when another firewall refuses the units' users these.
          '';
        }
      ];

      networking.nftables = lib.mkIf (on && nftables) {
        tables.${chain} = {
          family = "inet";
          content = ''
            chain output {
              type filter hook output priority 0; policy accept;
              ${lib.concatStringsSep "\n    " nftRules}
            }
          '';
        };
        # nft finds each user by its name when it checks the rules at build time. The build sandbox has no such users,
        # so the check sees the user nobody in their place. The host loads the rule with the real users.
        preCheckRuleset =
          lib.concatMapStrings
            (names: ''
              sed -i 's|${skuid names}|${skuid [ "nobody" ]}|' ruleset.conf
            '')
            [
              users
              fenced
            ];
      };
      networking.firewall = lib.mkIf (on && !nftables && config.networking.firewall.enable) {
        extraCommands = ''
          ${removeChain}
          ip46tables -N ${chain}
          ${iptablesRules}
          ip46tables -A OUTPUT -j ${chain}
        '';
        extraStopCommands = removeChain;
      };
    };
  # The kinds that a remote runner runs. The local runner does not start them.
  remoteKinds = lib.concatMap (r: r.kinds or [ ]) (lib.attrValues (runnersSettings.remote or { }));
  # The runner's config (docs/nixos.md, section 4): a shared runner that dials the gateway's socket, and each kind of
  # the gateway, with its user, limits and commands.
  runnerSettings = {
    gateway = "unix:${runnerSocket}";
    shared = true;
    tokenFile = credential runnerUnit "token";
    inherit (cfg.gateway.settings) stateDir;
    group = unitGroup;
    systemdRun = "${config.systemd.package}/bin/systemd-run";
    systemctl = "${config.systemd.package}/bin/systemctl";
    kinds = lib.mapAttrs (
      name: k: { user = userOf name k; } // removeAttrs (runnerKind name) [ "lan" ] // runnerCommands k
    ) localKinds;
  };
  # The remote runner's config (docs/nixos.md, section 4.1): its gateway, its token and CA as credentials, and each
  # kind with its own command, user and limits. The gateway sends no command.
  remoteSettings = lib.filterAttrs (_: v: v != null) {
    inherit (remote)
      gateway
      name
      stateDir
      certSha256
      insecure
      reconnectGrace
      ;
    tokenFile = credential remoteUnit "token";
    caFile = if remote.caFile == null then null else credential remoteUnit "ca";
    group = "switchboard-runner";
    systemdRun = "${config.systemd.package}/bin/systemd-run";
    systemctl = "${config.systemd.package}/bin/systemctl";
    kinds = lib.mapAttrs (_: k: { user = remoteUserOf k; } // removeAttrs k [ "lan" ]) remote.kinds;
  };
  relaySettings = cfg.relay.settings // {
    secretFile = credential relayUnit "relay-secret";
  };

  # The config file of each service, in the Nix store.
  gatewayConfig = json.generate "gateway.json" gatewaySettings;
  runnerConfig = json.generate "runner.json" runnerSettings;
  relayConfig = json.generate "relay.json" relaySettings;
  edgeConfig = json.generate "edge.json" (
    cfg.edge.settings
    // {
      listeners = lib.mapAttrs (
        _: s: { address = "systemd"; } // lib.optionalAttrs (s.client != null) { inherit (s) client; }
      ) cfg.edge.sockets;
    }
  );
  remoteConfig = json.generate "remote-runner.json" remoteSettings;

  # The slice of the runner's units, local or remote (internal/runner: Slice). Its limits are for all the units
  # together. Each unit has its own limits below them.
  slice = {
    description = "Switchboard sessions, sidecars, probes and cache builds";
    sliceConfig = lib.filterAttrs (_: v: v != null) {
      MemoryMax = cfg.runner.slice.memoryMax;
      TasksMax = cfg.runner.slice.tasksMax;
      CPUWeight = cfg.runner.slice.cpuWeight;
      CPUQuota = cfg.runner.slice.cpuQuota;
    };
  };

  # The gateway's own group stays the gateway's: the units have the group switchboard-units. The gateway's process
  # makes files in its own group, so an ACL on the folder of the projects gives the units' group what the mode gives
  # a group. Each new file and folder below gets it too. The setgid bit cannot do this: a copy of a folder with it
  # fails in a unit, as RestrictSUIDSGID refuses the bit. The first start gives the ACL to the files that are there,
  # and to the top folder last, so a start that was cut off begins again. It runs as root, before any unit runs.
  shareProjects = pkgs.writeShellScript "switchboard-share-projects" ''
    set -eu
    PATH=${
      lib.makeBinPath [
        pkgs.acl
        pkgs.coreutils
        pkgs.findutils
        pkgs.gnugrep
      ]
    }
    projects=${lib.escapeShellArg "${cfg.gateway.settings.stateDir}/projects"}
    if getfacl -cp "$projects" 2>/dev/null | grep -qx 'default:group:${unitGroup}:rwx'; then
      exit 0
    fi
    [ -d "$projects" ] || install -d -m 0750 -o switchboard -g switchboard "$projects"
    # -n keeps the mask, so the units' group gets no more than the mode gives a group.
    share=(setfacl -P -n -m g:${unitGroup}:rwX,d:u::rwx,d:g::rwx,d:g:${unitGroup}:rwx,d:m::rwx,d:o::---)
    if ! find "$projects" -mindepth 1 -maxdepth 1 -type d -exec "''${share[@]}" -R {} + || ! "''${share[@]}" "$projects"; then
      echo "the file system of $projects must support POSIX ACLs (docs/nixos.md, section 4)" >&2
      exit 1
    fi
  '';

  # A build step that checks a config file with `-check`, so a bad config fails the build of the system, not the
  # start of the service. It runs in the build sandbox, so it checks the config only: the service checks the host
  # (files, sockets, ports) when it starts.
  checkConfig =
    role: file:
    pkgs.runCommandLocal "switchboard-${role}-config-check" { } ''
      ${lib.getExe cfg.package} ${role} -check -config ${file}
      touch $out
    '';

  # Settings that every service shares. Each service may run a child as its own user, so it gets a private /tmp.
  hardening = {
    Restart = "on-failure";
    RestartSec = "5s";
    SystemCallErrorNumber = "EPERM";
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

  # The gateway, with no runner, runs the servers of the sessions itself, so it gets no syscall filter and keeps its
  # capabilities. Its children are unknown code (docs/nixos.md, section 2). The other services run known code only.
  filtered = {
    SystemCallFilter = [ "@system-service" ];
    CapabilityBoundingSet = "";
  };

  # The runners run as root, to start units as other users. Their own process needs only to own, chmod and read the
  # session folders. The units they start are children of systemd, so these limits do not reach them.
  runnerHardening = hardening // {
    SystemCallFilter = [ "@system-service" ];
    CapabilityBoundingSet = [
      "CAP_CHOWN"
      "CAP_DAC_OVERRIDE"
      "CAP_FOWNER"
    ];
  };
in
{
  options.services.switchboard = {
    presets = lib.mkOption {
      type = lib.types.raw;
      readOnly = true;
      default = import ./presets.nix { inherit pkgs lib; };
      defaultText = lib.literalExpression "import ./presets.nix { inherit pkgs lib; }";
      description = ''
        The presets of kinds (docs/design.md, section 14d). `presets.browser { server = [ ... ]; }` gives a browser
        kind with a live view of each session: `kind` for the gateway's own runner, `gateway` and `runner` for a
        remote runner. `presets.display` is the display helper that it uses. `presets.reverseEngineering` and
        `presets.eda` give `kind` for a server such as REA or KiCad's (docs/nixos.md, sections 4.3 and 4.4).
      '';
    };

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

      runnerTokenFiles = lib.mkOption {
        type = lib.types.attrsOf lib.types.str;
        default = { };
        example = {
          web = "/run/secrets/switchboard-runner-web";
        };
        description = ''
          For each remote runner in `settings.runners.remote`, a file outside the Nix store with its token, at least
          32 characters. The runner's host has the same token.
        '';
      };

      runnersCertFile = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
        example = "/run/secrets/switchboard-runners.crt";
        description = ''
          The certificate of `settings.runners.listen`, in PEM, outside the Nix store. Set it with `runnersKeyFile`
          unless `settings.runners.insecure` is set.
        '';
      };

      runnersKeyFile = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
        example = "/run/secrets/switchboard-runners.key";
        description = "The private key of `runnersCertFile`, in PEM, outside the Nix store.";
      };

      openRunnersFirewall = lib.mkOption {
        type = lib.types.bool;
        default = true;
        description = ''
          Open the TCP port of `settings.runners.listen` in the firewall, so the remote runners can dial the gateway.
          The gateway's host opens no other connection for them.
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
        description = ''
          The user of each server, unless its kind has a user of its own. The module makes it, in the group
          switchboard-units.
        '';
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
              lan = lib.mkOption {
                type = lib.types.nullOr lib.types.bool;
                default = null;
                example = true;
                description = ''
                  Whether this kind's servers may reach the local network: `runner.localNetworks`, each port of this
                  host, and any DNS server. The default is false for a kind with `web`, and true for the others. A kind that may not
                  runs as the user switchboard-web, unless it sets `user`. The rule needs `runner.firewall`.
                '';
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

      localNetworks = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [
          "0.0.0.0/8"
          "10.0.0.0/8"
          "100.64.0.0/10"
          "169.254.0.0/16"
          "172.16.0.0/12"
          "192.168.0.0/16"
          "224.0.0.0/3"
          "fc00::/7"
          "fe80::/10"
          "ff00::/8"
        ];
        description = ''
          The networks that a kind with no LAN cannot reach (`runner.kinds.<name>.lan`): the private, link-local and
          multicast ranges. When your local network has public addresses, such as an IPv6 prefix of your provider, set
          the whole list with your network added.
        '';
      };

      nameservers = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default =
          if config.services.resolved.enable then
            [ "127.0.0.53" ]
          else if config.networking.resolvconf.useLocalResolver then
            [
              "127.0.0.1"
              "::1"
            ]
          else
            config.networking.nameservers;
        defaultText = lib.literalMD "the local resolver of this host when it has one, else `networking.nameservers`";
        example = [ "192.0.2.53" ];
        description = ''
          The addresses of the DNS servers that a kind with no LAN may ask (`runner.kinds.<name>.lan`). The firewall
          refuses it each other DNS server. Set them when the host gets its DNS servers from DHCP.
        '';
      };

      firewall = lib.mkOption {
        type = lib.types.bool;
        default = true;
        description = ''
          Refuse each TCP connection of the units' users to the gateway's ports on this host: `listen`, and
          `portal.listen`, `relay.listen` and `runners.listen` when they are set. The gateway trusts the edge by its
          address, often 127.0.0.1, so a session's server must not reach these ports. It also keeps the kinds with no
          LAN from the local network (`runner.kinds.<name>.lan`). With nftables the module adds a
          table of its own; else it adds iptables rules to the NixOS firewall. With neither, the build fails until
          you set this to false.
        '';
      };

      remote = {
        enable = lib.mkEnableOption ''
          a remote runner on this host. It dials the gateway of another host and runs the kinds of its own config
          there. This host opens no port for it
        '';

        gateway = lib.mkOption {
          type = lib.types.str;
          example = "https://gateway.example.internal:8403";
          description = "The address of the gateway's `runners.listen`: `https://host:port`, or `http://host:port` with `insecure`.";
        };

        name = lib.mkOption {
          type = lib.types.str;
          example = "web";
          description = "The runner's name in the gateway's `runners.remote`.";
        };

        tokenFile = lib.mkOption {
          type = lib.types.str;
          example = "/run/secrets/switchboard-runner-web";
          description = "A file outside the Nix store with the runner's token: the same as the gateway's.";
        };

        caFile = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "/etc/ssl/switchboard-ca.pem";
          description = "The CA certificates that sign the gateway's certificate, in PEM. Set it or `certSha256`.";
        };

        certSha256 = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          description = "The SHA-256 of the gateway's certificate, in hex. The runner accepts only that certificate.";
        };

        insecure = lib.mkOption {
          type = lib.types.bool;
          default = false;
          description = "Plain TCP to the gateway, with no certificate. Only for tests.";
        };

        stateDir = lib.mkOption {
          type = lib.types.str;
          default = "/var/lib/switchboard-runner";
          description = "The folder of the sessions' folders and sockets.";
        };

        reconnectGrace = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "5m";
          description = "How long the runner keeps its sessions when the connection drops. The default is 2m.";
        };

        user = lib.mkOption {
          type = lib.types.str;
          default = "switchboard-server";
          description = ''
            The user of the units of each kind with `lan`, unless the kind sets its own. The module makes it, in the
            group switchboard-runner. The other kinds run as switchboard-web, unless they set `user`.
          '';
        };

        kinds = lib.mkOption {
          inherit (json) type;
          default = { };
          example = {
            browser = {
              memoryMax = "1500M";
              server.command = [ "/run/current-system/sw/bin/browser-mcp" ];
            };
          };
          description = ''
            The kinds of this runner, as in docs/gateway.md, section 16: `user`, `memoryMax`, `tasksMax`, `server`,
            `sidecars` and `sharedTmp`. The commands come from here, never from the gateway. With `lan = true`, the
            kind's servers may reach the local network, as with `runner.kinds.<name>.lan`. The default is false.
          '';
        };

        firewall = lib.mkOption {
          type = lib.types.bool;
          default = true;
          description = ''
            Refuse each connection of the units' users to the port of the gateway. A session's server can then not
            speak to the gateway as the runner. It also keeps the kinds without `lan` from the local network. As
            `runner.firewall`, it needs nftables or the NixOS firewall.
          '';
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

    edge = {
      enable = lib.mkEnableOption "the Switchboard edge: MCP endpoints for servers outside Switchboard";

      settings = lib.mkOption {
        inherit (json) type;
        default = { };
        description = ''
          The edge's config, as in docs/edge.md, section 2. The module sets `listeners` from `sockets`. Put no secret
          here: the config goes in the Nix store.
        '';
      };

      sockets = lib.mkOption {
        type = lib.types.attrsOf (
          lib.types.submodule {
            options = {
              group = lib.mkOption {
                type = lib.types.str;
                example = "nginx";
                description = "The group that may connect. It is trusted to name the client.";
              };
              client = lib.mkOption {
                type = lib.types.nullOr lib.types.str;
                default = null;
                example = "probe";
                description = "The name of each caller of this socket. null takes the name from the header X-MCP-Client.";
              };
            };
          }
        );
        default = { };
        example = {
          mcp.group = "nginx";
        };
        description = "The unix sockets for clients, by name. The path is /run/switchboard-edge/<name>.sock.";
      };

      allowedAddresses = lib.mkOption {
        type = lib.types.nullOr (lib.types.listOf lib.types.str);
        default = null;
        example = [ "192.0.2.20" ];
        description = ''
          The addresses and networks that the edge may reach, as IPAddressAllow of systemd takes them. Loopback is
          always allowed. null sets no limit.
        '';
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
        {
          assertion =
            lib.attrNames (runnersSettings.remote or { }) == lib.attrNames cfg.gateway.runnerTokenFiles;
          message = "services.switchboard.gateway: runnerTokenFiles must name each runner of settings.runners.remote, and no other.";
        }
        {
          assertion =
            (cfg.gateway.runnersCertFile != null) == (cfg.gateway.runnersKeyFile != null)
            && (
              runnersSettings == { }
              || (runnersSettings.insecure or false) != (cfg.gateway.runnersCertFile != null)
            );
          message = "services.switchboard.gateway: set runnersCertFile and runnersKeyFile when settings.runners is set, unless it is insecure.";
        }
        {
          assertion = lib.all (f: !lib.hasPrefix builtins.storeDir f) (
            lib.attrValues (runnerTokens // runnersCert)
          );
          message = "services.switchboard.gateway: runnerTokenFiles, runnersCertFile and runnersKeyFile must not be in the Nix store.";
        }
      ];

      # The remote runners dial the gateway. Its host opens only this port for them.
      networking.firewall.allowedTCPPorts = lib.optional (
        runnersSettings ? listen && cfg.gateway.openRunnersFirewall
      ) runnersPort;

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
        after = [ "network-online.target" ] ++ lib.optional cfg.runner.enable "${tokenUnit}.service";
        requires = lib.optional cfg.runner.enable "${tokenUnit}.service";
        wants = [ "network-online.target" ] ++ lib.optional cfg.runner.enable "${runnerUnit}.service";
        path = [ pkgs.git ] ++ cfg.gateway.path;
        serviceConfig =
          hardening
          // lib.optionalAttrs cfg.runner.enable filtered
          // {
            ExecStart = "${lib.getExe cfg.package} gateway -config ${gatewayConfig}";
            User = "switchboard";
            Group = "switchboard";
            # The servers' files are in the group of the units.
            SupplementaryGroups = lib.optional cfg.runner.enable unitGroup;
            ExecStartPre = lib.optional cfg.runner.enable "+${shareProjects}";
            # The first start sets the ACL of each file of the projects. On a slow disk that can take more than the 90
            # seconds that systemd gives a start by default.
            TimeoutStartSec = lib.mkIf cfg.runner.enable "infinity";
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
            # The folder of the runner's socket.
            RuntimeDirectory = lib.mkIf cfg.runner.enable gatewayUnit;
            RuntimeDirectoryMode = "0700";
            LoadCredential =
              lib.optional (cfg.gateway.relaySecretFile != null) "relay-secret:${cfg.gateway.relaySecretFile}"
              ++ lib.optional cfg.runner.enable "runner-local-token:${runnerTokenFile}"
              ++ lib.mapAttrsToList (name: file: "${name}:${file}") (
                hubTokens // peerTokens // runnerTokens // runnersCert
              );
            # SIGTERM to the gateway only: it stops each session's server itself, after the WIP push.
            KillMode = "mixed";
            TimeoutStopSec = cfg.gateway.stopTimeout;
          };
      };
    })

    # The gateway trusts the edge by its address, often 127.0.0.1. A session's server runs on this host in the host's
    # network, so it must not reach the gateway's ports: it could send the edge's headers and act as the owner in the
    # portal, or name any scope (docs/nixos.md, section 4).
    (lib.mkIf cfg.runner.enable (fence {
      option = "runner";
      on = cfg.runner.firewall;
      chain = "switchboard-units";
      ports = gatewayPorts;
      users = localUnitUsers;
      fenced = noLanUsers;
      shared = [ cfg.runner.user ] ++ lanUsers;
    }))

    (lib.mkIf cfg.runner.enable {
      assertions = [
        {
          assertion = cfg.gateway.enable;
          message = "services.switchboard.runner needs the gateway on the same machine.";
        }
        {
          assertion = lib.all (u: u != "root" && u != "switchboard") (
            localUnitUsers ++ lib.catAttrs "user" (lib.attrValues cfg.runner.kinds)
          );
          message = "services.switchboard.runner: no kind may run as root or as the gateway's user switchboard.";
        }
      ];

      # A setting with a wrong name does nothing. With `lan = false`, the owner would trust a rule that is not there.
      warnings =
        let
          unknown = lib.attrNames (removeAttrs cfg.runner.kinds (lib.attrNames localKinds));
        in
        lib.optional (unknown != [ ]) ''
          services.switchboard.runner.kinds has no effect for: ${lib.concatStringsSep ", " unknown}. The runner of this
          host runs no kind with that name. Check the name in gateway.settings.kinds, and set a kind of a remote
          runner in runner.remote.kinds on its host.
        '';

      system.checks = lib.optional cfg.checkConfig (checkConfig "runner" runnerConfig);

      users.users =
        lib.genAttrs ([ cfg.runner.user ] ++ lib.optional (lib.elem webUser noLanUsers) webUser)
          (_: {
            isSystemUser = true;
            group = unitGroup;
          });
      users.groups.${unitGroup} = { };

      systemd = {
        slices.switchboard = slice;

        # The token of the runner, new at each boot. Only root may read it: each service gets it as a credential.
        services.${tokenUnit} = {
          description = "Switchboard runner token";
          serviceConfig = {
            Type = "oneshot";
            RemainAfterExit = true;
            RuntimeDirectory = tokenUnit;
            RuntimeDirectoryMode = "0700";
            RuntimeDirectoryPreserve = "yes";
            UMask = "0077";
            ExecStart = pkgs.writeShellScript tokenUnit ''
              set -eu
              if [ ! -s ${runnerTokenFile} ]; then
                ${pkgs.coreutils}/bin/head -c 48 /dev/urandom | ${pkgs.coreutils}/bin/base64 -w0 > ${runnerTokenFile}
              fi
            '';
          };
        };

        # The runner runs as root, so it can start units as another user. It dials the gateway's socket, opens no port,
        # and sets each unit's user, limits and mounts from this config (docs/design.md, section 6.5). It starts after
        # the gateway, as the gateway's start makes the state folder and the socket. So it stops first, and stops its
        # units. The gateway then runs the end path of each session.
        services.${runnerUnit} = {
          description = "Switchboard runner";
          wantedBy = [ "multi-user.target" ];
          after = [
            "${tokenUnit}.service"
            "${gatewayUnit}.service"
          ];
          requires = [ "${tokenUnit}.service" ];
          serviceConfig = runnerHardening // {
            ExecStart = "${lib.getExe cfg.package} runner -config ${runnerConfig}";
            # The runner makes the folders of the sockets and the probes in the gateway's state folder.
            ReadWritePaths = [ "-${cfg.gateway.settings.stateDir}" ];
            LoadCredential = [ "token:${runnerTokenFile}" ];
            RestrictAddressFamilies = [ "AF_UNIX" ];
            IPAddressDeny = "any";
            # SIGTERM to the runner only: it stops its units first.
            KillMode = "mixed";
          };
        };
      };
    })

    # Only the runner speaks to the gateway, so its units' users must not reach the gateway's port. The runner's own
    # sockets are unix sockets in its state folder, which the units cannot open.
    (lib.mkIf remote.enable (fence {
      option = "runner.remote";
      on = remote.firewall;
      chain = "switchboard-runner";
      ports = [ (portOf (lib.removeSuffix "/" remote.gateway)) ];
      users = lib.unique ([ remote.user ] ++ remoteUsersOf true ++ remoteUsersOf false);
      fenced = remoteUsersOf true;
      shared = [ remote.user ] ++ remoteUsersOf false;
    }))

    (lib.mkIf remote.enable {
      assertions = [
        {
          assertion =
            remote.user != "root"
            && lib.all (k: (k.user or remote.user) != "root") (lib.attrValues remote.kinds);
          message = "services.switchboard.runner.remote: no kind may run as root.";
        }
        {
          assertion = lib.all (f: f == null || !lib.hasPrefix builtins.storeDir f) [
            remote.tokenFile
            remote.caFile
          ];
          message = "services.switchboard.runner.remote: tokenFile and caFile must not be in the Nix store.";
        }
        {
          assertion = remote.insecure || ((remote.caFile == null) != (remote.certSha256 == null));
          message = "services.switchboard.runner.remote: set one of caFile and certSha256, unless insecure is set.";
        }
      ];

      system.checks = lib.optional cfg.checkConfig (checkConfig "remote-runner" remoteConfig);

      users.users =
        lib.genAttrs ([ remote.user ] ++ lib.optional (lib.elem webUser (remoteUsersOf true)) webUser)
          (_: {
            isSystemUser = true;
            group = "switchboard-runner";
          });
      users.groups.switchboard-runner = { };

      systemd.slices.switchboard = slice;

      # The runner runs as root, so it can start units as another user. It dials the gateway and opens no port. It
      # starts only the commands of its own config (docs/design.md, section 6.6).
      systemd.services.${remoteUnit} = {
        description = "Switchboard remote runner";
        wantedBy = [ "multi-user.target" ];
        after = [ "network-online.target" ];
        wants = [ "network-online.target" ];
        serviceConfig = runnerHardening // {
          ExecStart = "${lib.getExe cfg.package} remote-runner -config ${remoteConfig}";
          StateDirectory = lib.mkIf (remote.stateDir == "/var/lib/switchboard-runner") "switchboard-runner";
          StateDirectoryMode = "0750";
          ReadWritePaths = [ "-${remote.stateDir}" ];
          LoadCredential = [
            "token:${remote.tokenFile}"
          ]
          ++ lib.optional (remote.caFile != null) "ca:${remote.caFile}";
          # SIGTERM to the runner only: it stops its servers first, so the gateway sees each session end.
          KillMode = "mixed";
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
        serviceConfig =
          hardening
          // filtered
          // {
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
          };
      };
    })

    (lib.mkIf cfg.edge.enable {
      assertions = [
        {
          assertion = cfg.edge.sockets != { };
          message = "services.switchboard.edge.sockets is empty: no client could connect.";
        }
        {
          assertion = !(cfg.edge.settings ? listeners);
          message = "services.switchboard.edge: set sockets, not settings.listeners.";
        }
      ];

      system.checks = lib.optional cfg.checkConfig (checkConfig "edge" edgeConfig);

      # systemd holds the sockets, so a client that connects during a restart of the edge waits.
      systemd.sockets = lib.mapAttrs' (
        name: s:
        lib.nameValuePair "${edgeUnit}-${name}" {
          description = "Switchboard edge, the socket ${name}";
          wantedBy = [ "sockets.target" ];
          socketConfig = {
            ListenStream = "/run/${edgeUnit}/${name}.sock";
            FileDescriptorName = name;
            Service = "${edgeUnit}.service";
            SocketMode = "0660";
            SocketGroup = s.group;
            DirectoryMode = "0755";
            RemoveOnStop = true;
          };
        }
      ) cfg.edge.sockets;

      systemd.services.${edgeUnit} =
        let
          sockets = map (name: "${edgeUnit}-${name}.socket") (lib.attrNames cfg.edge.sockets);
        in
        {
          description = "Switchboard edge";
          wantedBy = [ "multi-user.target" ];
          wants = [ "network-online.target" ];
          after = [ "network-online.target" ] ++ sockets;
          requires = sockets;
          serviceConfig =
            hardening
            // filtered
            // {
              ExecStart = "${lib.getExe cfg.package} edge -config ${edgeConfig}";
              Sockets = sockets;
              DynamicUser = true;
              # Running calls get 30 seconds (cmd/switchboard/edge.go).
              TimeoutStopSec = "40s";
            }
            // lib.optionalAttrs (cfg.edge.allowedAddresses != null) {
              IPAddressDeny = "any";
              IPAddressAllow = [ "localhost" ] ++ cfg.edge.allowedAddresses;
            };
        };
    })
  ];
}
