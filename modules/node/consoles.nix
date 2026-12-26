# The kernel's consoles. The kernel, the initrd and systemd write to them, and systemd asks for
# passphrases there.
#
# The last one is /dev/console. If that is a virtual terminal, chalkos-serial-log@ copies chalkd's
# lines from the journal to each serial port of the list.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  parameters = map (c: "console=${c}") config.chalkos.consoles;
  serialPort = import ./serial-port.nix pkgs;
  devices = map (c: lib.head (lib.splitString "," c)) config.chalkos.consoles;
  # The entries for a serial port, such as ttyS0, ttyAMA0 or ttyUSB0, or a hypervisor console, such
  # as hvc0. Other entries, such as uart8250,mmio32,0xfe215040, have no device file and only get the
  # kernel's messages.
  serialPorts = lib.filter (d: builtins.match "(tty[A-Za-z]+|hvc)[0-9]+" d != null) devices;
  hypervisorConsoles = lib.filter (lib.hasPrefix "hvc") serialPorts;
  terminalLast = builtins.match "tty[0-9]+" (lib.last devices) != null;
  instances = lib.optionals terminalLast (map (p: "chalkos-serial-log@${p}.service") serialPorts);
in
{
  options.chalkos.consoles = lib.mkOption {
    # With uniq, a second plain definition fails the build, so the lists of a platform and an image
    # are never merged. A module can still override a list set with mkDefault.
    type = lib.types.uniq (
      lib.types.nonEmptyListOf (lib.types.strMatching "[A-Za-z0-9]+(,[A-Za-z0-9]+)*")
    );
    default = [
      "${serialPort},115200"
      "tty0"
    ];
    defaultText = lib.literalMD "`[ \"ttyS0,115200\" \"tty0\" ]`, on arm64 `[ \"ttyAMA0,115200\" \"tty0\" ]`";
    example = [
      "tty0"
      "ttyS1,115200"
    ];
    description = ''
      The kernel's consoles in order, each as the kernel's `console=` takes it, such as
      `ttyS0,115200` for the first serial port at 115200 baud or `tty0` for the screen. The
      kernel prints on every one, and systemd asks for each passphrase and recovery key on every
      one, so any of them can answer. The exception is a port whose driver is not in the initrd, such
      as a USB adapter or a serial port on a PCI card: the prompts of STATE and VAR do not appear
      there. The kernel uses only one hypervisor console (`hvc0`, `hvc1`, …), so list at most one.
      An image whose modules set the list twice fails to build, unless one of them uses
      `lib.mkDefault` or `lib.mkForce`.

      The last entry becomes `/dev/console`, where systemd's boot status, the emergency messages and
      chalkd's lines (its fingerprint and addresses among them) appear. While it is `tty0` or
      `tty1` and the console runs on tty1, chalkd keeps off `/dev/console` and the console shows
      the fingerprint and addresses. While it is a virtual terminal, `chalkos-serial-log@` copies
      chalkd's lines from the journal to every serial port of the list (`ttyS0`, `ttyAMA0`,
      `ttyUSB0`, `hvc0`, …), so a BMC's serial-over-LAN shows them. An entry of another form,
      such as `uart8250,mmio32,0xfe215040`, gets only the kernel's messages. No entry gets a login
      prompt: no account logs in on a node.

      The `metal` platform, a platform of your own and the installer put the screen last; `kvm`
      has the first serial port alone. Where people watch a BMC's serial-over-LAN, put that port
      last, such as `[ "tty0" "ttyS0,115200" ]`, so the boot's status and the emergency messages
      appear there too.
    '';
  };

  config = {
    boot.kernelParams = parameters;
    assertions = [
      {
        assertion = lib.filter (lib.hasPrefix "console=") config.boot.kernelParams == parameters;
        message = "boot.kernelParams holds console= entries of its own; set the kernel's consoles in chalkos.consoles, whose last entry is /dev/console";
      }
    ];

    # The initrd asks for passphrases on the consoles that exist there. The drivers of the screen and
    # of standard serial ports are built into the kernel. A virtio console needs two modules: its own
    # driver and virtio's PCI driver. Other ports, such as a USB adapter or a serial port on a PCI
    # card, have drivers that are not in the initrd, so they get no prompt there.
    #
    # The password agent only looks for consoles when it starts, which is at the first request. If a
    # hypervisor console appears after that, udev starts the agent again, so that it asks there too.
    # Nothing waits for the console, because a machine may not have it.
    #
    # While the agent asks on a single console, it blocks SIGTERM and does not handle it, so a stop
    # would take 90 seconds until systemd kills it. It does not block SIGHUP, which systemd counts as
    # a clean exit.
    boot.initrd = lib.mkIf (hypervisorConsoles != [ ]) {
      availableKernelModules = [
        "virtio_pci"
        "virtio_console"
      ];
      services.udev.rules = ''
        ACTION=="add", SUBSYSTEM=="tty", KERNEL=="${lib.concatStringsSep "|" hypervisorConsoles}", RUN+="${config.boot.initrd.systemd.package}/bin/systemctl --no-block try-restart systemd-ask-password-console.service"
      '';
      systemd.services.systemd-ask-password-console.serviceConfig.KillSignal = "SIGHUP";
    };

    # Nobody logs in to a node, so no serial port gets a getty. systemd's getty generator would
    # start one on each serial console= and each hypervisor console, so mask it.
    systemd.generators.systemd-getty-generator = "/dev/null";

    # chalkd's lines go to /dev/console, or only to the journal while the console runs on the
    # screen. If /dev/console is a virtual terminal, journalctl copies them to each serial port of
    # the list, so that a BMC's serial-over-LAN shows them. The first start copies from the
    # beginning of the boot. A restart continues at the saved cursor, so no line is repeated.
    #
    # The unit skips a port that does not exist and a serial port without a UART. On x86, the 8250
    # driver registers ttyS0 even without a UART, with type 0 (unknown). QEMU's 16550 has type 4.
    # grep exits with 1 only if the type is 0. hvc and USB consoles have no type file, for which it
    # exits with 2.
    systemd.targets.multi-user.wants = instances;
    systemd.services."chalkos-serial-log@" = lib.mkIf (instances != [ ]) (
      lib.mkMerge [
        {
          unitConfig.ConditionPathExists = "/sys/class/tty/%i";
          serviceConfig = {
            ExecCondition = "${lib.getExe pkgs.gnugrep} -qsvx 0 /sys/class/tty/%i/type";
            SuccessExitStatus = 2;
          };
        }
        {
          description = "chalkd's lines on the serial console %i";
          # It follows chalkd for as long as the node runs, so systemd must never stop restarting
          # it.
          startLimitIntervalSec = 0;
          # Turn off journalctl's colours. Without TERM, systemd would ask the terminal for its type
          # with an escape sequence, which would show on the port.
          environment = {
            SYSTEMD_COLORS = "0";
            TERM = "dumb";
          };
          # The unit runs as root because root owns the journal's files. It only writes its cursor.
          serviceConfig = chalkosLib.sandbox.rootNoCaps // {
            ExecStart = lib.concatStringsSep " " [
              "${config.systemd.package}/bin/journalctl"
              "--follow"
              "--boot"
              "--lines=all"
              "--no-pager"
              "--output=cat"
              "--cursor-file=/run/chalkos-serial-log/%i.cursor"
              "_SYSTEMD_UNIT=chalkd.service"
            ];
            Restart = "always";
            # journalctl ends when the port hangs up. Start it again soon.
            RestartSec = 1;
            RestartSteps = 3;
            RestartMaxDelaySec = 5;
            RuntimeDirectory = "chalkos-serial-log";
            RuntimeDirectoryPreserve = true;
            StandardInput = "null";
            StandardOutput = "tty";
            StandardError = "journal";
            TTYPath = "/dev/%i";
            TTYReset = false;
            TTYVHangup = false;
            TTYVTDisallocate = false;
          };
        }
      ]
    );
  };
}
