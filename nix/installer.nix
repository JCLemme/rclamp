# Network-boot installer for a first install: the stock minimal netboot
# image, with SSH up at boot and the keys in keys.nix for root.
{ lib, modulesPath, ... }:
{
  imports = [ (modulesPath + "/installer/netboot/netboot-minimal.nix") ];

  nixpkgs.hostPlatform = "x86_64-linux";
  networking.hostName = "rclamp-installer";
  # i915 garbles the screen and froze this on the rclamp mini PC (N5105).
  boot.kernelParams = [ "nomodeset" ];

  users.users.root.openssh.authorizedKeys.keys = builtins.attrValues (import ./keys.nix);
  systemd.services.sshd.wantedBy = lib.mkForce [ "multi-user.target" ];
}
