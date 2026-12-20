# The smoke test of the browser preset (docs/nixos.md, section 4.2). One machine runs the gateway with its runner and
# a browser kind from `presets.browser`, with Playwright's MCP server. vm-browser.py opens a local page in the
# browser through MCP, reads it back, and opens the session's display through the portal.
{
  pkgs,
  module,
}:

pkgs.testers.runNixOSTest {
  name = "switchboard-browser";

  nodes.machine =
    { config, lib, ... }:
    let
      browser = config.services.switchboard.presets.browser {
        server = [
          (lib.getExe pkgs.playwright-mcp)
          "--browser"
          "chromium"
          # The unit already isolates the browser. Chromium's own sandbox needs user namespaces that the unit does
          # not give.
          "--no-sandbox"
        ];
        extra.maxSessions = 2;
      };
    in
    {
      imports = [ module ];

      virtualisation.memorySize = 4096;
      virtualisation.cores = 2;

      services.switchboard = {
        gateway = {
          enable = true;
          settings = {
            listen = "127.0.0.1:8411";
            minFreeSpace = 67108864;
            trustedProxies = [ "127.0.0.1" ];
            portal = {
              listen = "127.0.0.1:8413";
              trustedProxies = [ "127.0.0.1" ];
              mcpBase = "http://127.0.0.1:8411";
            };
            kinds.playwright = browser.kind;
          };
        };
        runner = {
          enable = true;
          kinds.playwright.memoryMax = "2G";
        };
      };

      # The page that the browser opens.
      environment.etc."switchboard-test/www/index.html".text =
        "<!doctype html><title>Switchboard smoke</title><h1>Hello from the smoke page</h1>";
      systemd.services.smoke-page = {
        wantedBy = [ "multi-user.target" ];
        serviceConfig.ExecStart = "${lib.getExe pkgs.python3} -m http.server 8099 --bind 127.0.0.1 --directory /etc/switchboard-test/www";
      };

      environment.systemPackages = [
        pkgs.curl
        pkgs.jq
      ];
    };

  testScript = builtins.readFile ./vm-browser.py;
}
