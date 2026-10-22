# arclamp, its V8 sandbox and radioctl, built from backend/.
{ buildGoModule }:
buildGoModule {
  pname = "arclamp";
  version = "unstable";
  src = ../backend;

  # Whole module zips: `go mod vendor` would drop v8go's deps/include headers.
  # When go.sum changes, build once and copy the "got:" hash from the error.
  proxyVendor = true;
  vendorHash = "sha256-/fRCxA/OSYe/QGx01TvT3nCaUp1gxzFInxJVjC9L9Xk=";

  subPackages = [
    "cmd/arclamp"
    "cmd/sandbox"
    "cmd/radioctl"
  ];
  # sandbox links V8 through cgo; v8go's headers typedef bool, which GCC 15's
  # default C23 rejects.
  env = {
    CGO_ENABLED = 1;
    CGO_CFLAGS = "-std=gnu17";
  };
  ldflags = [
    "-s"
    "-w"
  ];

  meta.mainProgram = "arclamp";
}
