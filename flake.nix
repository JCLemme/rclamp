{
  description = "arclamp / rclamp — Go lighting backend, dev environment and NixOS host";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    flake-utils.url = "github:numtide/flake-utils";
    # The rclamp host, and the arclamp package it runs, track stable NixOS.
    nixpkgs-stable.url = "github:NixOS/nixpkgs/nixos-26.05";
    disko = {
      url = "github:nix-community/disko";
      inputs.nixpkgs.follows = "nixpkgs-stable";
    };
  };

  outputs = { self, nixpkgs, flake-utils, nixpkgs-stable, disko }:
    let
      lib = nixpkgs-stable.lib;
      forLinux = lib.genAttrs [ "x86_64-linux" "aarch64-linux" ];
      stable = system: nixpkgs-stable.legacyPackages.${system};

      # What a machine on the same wire serves to network-boot the installer
      # (see nix/installer.nix): kernel, initrd, boot script, and iPXE for
      # the firmware to load first.
      netboot =
        let
          pkgs = stable "x86_64-linux";
          build = self.nixosConfigurations.installer.config.system.build;
        in
        pkgs.linkFarm "rclamp-netboot" [
          { name = "bzImage"; path = "${build.kernel}/bzImage"; }
          { name = "initrd"; path = "${build.netbootRamdisk}/initrd"; }
          { name = "netboot.ipxe"; path = "${build.netbootIpxeScript}/netboot.ipxe"; }
          { name = "ipxe.efi"; path = "${pkgs.ipxe}/ipxe.efi"; }
          { name = "undionly.kpxe"; path = "${pkgs.ipxe}/undionly.kpxe"; }
        ];
    in
    {
      packages = forLinux (system:
        {
          arclamp = (stable system).callPackage ./nix/arclamp.nix { };
          default = self.packages.${system}.arclamp;
        }
        // lib.optionalAttrs (system == "x86_64-linux") { inherit netboot; });

      nixosModules.arclamp = ./nix/module.nix;
      nixosModules.rclamp-deploy = ./nix/deploy.nix;

      # Deployed by CI (.github/workflows/deploy.yaml) and rclamp-deploy on
      # the host. By hand: nixos-rebuild switch --flake .#rclamp --target-host rose@rclamp --build-host rose@rclamp --sudo
      nixosConfigurations.rclamp = lib.nixosSystem {
        modules = [
          disko.nixosModules.disko
          self.nixosModules.arclamp
          self.nixosModules.rclamp-deploy
          ./nix/hosts/rclamp
          # `nixos-version --configuration-revision` on the host names the commit.
          { system.configurationRevision = self.rev or self.dirtyRev or null; }
        ];
      };

      nixosConfigurations.installer = lib.nixosSystem {
        modules = [ ./nix/installer.nix ];
      };

      checks = forLinux (system: {
        arclamp-smoke = (stable system).callPackage ./nix/checks/smoke.nix {
          arclamp = self.packages.${system}.arclamp;
          deployDir = ./deploy;
        };
        vm = (stable system).callPackage ./nix/checks/vm.nix {
          arclampModule = self.nixosModules.arclamp;
        };
        deploy-vm = (stable system).callPackage ./nix/checks/deploy-vm.nix {
          deployModule = self.nixosModules.rclamp-deploy;
        };
      });
    }
    // flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = import nixpkgs { inherit system; };
      in
      {
        devShells.default = pkgs.mkShell {
          # go >= 1.25 (go.mod requires go 1.25.0). nixpkgs `go` is currently
          # 1.26.x, which satisfies that. arclamp and radioctl are pure Go;
          # only cmd/sandbox links V8 via cgo (clang provides the C toolchain).
          packages = [
            pkgs.go
            pkgs.gopls
            pkgs.gotools
            pkgs.git
            pkgs.clang
          ];

          # Use the toolchain from this shell; never silently fetch another over
          # the network just because go.mod names a version.
          GOTOOLCHAIN = "local";

          shellHook = ''
            echo "arclamp dev shell — $(go version)"
          '';
        };
      });
}
