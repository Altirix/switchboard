# The VM test of the edge (docs/nixos.md, section 7). The machine "edge" runs nginx and the edge. nginx names the client
# and has the edge's socket. The machine "tools" runs two small MCP servers: the edge may reach one address only.
{
  pkgs,
  module,
}:

let
  fakeMcp = pkgs.writeText "fake-http-mcp.py" (builtins.readFile ./fake-http-mcp.py);
  server = {
    networking.firewall.allowedTCPPorts = [ 8090 ];
    systemd.services.fake-mcp = {
      wantedBy = [ "multi-user.target" ];
      serviceConfig = {
        ExecStart = "${pkgs.lib.getExe pkgs.python3} ${fakeMcp}";
        DynamicUser = true;
      };
    };
  };
in
pkgs.testers.runNixOSTest {
  name = "switchboard-edge";

  nodes = {
    tools = server;
    other = server;

    edge =
      { nodes, ... }:
      {
        imports = [ module ];

        services.switchboard.edge = {
          enable = true;
          sockets = {
            mcp.group = "nginx";
            probe = {
              group = "probe";
              client = "probe";
            };
          };
          allowedAddresses = [ nodes.tools.networking.primaryIPAddress ];
          settings = {
            metrics = "127.0.0.1:15020";
            servers = {
              tools = {
                url = "http://tools:8090/mcp";
                deny = [ "wipe" ];
              };
              other.url = "http://other:8090/mcp";
            };
            paths = {
              "/tools/mcp".servers = [ "tools" ];
              "/other/mcp".servers = [ "other" ];
            };
          };
        };

        services.nginx = {
          enable = true;
          virtualHosts.mcp.locations."/" = {
            proxyPass = "http://unix:/run/switchboard-edge/mcp.sock";
            extraConfig = "proxy_set_header X-MCP-Client alice;";
          };
        };

        users = {
          groups.probe = { };
          users = {
            probe = {
              isSystemUser = true;
              group = "probe";
            };
            stranger.isNormalUser = true;
          };
        };

        environment.systemPackages = [ pkgs.curl ];
      };
  };

  testScript = builtins.readFile ./vm-edge.py;
}
