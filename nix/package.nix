# The switchboard binary. Its check phase runs the Go tests of the product code (cmd and internal).
{
  lib,
  buildGoModule,
  git,
  version,
}:

buildGoModule {
  pname = "switchboard";
  inherit version;

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
    ];
  };

  # Update when go.mod or go.sum changes: set lib.fakeHash, build, and copy the hash that Nix prints.
  vendorHash = "sha256-kg4QyAywzNJjUOaa5DLv72+DxjAUlMxNYSxMgZD0IUI=";

  # The workspace tests run git on real repositories.
  nativeCheckInputs = [ git ];

  env.CGO_ENABLED = 0;
  ldflags = [
    "-s"
    "-w"
    "-X main.version=${version}"
  ];

  meta = {
    description = "One MCP gateway that gives each agent session its own workspace";
    mainProgram = "switchboard";
    platforms = lib.platforms.linux;
  };
}
