# The VM test of a remote runner (docs/nixos.md, section 4.1). The machine "gateway" runs the gateway and its portal.
# The machine "remote" runs a remote runner with the kind "web": it dials the gateway over TLS, with the gateway's
# test certificate as its CA. The script starts a session of the kind and checks where its server and sidecar run.
{
  pkgs,
  module,
}:

let
  fakeMcp = pkgs.writeText "fake-mcp.py" (builtins.readFile ./fake-mcp.py);
  fakeSidecar = pkgs.writeText "fake-sidecar.py" (builtins.readFile ./fake-sidecar.py);
  # A test certificate of the gateway's runner listener, which is its own CA. A real one never goes in the Nix store.
  certs =
    pkgs.runCommandLocal "switchboard-test-runners-cert" { nativeBuildInputs = [ pkgs.openssl ]; }
      ''
        mkdir $out
        openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 3650 -subj /CN=gateway \
          -addext subjectAltName=DNS:gateway -addext basicConstraints=critical,CA:TRUE \
          -addext keyUsage=critical,digitalSignature,keyCertSign -keyout $out/key.pem -out $out/cert.pem
      '';
  # The test token is made from a fixed string, so no token is in the repository.
  token = builtins.hashString "sha256" "switchboard-vm-remote-runner";
in
pkgs.testers.runNixOSTest {
  name = "switchboard-remote-runner";

  nodes.gateway = {
    imports = [ module ];

    services.switchboard.gateway = {
      enable = true;
      runnerTokenFiles.web = "/etc/switchboard-test/runner-web";
      runnersCertFile = "/etc/switchboard-test/runners.crt";
      runnersKeyFile = "/etc/switchboard-test/runners.key";
      settings = {
        listen = "127.0.0.1:8411";
        portal = {
          listen = "127.0.0.1:8413";
          trustedProxies = [ "127.0.0.1" ];
        };
        # The kind's command, sidecars and limits are in the runner's config, not here.
        kinds.web.capabilities = [ "sidecars" ];
        runners = {
          listen = "0.0.0.0:8403";
          remote.web.kinds = [ "web" ];
        };
      };
    };

    # Test secrets. Real ones come from a secret manager, never from the Nix store.
    environment.etc = {
      "switchboard-test/runner-web".text = token;
      "switchboard-test/runners.crt".source = "${certs}/cert.pem";
      "switchboard-test/runners.key" = {
        source = "${certs}/key.pem";
        mode = "0400";
      };
    };

    environment.systemPackages = [
      pkgs.curl
      pkgs.jq
    ];
  };

  nodes.remote =
    { lib, ... }:
    {
      imports = [ module ];

      virtualisation.memorySize = 1536;
      networking.nftables.enable = true;

      services.switchboard.runner = {
        remote = {
          enable = true;
          gateway = "https://gateway:8403";
          name = "web";
          tokenFile = "/etc/switchboard-test/runner-web";
          caFile = "/etc/switchboard-test/ca.pem";
          kinds.web = {
            lan = true;
            tasksMax = "512";
            server = {
              command = [
                (lib.getExe pkgs.python3)
                "${fakeMcp}"
              ];
              env.HOME = "{home}";
            };
            sharedTmp = true;
            sidecars.engine = {
              command = [
                (lib.getExe pkgs.python3)
                "${fakeSidecar}"
              ];
              env.SOCK = "{sidecar.engine.socket}";
            };
          };
        };
        slice.tasksMax = "4096";
      };

      environment.etc = {
        "switchboard-test/runner-web".text = token;
        "switchboard-test/ca.pem".source = "${certs}/cert.pem";
      };

      environment.systemPackages = [ pkgs.curl ];
    };

  testScript = builtins.readFile ./vm-remote.py;
}
