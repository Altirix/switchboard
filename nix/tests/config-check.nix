# The build-time check of the NixOS module (docs/nixos.md, section 2). A system with a good config builds its
# checks. A system with a bad config fails them, and the build log names each problem. No VM runs.
{
  pkgs,
  module,
}:

let
  # The config checks of a system with the module and the given services.switchboard. The system has other checks.
  checksOf =
    switchboard:
    builtins.filter (d: pkgs.lib.hasPrefix "switchboard-" d.name)
      (pkgs.nixos {
        imports = [ module ];
        services.switchboard = switchboard;
      }).config.system.checks;

  server = [ "${pkgs.coreutils}/bin/true" ];

  good = checksOf {
    gateway = {
      enable = true;
      relaySecretFile = "/run/secrets/relay";
      settings = {
        listen = "127.0.0.1:8411";
        relay.listen = "127.0.0.1:8412";
        kinds.code = {
          capabilities = [
            "workspace"
            "relay"
          ];
          workspace = "git";
          projects = true;
          server.command = server;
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
  };

  # Problems in several parts of a config: the check must give each, not only the first.
  bad = checksOf {
    gateway = {
      enable = true;
      settings = {
        listen = "";
        kinds.code.server.command = [ "relative/server" ];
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
  };
in
pkgs.runCommandLocal "switchboard-config-check"
  {
    inherit good;
    failed = map pkgs.testers.testBuildFailure bad;
  }
  ''
    set -euo pipefail
    test ${toString (builtins.length good)} -eq 3
    test ${toString (builtins.length bad)} -eq 3
    log=$(for f in $failed; do cat "$f/testBuildFailure.log"; done)
    for problem in "listen is empty" "kind code: server.command" "kind code: memoryMax" \
      "gateway \"ftp://127.0.0.1\"" "sshCommand must name no key"; do
      if ! grep -qF "$problem" <<<"$log"; then
        echo "the build log does not name: $problem"
        echo "$log"
        exit 1
      fi
    done
    touch $out
  ''
