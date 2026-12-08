# callPackage-style, so `.override { buildGoModule = …; }` swaps the Go.
{ lib, buildGoModule }:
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
