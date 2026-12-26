# Checks the finished arm64 disks, and the firmware on the Raspberry Pi 4's installer. The checks
# need an arm64 builder.
{ pkgs, images }:
let
  inherit (import ../../lib/arm64-disks.nix) checkArm64Disks;
  firmware = pkgs.chalkos.raspberry-pi-4-firmware;
  board = images.raspberry-pi-4-installer;
in
{
  arm64-images = checkArm64Disks {
    inherit pkgs;
    name = "chalkos-arm64-images";
    images = { inherit (images) installer metal kvm; };
  };

  raspberry-pi =
    pkgs.runCommand "chalkos-raspberry-pi"
      {
        nativeBuildInputs = [
          pkgs.jq
          pkgs.mtools
        ];
        disks = checkArm64Disks {
          inherit pkgs;
          name = "chalkos-raspberry-pi-disks";
          images = {
            installer = board;
            inherit (images) raspberry-pi-4;
          };
        };
      }
      ''
        # Copies the files of a raw image's ESP to a directory.
        esp() {
          local offset
          offset=$(jq -er '.[] | select(.type == "esp") | .offset' "$1/repart-output.json")
          mkdir "$2"
          mcopy -s -i "$(echo "$1"/*.raw)@@$offset" ::/ "$2/"
        }

        # The board loads its firmware from the ESP. PIBOOT has a second copy, which the installer
        # writes to the node's disk. Apart from the firmware, the ESP must equal that of the
        # installer it was made from.
        cmp ${board.installer}/metadata.json ${board}/metadata.json
        esp ${board.installer} installer
        esp ${board} board
        diff -r ${firmware} board/PIBOOT
        for file in ${pkgs.lib.escapeShellArgs firmware.files}; do
          cmp "${firmware}/$file" "board/$file"
          rm "board/$file"
        done
        rm -r board/PIBOOT
        find board -mindepth 1 -type d -empty -delete
        diff -r installer board
        touch $out
      '';
}
