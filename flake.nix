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

      # `nix flake check` builds the package, which runs the Go tests. The module's VM tests join here.
      checks = forAllSystems (pkgs: {
        inherit (self.packages.${pkgs.stdenv.hostPlatform.system}) switchboard;
      });

      # Go and make at the versions of nixpkgs. The other tools come from tools/go.mod (`make help`).
      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.gnumake
            pkgs.git
          ];
          env.GOTOOLCHAIN = "local";
        };
      });
    };
}
