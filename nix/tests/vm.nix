# The VM test of the NixOS module (docs/nixos.md, section 7). One machine runs the gateway, the relay and a bare
# repository that stands in for GitHub. A small MCP server writes files, and a small sidecar answers on its socket.
# With `runner`, the runner starts each server and sidecar in a unit of its own, and the script checks what they can
# see.
{
  pkgs,
  module,
  runner ? false,
}:

let
  fakeMcp = pkgs.writeText "fake-mcp.py" (builtins.readFile ./fake-mcp.py);
  fakeSidecar = pkgs.writeText "fake-sidecar.py" (builtins.readFile ./fake-sidecar.py);
in
pkgs.testers.runNixOSTest {
  name = if runner then "switchboard-runner" else "switchboard";

  nodes.machine =
    { lib, ... }:
    {
      imports = [ module ];

      virtualisation.memorySize = 2048;

      services.switchboard = {
        gateway = {
          enable = true;
          relaySecretFile = "/etc/switchboard-test/relay-secret";
          settings = {
            listen = "127.0.0.1:8411";
            relay.listen = "127.0.0.1:8412";
            portal = {
              listen = "127.0.0.1:8413";
              trustedProxies = [ "127.0.0.1" ];
            };
            kinds.code = {
              capabilities = [
                "workspace"
                "relay"
                "sidecars"
              ];
              workspace = "git";
              projects = true;
              server = {
                command = [
                  (lib.getExe pkgs.python3)
                  "${fakeMcp}"
                ];
                env.HOME = "{home}";
              };
              # With the runner, the server and the sidecar share one private /tmp.
              sharedTmp = runner;
              sidecars.engine = {
                command = [
                  (lib.getExe pkgs.python3)
                  "${fakeSidecar}"
                ];
                env.SOCK = "{sidecar.engine.socket}";
                ready = "socket";
              };
            };
          };
        };
        runner = {
          enable = runner;
          kinds.code.tasksMax = "512";
        };
        relay = {
          enable = true;
          secretFile = "/etc/switchboard-test/relay-secret";
          settings = {
            gateway = "http://127.0.0.1:8412";
            syncEvery = "10s";
          };
        };
      };

      # The stand-in for GitHub. The relay pushes to it.
      systemd.services.switchboard-relay.serviceConfig.ReadWritePaths = [ "/srv/remote.git" ];

      # A test secret. A real one comes from a secret manager, never from the Nix store.
      environment.etc."switchboard-test/relay-secret".text = "a-test-secret-of-32-characters!!";

      environment.systemPackages = [
        pkgs.git
        pkgs.curl
        pkgs.jq
      ];
    };

  testScript = "RUNNER = ${if runner then "True" else "False"}\n" + builtins.readFile ./vm.py;
}
