# goRaceCheck, a check that runs Go tests with the race detector: go test -race, with cgo on,
# which the detector needs, in the build of a Go package. chalkos's go-race check is built with
# it, and so is a flavor's.
let
  runTests = import ./run-tests.nix;
in
{
  # A check that runs the tests of packages, go test's package patterns, with -race and -v in the
  # build of goPackage, a buildGoModule package whose source holds those packages and their tests.
  # The check builds with goPackage's Go toolchain and module download, and fails when a test
  # fails, reports a data race, skips, or none passes. tools join the build's inputs and vars its
  # environment, for tests that need programs or files. timeout is go test's, for all packages
  # together.
  goRaceCheck =
    {
      goPackage,
      name ? "${goPackage.pname}-go-race",
      packages ? [ "./..." ],
      tools ? [ ],
      vars ? { },
      timeout ? "30m",
    }:
    goPackage.overrideAttrs (
      old:
      {
        pname = name;
        nativeBuildInputs = old.nativeBuildInputs or [ ] ++ tools;
        env = old.env or { } // {
          CGO_ENABLED = "1";
        };
        buildPhase = ''
          runHook preBuild
          ${runTests "go test -race -v -timeout ${timeout} ${toString packages}"}
          runHook postBuild
        '';
        installPhase = "touch $out";
        doCheck = false;
      }
      // vars
    );
}
