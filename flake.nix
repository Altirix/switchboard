{
  description = "Switchboard: one MCP gateway that gives each agent session its own workspace";

  inputs.nixpkgs.url = "github:nixos/nixpkgs/nixos-26.11";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      version = "0-unstable-${self.shortRev or self.dirtyShortRev or "unknown"}";
    in
    {
      packages = forAllSystems (pkgs: rec {
        switchboard = pkgs.callPackage ./nix/package.nix { inherit version; };
        default = switchboard;
      });

      # The gateway and the relay as systemd services (docs/nixos.md).
      nixosModules.default =
        { lib, pkgs, ... }:
        {
          imports = [ ./nix/module.nix ];
          services.switchboard.package =
            lib.mkDefault
              self.packages.${pkgs.stdenv.hostPlatform.system}.switchboard;
        };

      # `nix flake check` builds the package, which runs the Go tests, checks the module's build-time config check, and
      # runs the module's VM tests, without and with the runner, with a remote runner, and
      # with a kind of each preset.
      checks = forAllSystems (pkgs: {
        inherit (self.packages.${pkgs.stdenv.hostPlatform.system}) switchboard;
        vm = import ./nix/tests/vm.nix {
          inherit pkgs;
          module = self.nixosModules.default;
        };
        config-check = import ./nix/tests/config-check.nix {
          inherit pkgs;
          module = self.nixosModules.default;
        };
        vm-runner = import ./nix/tests/vm.nix {
          inherit pkgs;
          module = self.nixosModules.default;
          runner = true;
        };
        vm-remote = import ./nix/tests/vm-remote.nix {
          inherit pkgs;
          module = self.nixosModules.default;
        };
        vm-presets = import ./nix/tests/vm-presets.nix {
          inherit pkgs;
          module = self.nixosModules.default;
        };
        vm-edge = import ./nix/tests/vm-edge.nix {
          inherit pkgs;
          module = self.nixosModules.default;
        };
        vm-browser = import ./nix/tests/vm-browser.nix {
          inherit pkgs;
          module = self.nixosModules.default;
        };
        vm-browser-remote = import ./nix/tests/vm-browser.nix {
          inherit pkgs;
          module = self.nixosModules.default;
          remote = true;
        };
      });

      # Go and make at the versions of nixpkgs. The other tools come from tools/go.mod (`make help`).
      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.gnumake
            pkgs.git
            pkgs.shellcheck
            # The browser checks of ci/e2e.
            pkgs.nodejs
          ];
          env.GOTOOLCHAIN = "local";
        };
        # The audit tools of `make audit`: Nix lint, workflow security, secrets in the history, and known
        # vulnerabilities of every dependency. Run: nix develop .#audit --command make audit
        audit = pkgs.mkShell {
          packages = [
            pkgs.gnumake
            pkgs.statix
            pkgs.deadnix
            pkgs.nixfmt
            pkgs.zizmor
            pkgs.gitleaks
            pkgs.osv-scanner
          ];
        };
      });
    };
}
