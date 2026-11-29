{
  lib,
  buildGoModule,
  src,
  coverage ? false,
  version ? "dev",
}:

buildGoModule {
  pname = if coverage then "kura-cover" else "kura";
  inherit version src;

  vendorHash = null; # standard library only, see CLAUDE.md
  env.CGO_ENABLED = 0; # static, for the backup host

  # go build -cover emits go test -cover's counters, so VM runs merge with the unit tests'.
  # Exported: buildGoModule replaces env.GOFLAGS with its own, and its GOFLAGS argument fails evaluation.
  preBuild = lib.optionalString coverage ''
    export GOFLAGS="$GOFLAGS -cover -coverpkg=kura/..."
  '';

  ldflags = [
    "-s"
    "-w"
    "-X main.Version=${version}"
  ];

  doCheck = false; # the unit tests are their own check; here they would hold up every VM scenario

  meta = {
    description = "Plan, write, verify and restore an offline multi-volume archive";
    mainProgram = "kura";
  };
}
