{ kura }:

{ pkgs, ... }:

let
  coverageDir = "/var/lib/kura-coverage";

  # a wrapper rather than an environment variable, so kura started any way still writes counters
  kuraWrapped = pkgs.runCommand "kura-e2e" { nativeBuildInputs = [ pkgs.makeWrapper ]; } ''
    makeWrapper ${kura}/bin/kura $out/bin/kura \
      --set GOCOVERDIR ${coverageDir} \
      --run 'mkdir -p ${coverageDir}'
  '';

  # slots by qemu serial, not kernel device order, which nixpkgs does not promise
  cartridge = pkgs.writeShellApplication {
    name = "cartridge";
    runtimeInputs = with pkgs; [
      e2fsprogs
      util-linux
      coreutils
    ];
    text = ''
      mount_root=/mnt/lto

      slot_dev() {
        local dev="/dev/disk/by-id/virtio-kura-slot-$1"
        if [ ! -e "$dev" ]; then
          echo "cartridge: no slot $1 (looked for $dev)" >&2
          exit 1
        fi
        readlink -f "$dev"
      }

      case "''${1:-}" in
        blank)
          dev=$(slot_dev "$2")
          mkfs.ext4 -q -F -m 0 -L "kura-slot-$2" "$dev" # -m 0: no reserved blocks to shrink the medium below the plan
          ;;
        load)
          # one mount point for every cartridge: kura has to tell which volume it holds from the medium (DESIGN §3.1)
          dev=$(slot_dev "$2")
          mkdir -p "$mount_root"
          mount "$dev" "$mount_root"
          echo "$mount_root"
          ;;
        unload)
          sync
          if mountpoint -q "$mount_root"; then umount "$mount_root"; fi
          ;;
        *)
          echo "usage: cartridge {blank|load|unload} SLOT" >&2
          exit 2
          ;;
      esac
    '';
  };

  # in the guest: the driver polls about once a second, and a volume here is written in less
  freeze = pkgs.writeShellApplication {
    name = "freeze";
    runtimeInputs = with pkgs; [
      coreutils
      findutils
    ];
    text = ''
      pidfile=$1 mount=$2
      until [ -s "$pidfile" ]; do sleep 0.01; done
      pid=$(cat "$pidfile")
      while kill -0 "$pid" 2>/dev/null; do
        placed=$(find "$mount/data" "$mount/containers" -type f 2>/dev/null | wc -l || true)
        if [ "$placed" -ge 2 ]; then
          kill -STOP "$pid"
          echo "froze $pid with $placed objects placed"
          exit 0
        fi
        sleep 0.01
      done
      echo "$pid ended before placing 2 objects" >&2
      exit 1
    '';
  };

  mktree = pkgs.writeShellApplication {
    name = "mktree";
    runtimeInputs = [ pkgs.python3 ];
    text = ''exec python3 ${./mktree.py} "$@"'';
  };
in
{
  environment.systemPackages = [
    kuraWrapped
    cartridge
    freeze
    mktree
    pkgs.python3
  ];

  documentation.enable = false;

  boot.kernel.sysctl."vm.dirty_expire_centisecs" = 100; # write back after 1 s, not 30: a power cut loses what was in flight, not the last half minute
}
