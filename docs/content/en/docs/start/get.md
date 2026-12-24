+++
title = "Get VRCVH"
description = "Choose a build or compile the server and its embedded adapter."
weight = 10
+++

Check [GitHub Releases](https://github.com/x3ps/vrcvh/releases) first. If a release offers a file for your operating system and CPU architecture, download it from the project. On Proton, use the Linux executable to install the embedded Windows adapter. On Windows, use the Windows x64 executable.

Choose `amd64` for x64 or `arm64` for Apple Silicon and Linux ARM64. Compare the archive’s SHA-256 with its entry in `SHA256SUMS` from the same release before extracting `vrcvh` (Linux and macOS) or `vrcvh.exe` (Windows). The archives do not include server media tools.

## Linux AppImage with server tools

On a glibc system such as Ubuntu 22.04+, Debian 12+ or Fedora, choose `vrcvh_<tag>_linux_<arch>.AppImage` for the CLI with FFmpeg, ffprobe, yt-dlp, EJS and Deno. Check its SHA-256 against the release’s `SHA256SUMS`, then rename it to `vrcvh.AppImage`. No Nix installation is needed.

```sh
chmod +x vrcvh.AppImage
./vrcvh.AppImage version
```

Without FUSE, use a private temporary directory for each run:

```sh
(
  tmp=$(mktemp -d) || exit 1
  trap 'rm -rf "$tmp"' EXIT
  TMPDIR="$tmp" ./vrcvh.AppImage --appimage-extract-and-run version
)
```

For systemd, extract once into a **new, private, permanent** directory. Keep the entire `squashfs-root`, including `usr/bin/tools`. Use `squashfs-root/AppRun` instead of `vrcvh` in later commands. After configuring the server, install the user service with an absolute configuration path:

```sh
image="$PWD/vrcvh.AppImage"
mkdir -m 700 "$HOME/vrcvh-app" &&
  cd "$HOME/vrcvh-app" &&
  "$image" --appimage-extract &&
  squashfs-root/AppRun service install --user \
    --config "$HOME/.config/vrcvh/config.toml"
```

## Build if there’s no suitable file

From the [source](https://github.com/x3ps/vrcvh) root on Linux or macOS with Nix, `flakes` and `nix-command` enabled, choose one target. The first build needs network access.

```bash
nix develop --no-update-lock-file . -c make build
```

This produces `bin/vrcvh` for the build host. To produce `bin/vrcvh.exe` for Windows x64 instead:

```bash
nix develop --no-update-lock-file . -c make windows
```

In an extracted source archive replace `.` with `path:.`. Keep runtime data, private files and secrets outside the source tree: even ignored files can enter the Nix store.

## Check the executable

Move the chosen executable to a trusted directory on your `PATH`. Open a new terminal:

```sh
vrcvh version
```

Expect a version number. If the command isn’t found, try `./vrcvh version` or `.\vrcvh.exe version` from its directory and fix `PATH`. If the OS cannot run it, recheck the architecture.

The adapter is built in. [Connect to a server]({{< relref "/docs/start/vrchat" >}}) with only the client, or [install the media tools and run your own]({{< relref "/docs/start/server" >}}).
