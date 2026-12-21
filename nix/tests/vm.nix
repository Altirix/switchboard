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
          # A folder of root, as a secrets tool makes. vm.py adds a host with each token file in it.
          hostTokenDir = "/etc/switchboard-test/host-tokens";
          relaySecretFile = "/etc/switchboard-test/relay-secret";
          # A scope may open these. vm.py checks that a web profile cannot sit with a project that pushes.
          profiles = {
            docs.paths = [ "/docs/" ];
            web = {
              paths = [ "/web/" ];
              web = true;
            };
          };
          settings = {
            listen = "127.0.0.1:8411";
            # The test disk is small: the readiness probe asks for 64 MiB free, not the default 1 GiB.
            minFreeSpace = 67108864;
            # The test's curl is the edge: it may name the scope.
            trustedProxies = [ "127.0.0.1" ];
            relay.listen = "127.0.0.1:8412";
            portal = {
              listen = "127.0.0.1:8413";
              trustedProxies = [ "127.0.0.1" ];
              mcpBase = "http://127.0.0.1:8411";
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
              # A second address of each project: its own server, and only the tool "look". The probe of its server
              # goes through the runner in a unit of its own.
              endpoints.cli = {
                server = {
                  command = [
                    (lib.getExe pkgs.python3)
                    "${fakeMcp}"
                  ];
                  env.HOME = "{home}";
                };
                tools.allow = [ "look" ];
              };
            };
          };
        };
        runner = {
          enable = runner;
          kinds.code.tasksMax = "512";
          slice.tasksMax = "4096";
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
      environment.etc = {
        "switchboard-test/relay-secret".text = "a-test-secret-of-32-characters!!";
        # The gateway's token file, and one of root that the gateway refuses. Each has mode 0600.
        "switchboard-test/host-tokens/of-gateway" = {
          text = "a-host-token-of-the-gateway";
          mode = "0600";
          user = "switchboard";
        };
        "switchboard-test/host-tokens/of-root" = {
          text = "a-host-token-of-root-only";
          mode = "0600";
        };
      };

      environment.systemPackages = [
        pkgs.acl
        pkgs.git
        pkgs.curl
        pkgs.jq
      ];
    };

  testScript =
    "RUNNER = ${if runner then "True" else "False"}\nPYTHON = \"${pkgs.lib.getExe pkgs.python3}\"\n"
    + builtins.readFile ./vm.py;
}
