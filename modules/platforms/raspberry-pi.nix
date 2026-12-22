# UEFI supplies ACPI tables and starts systemd-boot from the ESP. The arm64 installer
# carries this module too and has no platform identity of its own.
{
  lib,
  pkgs,
  ...
}:
let
  drivers = [
    "pcie_brcmstb"
    "xhci_pci"
    "xhci_plat_hcd"
    "uas"
    "usb_storage"
    "sd_mod"
    "mmc_block"
    "sdhci_acpi"
    "sdhci_brcmstb"
    "usbhid"
    "simpledrm"
    # The onboard Ethernet port.
    "genet"
    "broadcom"
    "mdio_bcm_unimac"
    # Wired USB adapters.
    "r8152"
    "ax88179_178a"
    "asix"
    "cdc_ether"
    "cdc_ncm"
    "lan78xx"
  ];
in
{
  assertions = [
    {
      assertion = pkgs.stdenv.hostPlatform.system == "aarch64-linux";
      message = "Raspberry Pi images require system = \"aarch64-linux\"";
    }
  ];
  # Firmware supplies the hardware description. NixOS's dtbs link would keep
  # the full kernel in the system closure in addition to the UKI on the ESP.
  hardware.deviceTree.enable = false;
  chalkos.consoles = lib.mkDefault [
    "ttyAMA0,115200"
    "tty0"
  ];
  # Include the drivers in the filtered module tree before the initrd takes its subset.
  chalkos.kernel.extraModules = drivers;
  boot.initrd.availableKernelModules = drivers;
}
