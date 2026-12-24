{
  description = "VRChat Video Helper";
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    # 26.11 removed x86_64-darwin; 26.05 is the last supporting branch.
    intel-darwin.url = "github:NixOS/nixpkgs/nixpkgs-26.05-darwin";
    lorebook-src = { url = "github:bobuk/lorebook/v0.1.2"; flake = false; };
  };
  outputs = { self, nixpkgs, intel-darwin, lorebook-src }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];
    in {
      devShells = nixpkgs.lib.genAttrs systems (system:
        let
          intel = system == "x86_64-darwin";
          pkgs = (if intel then intel-darwin else nixpkgs).legacyPackages.${system};
          compiler = if intel then pkgs.go_1_27 else pkgs.go;
          lb = pkgs.rustPlatform.buildRustPackage {
            pname = "lorebook";
            version = "0.1.2";
            src = lorebook-src;
            cargoLock.lockFile = "${lorebook-src}/Cargo.lock";
            cargoBuildFlags = [ "-p" "lorebook" ];
            cargoTestFlags = [ "-p" "lorebook" ];
            nativeBuildInputs = [ pkgs.git pkgs.pkg-config ];
            buildInputs = [ pkgs.sqlite ];
          };
        in { default = pkgs.mkShell {
          packages = with pkgs; [ compiler gopls gnumake git sqlite ffmpeg-full yt-dlp deno curl jq lb pkg-config stdenv.cc hugo pagefind ]
            ++ lib.optionals stdenv.hostPlatform.isLinux [
              docker-client docker-compose systemd caddy actionlint govulncheck zip unzip
            ];
          GOTOOLCHAIN = "local";
        }; });
    };
}
