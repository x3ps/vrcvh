{ lib, buildGoModule, version, gnumake, makeWrapper, ffmpeg-full, yt-dlp, deno }:

let
  goFiles = lib.fileset.fileFilter (f: f.hasExt "go");
in
buildGoModule {
  pname = "vrcvh";
  inherit version;

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../Makefile
      (goFiles ../cmd)
      (goFiles ../internal)
      ../cmd/vrcvh/config.example.toml
      ../internal/store/migrations
      ./systemd
    ];
  };
  goSum = ../go.sum;
  vendorHash = "sha256-foEnhdnchdTMTxISaCLImia5LNeg080r31qOwYiKZ+M=";

  subPackages = [ "cmd/vrcvh" ];
  env.CGO_ENABLED = 0;
  ldflags = [ "-X main.version=${version}" ];

  nativeBuildInputs = [ gnumake makeWrapper ];
  # Build the embedded Windows helper after vendoring, before compiling the CLI.
  postConfigure = ''
    export GOFLAGS="$GOFLAGS -buildvcs=false"
    make wrapper
  '';

  postInstall = ''
    mkdir -p "$out/libexec/tools"
    mv "$out/bin/vrcvh" "$out/libexec/vrcvh"
    ln -s ${lib.getExe' ffmpeg-full "ffmpeg"} "$out/libexec/tools/ffmpeg"
    ln -s ${lib.getExe' ffmpeg-full "ffprobe"} "$out/libexec/tools/ffprobe"
    ln -s ${lib.getExe yt-dlp} "$out/libexec/tools/yt-dlp"
    ln -s ${lib.getExe deno} "$out/libexec/tools/deno"
    makeWrapper "$out/libexec/vrcvh" "$out/bin/vrcvh"
  '';

  meta = {
    mainProgram = "vrcvh";
    homepage = "https://github.com/x3ps/vrcvh";
  };
}
