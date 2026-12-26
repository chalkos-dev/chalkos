# checkArm64Disks checks the finished raw disks of arm64 images without booting them. chalkos and
# its flavors use it for their arm64 checks.
{
  # A check of each image's and installer's partition table, EFI binaries, store and A/B layout. It
  # builds the images, so it needs an arm64 builder.
  #
  # pkgs is an aarch64-linux nixpkgs with chalkos's overlay. images is an attribute set of images,
  # such as mkImages's result. Container images are left out, because they have no disk. A set
  # without any disk is refused, because its check would pass without checking anything. name is the
  # check's name.
  checkArm64Disks =
    {
      pkgs,
      images,
      name ? "chalkos-arm64-disks",
    }:
    let
      inherit (pkgs) lib;
      types = lib.importJSON ../pkg/arch/gpt-types.json;
      bootmedia = pkgs.chalkos.buildGoProgram {
        pname = "bootmedia";
        paths = pkgs.chalkos.treeGoPaths;
        subPackages = [ "test/bootmedia" ];
      };
      disks = lib.filter (image: image.platform or null != "container") (lib.attrValues images);
    in
    assert lib.assertMsg (disks != [ ]) "checkArm64Disks: images has no image with a disk";
    pkgs.runCommand name
      {
        nativeBuildInputs = [
          bootmedia
          pkgs.jq
          pkgs.util-linux
        ];
      }
      ''
        # check <image directory> <platform>. An installer has no platform: pass "".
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
        ${lib.concatMapStrings (image: ''
          check ${image} ${lib.escapeShellArg (image.platform or "")}
        '') disks}
        touch $out
      '';
}
