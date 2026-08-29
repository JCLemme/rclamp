{
  description = "ESP32-S3 raw 802.11 beacon TX-rate / delivery probe";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    esp-dev.url = "github:mirrexagon/nixpkgs-esp-dev";
  };

  outputs = { self, nixpkgs, esp-dev }:
    let
      system = "aarch64-darwin";
      pkgs = import nixpkgs { inherit system; };
    in {
      devShells.${system}.default = pkgs.mkShell {
        name = "esp32s3-rf-probe";
        buildInputs = [
          esp-dev.packages.${system}.esp-idf-esp32s3
          pkgs.python3
          pkgs.python3Packages.pyserial
        ];
      };
    };
}
