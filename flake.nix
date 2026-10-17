{
  description = "arclamp / rclamp — Go lighting backend dev environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachDefaultSystem (system:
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
