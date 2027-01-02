# The smoke test of the browser preset (docs/nixos.md, section 4.2). One machine runs the gateway with its runner and
# a browser kind from `presets.browser`, with Playwright's MCP server. A second machine serves a page on two addresses:
# one stands in for the internet, and one is on the local network. vm-browser.py opens the first page in the browser
# through MCP by its name, and checks that the browser cannot reach the second, this host or another DNS server, with
# iptables and with nftables. It opens the session's display through the portal. With `remote`, the browser is on a
# remote runner: a third machine, "runner", has the preset's other half, and the checks run there.
{
  pkgs,
  module,
  remote ? false,
}:

let
  # The machine that runs the browser.
  host = if remote then "runner" else "machine";
  # The test token is made from a fixed string, so no token is in the repository.
  token = builtins.hashString "sha256" "switchboard-vm-browser-runner";
  browser =
    config:
    config.services.switchboard.presets.browser {
      server = [
        (pkgs.lib.getExe pkgs.playwright-mcp)
        "--browser"
        "chromium"
        # The unit already isolates the browser. Chromium's own sandbox needs user namespaces that the unit does
        # not give.
        "--no-sandbox"
      ];
      extra.maxSessions = 2;
    };
  # The page that the browser opens.
  www = pkgs.writeTextDir "index.html" "<!doctype html><title>Switchboard smoke</title><h1>Hello from the smoke page</h1>";
  # The page on every address of a machine.
  page =
    { lib, pkgs, ... }:
    {
      # One port is below the range that the kernel picks from, and one is in it.
      systemd.services = lib.genAttrs' [ 8099 40099 ] (
        port:
        lib.nameValuePair "smoke-page-${toString port}" {
          wantedBy = [ "multi-user.target" ];
          serviceConfig.ExecStart = "${lib.getExe pkgs.python3} -m http.server ${toString port} --bind :: --directory ${www}";
        }
      );
    };
  # An address outside the private ranges (RFC 5737), in place of one on the internet.
  internet = address: {
    networking.interfaces.eth1.ipv4.addresses = [
      {
        inherit address;
        prefixLength = 24;
      }
    ];
  };
  website = {
    imports = [
      page
      (internet "203.0.113.2")
    ];
    networking.firewall.allowedTCPPorts = [
      53
      8099
    ];
    networking.firewall.allowedUDPPorts = [ 53 ];
    # The DNS server of the local network. It answers on the address of the internet too.
    services.dnsmasq = {
      enable = true;
      resolveLocalQueries = false;
      settings = {
        no-resolv = true;
        address = "/smoke.test/203.0.113.2";
      };
    };
  };

  machineNode =
    { config, lib, ... }:
    {
      imports = [ module ];
      config = lib.mkMerge [
        {
          services.switchboard.gateway = {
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
              kinds.playwright = if remote then (browser config).gateway else (browser config).kind;
            };
          };

          environment.systemPackages = [
            pkgs.curl
            pkgs.jq
          ];
        }
        (lib.mkIf (!remote) {
          services.switchboard.runner = {
            enable = true;
            kinds.playwright.memoryMax = "2G";
          };
        })
        (lib.mkIf remote {
          environment.etc."switchboard-test/runner-web".text = token;
          services.switchboard.gateway = {
            runnerTokenFiles.web = "/etc/switchboard-test/runner-web";
            # vm-remote.nix has the test of TLS.
            settings.runners = {
              listen = "0.0.0.0:8403";
              insecure = true;
              remote.web.kinds = [ "playwright" ];
            };
          };
        })
      ];
    };

  hostNode =
    {
      config,
      lib,
      nodes,
      ...
    }:
    {
      imports = [
        page
        (internet "203.0.113.1")
      ]
      ++ lib.optional remote module;

      # The same rules with nftables. vm-browser.py switches to it, and checks them again.
      specialisation.nftables.configuration.networking.nftables.enable = true;

      # The host's DNS server is on the local network.
      networking.nameservers = [ nodes.website.networking.primaryIPAddress ];

      virtualisation.memorySize = 4096;
      virtualisation.cores = 2;

      services.switchboard.runner.remote = lib.mkIf remote {
        enable = true;
        gateway = "http://machine:8403";
        insecure = true;
        name = "web";
        tokenFile = "/etc/switchboard-test/runner-web";
        kinds.playwright = (browser config).runner // {
          memoryMax = "2G";
        };
      };
      environment.etc = lib.mkIf remote { "switchboard-test/runner-web".text = token; };

      environment.systemPackages = [
        pkgs.curl
        pkgs.dig
        pkgs.nftables
      ];
    };
in
pkgs.testers.runNixOSTest {
  name = if remote then "switchboard-browser-remote" else "switchboard-browser";

  # `machine` and the host of the browser are one machine, unless the runner is remote.
  nodes = pkgs.lib.mkMerge [
    { inherit website; }
    { machine = machineNode; }
    { ${host} = hostNode; }
  ];

  testScript = ''
    REMOTE = ${if remote then "True" else "False"}
    host = ${host}
  ''
  + builtins.readFile ./vm-browser.py;
}
