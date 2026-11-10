# rclamp: the mini PC (AZW U59, Celeron N5105) that runs arclamp for the
# room, replacing the Raspberry Pi.
{ ... }:
let
  keyring = import ../../keys.nix;
  keys = builtins.attrValues keyring;
in
{
  imports = [
    ./hardware-configuration.nix
    ./disko.nix
  ];

  networking.hostName = "rclamp";
  time.timeZone = "America/New_York";
  system.stateVersion = "26.05";

  # Boots on UEFI or legacy BIOS; disko points GRUB at the disk's BIOS boot partition.
  boot.loader.grub = {
    enable = true;
    efiSupport = true;
    efiInstallAsRemovable = true;
  };
  # i915 on the N5105 garbles the screen and froze the netboot installer;
  # it's headless anyway, so keep the firmware framebuffer.
  boot.kernelParams = [ "nomodeset" ];

  services.openssh = {
    enable = true;
    settings = {
      PasswordAuthentication = false;
      PermitRootLogin = "prohibit-password";
    };
  };
  users.users.rose = {
    isNormalUser = true;
    extraGroups = [ "wheel" ];
    openssh.authorizedKeys.keys = [ keyring.rose ];
  };
  users.users.lem = {
    isNormalUser = true;
    extraGroups = [ "wheel" ];
    openssh.authorizedKeys.keys = [ keyring.lem ];
  };
  users.users.root.openssh.authorizedKeys.keys = keys;
  security.sudo.wheelNeedsPassword = false;

  services.tailscale.enable = true;
  # arclamp's :8080 is open on the tailnet only; elsewhere SSH, and DMX.
  networking.firewall.trustedInterfaces = [ "tailscale0" ];
  # DMX for shaders that listen for it (udp.bind), from anywhere on the
  # space's network: sACN (5568), unicast or multicast, and Art-Net (6454).
  networking.firewall.allowedUDPPorts = [
    5568
    6454
  ];
  # IGMP's queries in, so the host answers them: switches that snoop IGMP
  # stop sending a multicast group to a host that doesn't.
  networking.firewall.extraCommands = "iptables -A nixos-fw -p igmp -j nixos-fw-accept";

  nix.settings = {
    experimental-features = [
      "nix-command"
      "flakes"
    ];
    # nixos-rebuild --target-host copies store paths in as rose.
    trusted-users = [ "@wheel" ];
  };
  nix.gc = {
    automatic = true;
    dates = "weekly";
    options = "--delete-older-than 30d";
  };

  services.arclamp.enable = true;

  # Follows the deploy branch CI writes; a release that doesn't keep these up
  # is switched back from. The deploy key and Attic's read token are in
  # /var/lib/rclamp-deploy, placed by hand.
  services.rclamp-deploy = {
    enable = true;
    healthUnits = [
      "sshd.service"
      "tailscaled.service"
      "arclamp.service"
    ];
  };
}
