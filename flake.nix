{
  description = "kura - plan, write, verify and restore an offline multi-volume archive";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs =
    { self, nixpkgs }:
    let
      inherit (nixpkgs) lib;
      forAllSystems =
        f:
        lib.genAttrs [
          "x86_64-linux"
          "aarch64-linux"
        ] (system: f system nixpkgs.legacyPackages.${system});

      version = "0.1.0-${self.shortRev or self.dirtyShortRev or "dirty"}";

      goSource =
        keep:
        lib.fileset.toSource {
          root = ./.;
          fileset = lib.fileset.unions [
            ./go.mod
            (lib.fileset.fileFilter (f: f.hasExt "go" && keep f) ./cmd)
            (lib.fileset.fileFilter (f: f.hasExt "go" && keep f) ./internal)
          ];
        };
      src = goSource (_: true);
      binarySrc = goSource (f: !lib.hasSuffix "_test.go" f.name); # a test edit must not rerun the VMs

      goCheck =
        pkgs: name: script:
        pkgs.stdenv.mkDerivation {
          inherit name src;
          nativeBuildInputs = [
            pkgs.go
            pkgs.writableTmpDirAsHomeHook
          ];
          env.CGO_ENABLED = 0;
          buildPhase = script;
          dontInstall = true;
        };

      scenarios = forAllSystems (
        system: pkgs:
        import ./nix/e2e {
          inherit pkgs;
          kura = self.packages.${system}.kura-cover;
        }
      );
    in
    {
      packages = forAllSystems (
        system: pkgs: rec {
          default = kura;

          kura = pkgs.callPackage ./nix/kura.nix {
            inherit version;
            src = binarySrc;
          };

          # no rev in its version: a commit alone must not rerun every VM scenario
          kura-cover = pkgs.callPackage ./nix/kura.nix {
            src = binarySrc;
            coverage = true;
          };

          covcheck = pkgs.callPackage ./nix/covcheck.nix { };

          unit-coverage = goCheck pkgs "kura-unit-coverage" ''
            mkdir -p $out/raw
            go test ./... -cover -coverpkg=kura/... -args -test.gocoverdir=$out/raw
          '';

          coverage = goCheck pkgs "kura-coverage" ''
            ${lib.getExe covcheck} merge $out ${unit-coverage}/raw ${
              lib.concatMapStringsSep " " (s: "${s}/kura-coverage") (lib.attrValues scenarios.${system})
            }
            ${lib.getExe covcheck} gate $out/merged.profile ${./.covcheck.json}
          '';

          e2e = pkgs.linkFarm "kura-e2e-all" scenarios.${system};
        }
      );

      checks = forAllSystems (
        system: pkgs:
        scenarios.${system}
        // {
          unit = self.packages.${system}.unit-coverage;
          coverage-gate = self.packages.${system}.coverage;
          gofmt = goCheck pkgs "kura-gofmt-vet" ''
            unformatted=$(gofmt -l .)
            [ -z "$unformatted" ] || { echo "gofmt would change: $unformatted" >&2; exit 1; }
            go vet ./...
            touch $out
          '';
        }
      );

      devShells = forAllSystems (
        system: pkgs: {
          default = pkgs.mkShell {
            packages = [
              pkgs.go
              pkgs.gopls
              self.packages.${system}.covcheck
            ];
            env.CGO_ENABLED = 0;
          };
        }
      );

      formatter = forAllSystems (system: pkgs: pkgs.nixfmt);
    };
}
