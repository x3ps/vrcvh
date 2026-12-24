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
      inherit (nixpkgs) lib;
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];
      forSystem = system:
        let
          intel = system == "x86_64-darwin";
          pkgs = (if intel then intel-darwin else nixpkgs).legacyPackages.${system};
        in {
          inherit pkgs;
          compiler = intel-darwin.legacyPackages.${system}.go_1_27;
        };
    in {
      packages = lib.genAttrs systems (system:
        let
          inherit (forSystem system) pkgs compiler;
          vrcvh = pkgs.callPackage ./packaging/package.nix {
            buildGoModule = pkgs.buildGoModule.override { go = compiler; };
            version = "unstable-${self.shortRev or self.dirtyShortRev or "local"}";
          };
        in {
          inherit vrcvh;
          default = vrcvh;
        });

      devShells = lib.genAttrs systems (system:
        let
          inherit (forSystem system) pkgs compiler;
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
          shell = packages: pkgs.mkShellNoCC { inherit packages; GOTOOLCHAIN = "local"; };
          base = with pkgs; [ compiler gnumake git jq ];
          build = with pkgs; base ++ [ zip unzip gnutar gzip ];
          media = with pkgs; [ ffmpeg-full yt-dlp deno curl ];
          docs = with pkgs; [ hugo pagefind gnumake ];
          image = with pkgs; [ docker-client docker-compose skopeo ];
        in {
          build = shell build;
          test = shell (build ++ media ++ [ pkgs.stdenv.cc ]
            ++ lib.optional pkgs.stdenv.hostPlatform.isLinux pkgs.caddy);
          audit = shell (base ++ [ pkgs.govulncheck pkgs.curl ]);
          lint = shell [ pkgs.actionlint pkgs.gnumake pkgs.git ];
          docs = shell docs;
          default = pkgs.mkShell {
            packages = with pkgs; build ++ media ++ docs ++ [ gopls sqlite lb pkg-config stdenv.cc ]
              ++ lib.optionals stdenv.hostPlatform.isLinux (image ++ [ systemd caddy actionlint govulncheck ]);
            GOTOOLCHAIN = "local";
          };
        } // lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          image = shell (base ++ image ++ [ pkgs.curl ]);
        });

      nixosModules.default = import ./packaging/nixos-module.nix { inherit self; };

      checks = lib.genAttrs systems (system:
        let
          inherit (forSystem system) pkgs;
          package = self.packages.${system}.default;
        in {
          package = pkgs.runCommand "vrcvh-package-test" { } ''
            export HOME="$TMPDIR/home"
            mkdir -m 700 "$HOME"
            exe=${lib.getExe package}
            "$exe" init --config "$HOME/config.toml"
            test "$("$exe" --version)" = "vrcvh version ${package.version}"
            env -i HOME="$HOME" PATH=/nonexistent VRCVH_TOKEN="$(printf '%064d' 1)" \
              "$exe" doctor --config "$HOME/config.toml"
            touch "$out"
          '';
        } // lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          nixos = import ./packaging/nixos-test.nix {
            inherit pkgs;
            module = self.nixosModules.default;
          };
        });
    };
}
