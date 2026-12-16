# The VM test of the NixOS module (docs/nixos.md, section 6). One machine runs the gateway, the relay and a bare
# repository that stands in for GitHub. A small MCP server writes files.
{ pkgs, module }:

let
  fakeMcp = pkgs.writeText "fake-mcp.py" (builtins.readFile ./fake-mcp.py);
in
pkgs.testers.runNixOSTest {
  name = "switchboard";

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
            };
          };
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

  testScript = builtins.readFile ./vm.py;
}
