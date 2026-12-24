let
  flake = builtins.getFlake (toString ../.);
  pkgs = flake.inputs.nixpkgs.legacyPackages.${builtins.currentSystem};
  inherit (pkgs) lib pkgsStatic;
  platform = {
    x86_64-linux = {
      cpu = "x86_64";
      loader = "yt-dlp_linux";
      tool = "ed4ce84f0d9caff66f50bcca6ff6f35aae54ce8135408b3fa33abfc3cb384eb0";
      runtime = "2fca8b443c92510f1483a883f60061ad09b46b978b2631c807cd873a47ec260d";
      yt = "37490532c844b62736f0625b355ef7af7f9006ffc7a7fcb51a4a0edd07294367";
      deno = "8ce63c0f2940d01c56d01c24669876398f2308ace98791f0648e882e09cb2b63";
    };
    aarch64-linux = {
      cpu = "aarch64";
      loader = "yt-dlp_linux_aarch64";
      tool = "f0837e7448a0c1e4e650a93bb3e85802546e60654ef287576f46c71c126a9158";
      runtime = "00cbdfcf917cc6c0ff6d3347d59e0ca1f7f45a6df1a428a0d6d8a78664d87444";
      yt = "e8d0d7891d24b558aa8d99bcd159b0bc9673c07c85c3fb3ba492df8ebae08d16";
      deno = "1bd35139f9c0834e9b79d251584109cbe645954262f6378de313dae527d98e2c";
    };
  }.${builtins.currentSystem} or (throw "AppImages require x86_64-linux or aarch64-linux");
  asset = repo: tag: file: sha256: pkgs.fetchurl {
    url = "https://github.com/${repo}/releases/download/${tag}/${file}";
    inherit sha256;
  };
  notice = repo: tag: file: sha256: pkgs.fetchurl {
    url = "https://raw.githubusercontent.com/${repo}/${tag}/${file}";
    inherit sha256;
  };
  runtimeTag = "20251108";
  toolTag = "1.9.1";
  ytTag = "2026.12.12";
  denoTag = "v2.9.10";
  tool = asset "AppImage/appimagetool" toolTag "appimagetool-${platform.cpu}.AppImage" platform.tool;
  runtime = asset "AppImage/type2-runtime" runtimeTag "runtime-${platform.cpu}" platform.runtime;
  yt = asset "yt-dlp/yt-dlp" ytTag "${platform.loader}.zip" platform.yt;
  deno = asset "denoland/deno" denoTag "deno-${platform.cpu}-unknown-linux-gnu.zip" platform.deno;
  runtimeSource = notice "AppImage/type2-runtime" runtimeTag "src/runtime/runtime.c"
    "581c98a4bf7ac6289338da36122ccb91a46941c1148760eb22e3002c085180b7";
  ytLicense = notice "yt-dlp/yt-dlp" ytTag "LICENSE"
    "7e12e5df4bae12cb21581ba157ced20e1986a0508dd10d0e8a4ab9a4cf94e85c";
  denoLicense = notice "denoland/deno" denoTag "LICENSE.md"
    "f62497fffecc0852960c8d3e6934b9db86d16396e9b604072e923892cae3a588";

  libwebp = pkgsStatic.libwebp.override {
    pngSupport = false;
    jpegSupport = false;
    tiffSupport = false;
    gifSupport = false;
  };
  ffmpeg = (pkgsStatic.ffmpeg.override {
    inherit libwebp;
    withHeadlessDeps = false;
    withSmallDeps = false;
    withFullDeps = false;
    withUnfree = false;
    withShared = false;
    withStatic = true;
    withGPL = true;
    withVersion3 = true;
    withX264 = true;
    withWebp = true;
    withZlib = true;
    withDav1d = true;
    withNetwork = true;
    withSafeBitstreamReader = true;
    withPixelutils = true;
    buildFfmpeg = true;
    buildFfprobe = true;
    buildAvcodec = true;
    buildAvdevice = true;
    buildAvfilter = true;
    buildAvformat = true;
    buildAvutil = true;
    buildSwresample = true;
    buildSwscale = true;
  }).overrideAttrs (old: {
    configureFlags = old.configureFlags ++ [ "--pkg-config-flags=--static" "--extra-ldflags=-static" ];
    # The Linux fixup only adds driver runpaths to shared libraries.
    postFixup = "";
  });

  # Keep original sources, ordered patches and evaluated build settings together.
  # Tar directory sources without compression: SquashFS compresses them once.
  component = name: pkg: licenses: let
    recipe = builtins.head (lib.splitString ":" pkg.meta.position);
    settings = pkgs.writeText "${name}-build.json" (builtins.toJSON (lib.getAttrs
      (builtins.filter (key: pkg ? ${key}) [
        "version" "configureFlags" "cmakeFlags" "mesonFlags" "makeFlags" "postPatch" "preConfigure"
      ]) pkg));
  in ''
    dir="$sources/${name}"
    mkdir -p "$dir" "$licenses/${name}"
    if [[ -d ${pkg.src} ]]; then
      tar -cf "$dir/source.tar" -C ${pkg.src} .
      tree=${pkg.src}
    else
      cp ${pkg.src} "$dir/source.tar.gz"
      tree=$(mktemp -d)
      tar -xzf "$dir/source.tar.gz" --strip-components=1 -C "$tree"
    fi
    cp ${builtins.path { path = recipe; name = "${name}.nix"; }} "$dir/recipe.nix"
    cp ${settings} "$dir/build.json"
    ${lib.concatImapStringsSep "\n" (i: patch: ''
      install -m644 ${patch} "$dir/${toString i}-${baseNameOf (toString patch)}"
    '') (pkg.patches or [])}
    for file in ${lib.escapeShellArgs licenses}; do
      install -m644 "$tree/$file" "$licenses/${name}/$file"
    done
  '';
