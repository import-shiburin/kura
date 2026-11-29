{
  pkgs,
  kura,
}:

let
  inherit (pkgs) lib;
  prelude = builtins.readFile ./prelude.py;

  scenario =
    name: spec:
    pkgs.testers.runNixOSTest {
      name = "kura-e2e-${name}";

      nodes.machine = {
        imports = [ (import ./base.nix { inherit kura; }) ];

        virtualisation = {
          memorySize = spec.memorySize or 2048;
          diskSize = spec.diskSize or 4096;
          cores = 2;

          # block devices rather than directories, so a cartridge has a real capacity
          emptyDiskImages = lib.imap1 (i: size: {
            inherit size;
            driveConfig.deviceExtraOpts.serial = "kura-slot-${toString i}";
          }) spec.cartridges;
        };
      };

      testScript = lib.concatStringsSep "\n" [
        prelude
        "print(${builtins.toJSON "scenario ${name}: ${spec.description}"})"
        spec.script
        "collect_coverage(machine)"
      ];
    };
in
lib.mapAttrs' (
  file: _:
  let
    name = lib.removeSuffix ".nix" file;
  in
  lib.nameValuePair "e2e-${name}" (scenario name (import ./scenarios/${file} { inherit lib pkgs; }))
) (lib.filterAttrs (n: t: t == "regular" && lib.hasSuffix ".nix" n) (builtins.readDir ./scenarios))
