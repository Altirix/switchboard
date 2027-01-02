# The build-time check of the NixOS module (docs/nixos.md, section 2). A system with a good config builds its
# checks. A system with a bad config fails them, and the build log names each problem. No VM runs.
{
  pkgs,
  module,
}:

let
  # The config of a system with the module and the given services.switchboard.
  systemOf =
    switchboard:
    (pkgs.nixos {
      imports = [ module ];
      services.switchboard = switchboard;
    }).config;
  # The config checks of such a system. The system has other checks.
  isCheck = d: pkgs.lib.hasPrefix "switchboard-" d.name;
  checksOf = switchboard: builtins.filter isCheck (systemOf switchboard).system.checks;

  # The runner's settings of a kind that the gateway does not have: a wrong name must not go unseen.
  misnamed = systemOf {
    gateway = {
      enable = true;
      settings = {
        listen = "127.0.0.1:8411";
        kinds.browser.server.command = server;
      };
    };
    runner = {
      enable = true;
      kinds = {
        browser.memoryMax = "2G";
        brwoser.lan = false;
      };
    };
  };
  named = builtins.filter (pkgs.lib.hasInfix "no effect for: brwoser.") misnamed.warnings;

  # A remote runner whose host has no fixed DNS server, and a kind with `lan` that has the user of the others.
  unfenced = systemOf {
    runner.remote = {
      enable = true;
      gateway = "https://gateway.example:8403";
      name = "web";
      tokenFile = "/run/secrets/runner-web";
      caFile = "/run/secrets/ca.pem";
      kinds = {
        web = browser.runner;
        tool = {
          user = "switchboard-web";
          lan = true;
          server.command = server;
        };
      };
    };
  };
  refused = pkgs.lib.concatMapStrings (a: a.message) (
    builtins.filter (a: !a.assertion) unfenced.assertions
  );

  server = [ "${pkgs.coreutils}/bin/true" ];
  presets = import ../presets.nix {
    inherit pkgs;
    inherit (pkgs) lib;
  };
  # A browser kind from the preset, with a second endpoint.
  browser = presets.browser {
    inherit server;
    endpoints.firefox = server;
  };

  good = checksOf {
    gateway = {
      enable = true;
      relaySecretFile = "/run/secrets/relay";
      settings = {
        listen = "127.0.0.1:8411";
        relay.listen = "127.0.0.1:8412";
        kinds = {
          code = {
            capabilities = [
              "workspace"
              "relay"
            ];
            workspace = "git";
            projects = true;
            server.command = server;
          };
          browser = browser.kind;
          # The server alone, then the parts that vm-presets does not have.
          re = (presets.reverseEngineering { inherit server; }).kind;
          eda = (presets.eda { inherit server; }).kind;
          re-full =
            (presets.reverseEngineering {
              inherit server;
              endpoints.cli = server;
              cache = {
                command = server ++ [
                  "{sample}"
                  "{out}"
                ];
                version = "1";
              };
              records = [
                {
                  tool = "rename";
                  record = "name";
                  addr = "address";
                  value = "name";
                }
              ];
              # A part that the preset has no argument for: its capability comes with it.
              extra.sidecars.helper.command = server;
            }).kind;
        };
      };
    };
    runner = {
      enable = true;
      kinds.code.memoryMax = "2G";
    };
    relay = {
      enable = true;
      secretFile = "/run/secrets/relay";
      settings.gateway = "http://127.0.0.1:8412";
    };
    edge = {
      enable = true;
      sockets.mcp.group = "nginx";
      settings = {
        servers.time.url = "http://192.0.2.1:8090/mcp";
        paths."/time/mcp".servers = [ "time" ];
      };
    };
  };

  # A gateway with a remote runner, and the remote runner's host.
  goodRemote =
    checksOf {
      gateway = {
        enable = true;
        runnerTokenFiles.web = "/run/secrets/runner-web";
        runnersCertFile = "/run/secrets/runners.crt";
        runnersKeyFile = "/run/secrets/runners.key";
        settings = {
          listen = "127.0.0.1:8411";
          kinds.web = browser.gateway;
          runners = {
            listen = "0.0.0.0:8403";
            remote.web.kinds = [ "web" ];
          };
        };
      };
    }
    ++ checksOf {
      runner.remote = {
        enable = true;
        gateway = "https://gateway.example:8403";
        name = "web";
        tokenFile = "/run/secrets/runner-web";
        caFile = "/run/secrets/ca.pem";
        kinds.web = browser.runner;
      };
    };

  # Problems in several parts of a config: the check must give each, not only the first.
  bad = checksOf {
    gateway = {
      enable = true;
      runnerTokenFiles.web = "/run/secrets/runner-web";
      settings = {
        listen = "";
        kinds.code.server.command = [ "relative/server" ];
        kinds.web = {
          capabilities = [ "workspace" ];
          workspace = "git";
          projects = true;
        };
        runners = {
          listen = "0.0.0.0:8403";
          insecure = true;
          remote.web.kinds = [ "web" ];
        };
      };
    };
    runner = {
      enable = true;
      kinds.code.memoryMax = "lots";
    };
    relay = {
      enable = true;
      secretFile = "/run/secrets/relay";
      settings = {
        gateway = "ftp://127.0.0.1";
        sshCommand = "ssh -i /run/keys/deploy";
        deployKeys = true;
      };
    };
    edge = {
      enable = true;
      sockets.mcp.group = "nginx";
      settings = {
        servers.time.url = "http://192.0.2.1:8090/mcp";
        paths."/time/mcp".servers = [ "clock" ];
      };
    };
  };

  badRemote = checksOf {
    runner.remote = {
      enable = true;
      gateway = "https://gateway.example";
      name = "web";
      tokenFile = "/run/secrets/runner-web";
      caFile = "/run/secrets/ca.pem";
      kinds.web.server.command = [ "relative/server" ];
    };
  };
in
pkgs.runCommandLocal "switchboard-config-check"
  {
    inherit good goodRemote refused;
    failed = map pkgs.testers.testBuildFailure (bad ++ badRemote);
  }
  ''
    set -euo pipefail
    test ${toString (builtins.length good)} -eq 4
    test ${toString (builtins.length goodRemote)} -eq 2
    test ${toString (builtins.length bad)} -eq 4
    test ${toString (builtins.length badRemote)} -eq 1
    test ${toString (builtins.length named)} -eq 1
    for problem in "runner.nameservers is empty" "runner.remote: a kind that may not reach the local network"; do
      grep -qF "$problem" <<<"$refused"
    done
    log=$(for f in $failed; do cat "$f/testBuildFailure.log"; done)
    for problem in "listen is empty" "kind code: server.command" "kind code: memoryMax" \
      "gateway \"ftp://127.0.0.1\"" "sshCommand must name no key" \
      "workspace git cannot run on a remote runner" "gateway \"https://gateway.example\"" \
      "kind web: server.command" "there is no server \"clock\""; do
      if ! grep -qF "$problem" <<<"$log"; then
        echo "the build log does not name: $problem"
        echo "$log"
        exit 1
      fi
    done
    touch $out
  ''