in
builtins.seq platform (pkgs.runCommand "vrcvh-appimage-${platform.cpu}" {
  nativeBuildInputs = [ pkgs.binutils pkgs.unzip ];
} ''
  set -euo pipefail
  root=$out/AppDir
  tools=$root/usr/bin/tools
  licenses=$root/usr/share/licenses
  sources=$root/usr/share/doc/vrcvh/sources
  mkdir -p "$tools" "$licenses/yt-dlp" "$sources"
  install -m755 ${tool} "$out/appimagetool"
  install -m644 ${runtime} "$out/runtime"

  install -m755 ${./appimage/AppRun} "$root/AppRun"
  install -m644 ${./appimage/vrcvh.desktop} "$root/vrcvh.desktop"
  install -m644 ${../docs/static/favicon.svg} "$root/vrcvh.svg"
  ln -s vrcvh.svg "$root/.DirIcon"
  install -Dm644 ${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt "$root/usr/share/vrcvh/ca-bundle.crt"

  unzip -q ${yt} -d yt
  mapfile -d "" loaders < <(find yt -type f -name '${platform.loader}' -print0)
  [[ ''${#loaders[@]} == 1 ]]
  cp -a "$(dirname "''${loaders[0]}")/." "$tools/"
  for name in yt-dlp deno ffmpeg ffprobe; do
    [[ ! -e $tools/$name && ! -L $tools/$name ]]
  done
  mv "$tools/${platform.loader}" "$tools/yt-dlp"
  for script in core lib; do
    test -s "$tools/_internal/yt_dlp_ejs/yt/solver/$script.min.js"
  done
  cp "$tools/_internal/THIRD_PARTY_LICENSES.txt" "$licenses/yt-dlp/"
  unzip -q ${deno} deno
  install -m755 deno "$tools/deno"
  for exe in deno yt-dlp; do
    test -x "$tools/$exe"
    headers=$(readelf -l -d "$tools/$exe")
    [[ $headers != */nix/store/* ]]
  done

  sed '/\*\/$/q' ${runtimeSource} > "$licenses/AppImage-runtime"
  cp ${denoLicense} "$licenses/Deno.md"
  cp ${ytLicense} "$licenses/yt-dlp/LICENSE"
  head -n4 ${pkgs.cacert.src} > "$licenses/cacert"
  cp ${pkgs.cacert.src} "$sources/certdata.txt"
  echo ${flake.inputs.nixpkgs.rev} > "$sources/nixpkgs-revision"
  cp ${./appimage.nix} "$sources/appimage.nix"
  ${component "ffmpeg" ffmpeg [ "LICENSE.md" "COPYING.GPLv3" "COPYING.LGPLv3" ]}
  ${component "x264" pkgsStatic.x264 [ "COPYING" ]}
  ${component "libwebp" libwebp [ "COPYING" "PATENTS" ]}
  ${component "dav1d" pkgsStatic.dav1d [ "COPYING" ]}
  ${component "zlib" pkgsStatic.zlib [ "LICENSE" ]}
  ${component "musl" pkgsStatic.stdenv.cc.libc [ "COPYRIGHT" ]}
  test -z "$(find "$licenses" "$sources" -type f -empty -print -quit)"

  for exe in ffmpeg ffprobe; do
    file=${ffmpeg.bin}/bin/$exe
    headers=$(readelf -l -d "$file")
    if [[ $headers == *INTERP* || $headers == *NEEDED* ]]; then
      echo "Not static: $file" >&2
      exit 1
    fi
    install -m755 "$file" "$tools/$exe"
  done

  while IFS= read -r -d "" link; do
    target=$(realpath -e "$link")
    [[ $(readlink "$link") != /* && $target == "$root"/* ]]
  done < <(find "$root" -type l -print0)
'')
