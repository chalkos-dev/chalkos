# Check both the partition table the firmware sees and the image chalkctl installs.
{ pkgs, images }:
let
  types = pkgs.lib.importJSON ../../pkg/arch/gpt-types.json;
  firmware = pkgs.chalkos.raspberry-pi-4-firmware;
  bootmedia = pkgs.chalkos.buildGoProgram {
    pname = "bootmedia";
    paths = pkgs.chalkos.treeGoPaths;
    subPackages = [ "test/bootmedia" ];
  };
in
pkgs.runCommand "chalkos-raspberry-pi"
  {
    nativeBuildInputs = [
      bootmedia
      pkgs.jq
      pkgs.mtools
      pkgs.util-linux
    ];
  }
  ''
    check() {
      local dir=$1 platform=$2
      sfdisk --json "$dir"/*.raw | jq -e --argjson types '${builtins.toJSON types}' \
        --slurpfile report "$dir/repart-output.json" '
        .partitiontable as $gpt | $report[0] as $parts |
        $gpt.label == "gpt" and ($gpt.partitions | length) == 3 and
        [$parts[].type] == ["esp", "usr-arm64-verity", "usr-arm64"] and
        all(range(3); . as $i | $gpt.partitions[$i] as $p | $parts[$i] as $r |
            $p.type == $types[$r.type] and ($p.uuid | ascii_downcase) == ($r.uuid | ascii_downcase) and
            $p.start * $gpt.sectorsize == $r.offset and $p.size * $gpt.sectorsize == $r.raw_size)
      ' >/dev/null
      bootmedia "$dir" arm64 "$platform"
      if [[ -n "$platform" ]]; then
        for slot in a b; do
          grep -qx 'Type=usr-arm64' "$dir"/repart.d/*-store-"$slot".conf
          grep -qx 'Type=usr-arm64-verity' "$dir"/repart.d/*-store-verity-"$slot".conf
        done
        grep -qx 'Encrypt=tpm2' "$dir"/repart.d/50-state.conf
      fi
    }
    # The files of a raw image's ESP.
    esp() {
      local offset
      offset=$(jq -er '.[] | select(.type == "esp") | .offset' "$1/repart-output.json")
      mkdir "$2"
      mcopy -s -i "$(echo "$1"/*.raw)@@$offset" ::/ "$2/"
    }
    check ${images.installer} ""
    check ${images.raspberry-pi-4-installer} ""
    check ${images.raspberry-pi-4} raspberry-pi-4

    # The Pi 4 installer is the installer with the firmware on its ESP, where the board loads it,
    # and in PIBOOT, from which the installer writes it to the node's disk.
    cmp ${images.installer}/metadata.json ${images.raspberry-pi-4-installer}/metadata.json
    esp ${images.installer} installer
    esp ${images.raspberry-pi-4-installer} board
    diff -r ${firmware} board/PIBOOT
    for file in ${pkgs.lib.escapeShellArgs firmware.files}; do
      cmp "${firmware}/$file" "board/$file"
      rm "board/$file"
    done
    rm -r board/PIBOOT
    find board -mindepth 1 -type d -empty -delete
    diff -r installer board
    touch $out
  ''
