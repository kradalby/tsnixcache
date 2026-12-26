# callPackage-style, so `.override { buildGoModule = …; }` swaps the Go.
{ lib, buildGoModule }:
let
  # TODO(gvisor-patches): drop each one when the gVisor in go.mod contains it,
  # then this list and postConfigure: https://github.com/kradalby/tsnixcache/issues/14
  # In order: each applies on top of the one before.
  gvisorPatches = [
    ./nix/patches/gvisor-16081.patch
    ./nix/patches/gvisor-15432.patch
    ./nix/patches/gvisor-17684.patch
  ];
in
buildGoModule (finalAttrs: {
  pname = "tsnixcache";
  version = "0-unstable-2026-12-01";
  src = lib.fileset.toSource {
    root = ./.;
    fileset = lib.fileset.unions [
      ./go.mod
      ./go.sum
      (lib.fileset.fileFilter (f: f.hasExt "go") ./.)
      # db/db.go embeds the schema.
      ./db/schema.sql
    ];
  };
  vendorHash = (lib.importJSON ./flakehashes.json).vendor.sri;
  # TODO(gvisor-patches): tsnet's TCP crawls after a burst loss and under packet
  # reordering (tailscale/tailscale#21946, google/gvisor#14092), and no release
  # has the fixes. Plain `go build` does not get them, and 15432 and most of 16081
  # only act with TS_NETSTACK_ENABLE_RACK=true. --forward fails the build
  # when upstream already has a patch, so a stale one cannot linger.
  postConfigure = ''
    chmod -R u+w vendor/gvisor.dev/gvisor/pkg/tcpip/transport/tcp
  ''
  + lib.concatMapStrings (p: ''
    patch --forward --fuzz=0 -p1 -d vendor/gvisor.dev/gvisor <${p}
  '') gvisorPatches;
  subPackages = [ "cmd/tsnixcache" ];
  env.CGO_ENABLED = "0";
  # GET /version serves cache.Version.
  ldflags = [ "-X github.com/kradalby/tsnixcache/cache.Version=${finalAttrs.version}" ];
  meta = {
    description = "Nix binary cache that serves from /nix/store and accepts pushes via standard HTTP protocol";
    homepage = "https://github.com/kradalby/tsnixcache";
    license = lib.licenses.eupl12;
    mainProgram = "tsnixcache";
  };
})
