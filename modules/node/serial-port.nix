# The first serial port of a machine of the images' architecture, as the kernel names it: a PL011
# on arm64 servers and QEMU's virt machine, a 16550 elsewhere.
pkgs: if pkgs.stdenv.hostPlatform.isAarch64 then "ttyAMA0" else "ttyS0"
