# The VM test of the presets reverseEngineering and eda (docs/nixos.md, sections 4.3 and 4.4). One machine runs the
# gateway with its runner, the relay, and a kind of each preset. fake-mcp.py and fake-sidecar.py stand in for the
# families' servers and engine. vm-presets.py adds a project of each kind, and works on it in sessions.
# vm-browser.nix tests the browser preset.
{
  pkgs,
  module,
}:

let
  fakeMcp = pkgs.writeText "fake-mcp.py" (builtins.readFile ./fake-mcp.py);
  fakeSidecar = pkgs.writeText "fake-sidecar.py" (builtins.readFile ./fake-sidecar.py);
  # The render command: one image with the text of the board.
  render = pkgs.writeShellScript "fake-render" ''
    printf '<svg xmlns="http://www.w3.org/2000/svg"><text>%s</text></svg>' "$(<"$1/boards/main/main.kicad_pcb")" >"$2/main.svg"
  '';
in
pkgs.testers.runNixOSTest {
  name = "switchboard-presets";

  nodes.machine =
    { config, lib, ... }:
    let
      inherit (config.services.switchboard) presets;
      server = [
        (lib.getExe pkgs.python3)
        "${fakeMcp}"
      ];
      # The tools of the fake server that change nothing.
      readOnly = [
        "look"
        "dial"
      ];
    in
    {
      imports = [ module ];

      virtualisation.memorySize = 2048;

      services.switchboard = {
        gateway = {
          enable = true;
          relaySecretFile = "/etc/switchboard-test/relay-secret";
          settings = {
            listen = "127.0.0.1:8411";
            minFreeSpace = 67108864;
            relay.listen = "127.0.0.1:8412";
            portal = {
              listen = "127.0.0.1:8413";
              trustedProxies = [ "127.0.0.1" ];
              mcpBase = "http://127.0.0.1:8411";
            };
            kinds = {
              re =
                (presets.reverseEngineering {
                  inherit server readOnly;
                  claims = [
                    {
                      tool = "open";
                      arg = "sample";
                      kind = "sample";
                    }
                  ];
                  records = [
                    {
                      tool = "rename";
                      record = "name";
                      addr = "address";
                      value = "name";
                    }
                  ];
                }).kind;
              eda =
                (presets.eda {
                  inherit server readOnly;
                  claims = [
                    {
                      tool = "write";
                      arg = "path";
                      kind = "path";
                    }
                  ];
                  engine = {
                    command = [
                      (lib.getExe pkgs.python3)
                      "${fakeSidecar}"
                    ];
                    env.SOCK = "{sidecar.engine.socket}";
                  };
                  boards = [ "boards/*/*.kicad_pcb" ];
                  interfaces = [ "interfaces/*.json" ];
                  checks = [ { tool = "dial"; } ];
                  render.command = [
                    "${render}"
                    "{src}"
                    "{out}"
                  ];
                }).kind;
            };
          };
        };
        runner.enable = true;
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
      systemd.services.switchboard-relay.serviceConfig.ReadWritePaths = [ "/srv" ];
      environment.etc."switchboard-test/relay-secret".text = "a-test-secret-of-32-characters!!";

      environment.systemPackages = [
        pkgs.git
        pkgs.curl
      ];
    };

  testScript = builtins.readFile ./vm-presets.py;
}
