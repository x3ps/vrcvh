+++
title = "Get VRCVH"
description = "Choose a build or compile the server and its embedded adapter."
weight = 10
+++

Check [GitHub Releases](https://github.com/x3ps/vrcvh/releases) first. If a release offers a file for your operating system and CPU architecture, download it from the project. On Proton, use the Linux executable to install the embedded Windows adapter. On Windows, use the Windows x64 executable.

Choose `amd64` for x64 or `arm64` for Apple Silicon and Linux ARM64. Compare the archive’s SHA-256 with its entry in `SHA256SUMS` from the same release before extracting `vrcvh` (Linux and macOS) or `vrcvh.exe` (Windows). The archives do not include server media tools.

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
