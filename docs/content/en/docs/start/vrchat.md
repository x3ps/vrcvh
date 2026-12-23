+++
title = "Connect VRChat"
description = "Install the optional resolver adapter on Windows or Steam/Proton."
weight = 30
+++

> **This replaces the game’s `yt-dlp.exe`.** Read [how to undo the installation]({{< relref "/docs/guides/adapter#restore-the-original" >}}) first. [VRChat’s warning](https://ask.vrchat.com/t/video-players-having-issues/34472/13) concerns replacing its customized resolver with ordinary upstream yt-dlp and losing safety changes. It neither endorses nor bans VRCVH. This is an independent adapter, not the original resolver.

## Choose the address

[Get VRCVH]({{< relref "/docs/start/get" >}}) on the gaming PC. For a [server on this PC]({{< relref "/docs/start/server" >}}), use `http://127.0.0.1:17654`. For another computer, ask an operator you trust for the **HTTPS playback address** and token over a private channel. Replace the entire loopback address in both commands below, for example with `https://video.example.org`. Do not add a path, ticket or token. You don’t need to run a second server.

## Preview and install

Close VRChat and **fully exit Steam**, including its tray icon. Run the native client as your usual gaming user, not as administrator or root.

```sh
vrcvh wrapper install vrchat --backend http://127.0.0.1:17654 --dry-run
```

Check that the reported target is in the correct `Tools` directory. If no path is found or several match, add `--path "…"` for the existing directory **or** `--target "…"` for the full path to `yt-dlp.exe` on both runs. Substitute the actual path. Never create a guessed Proton prefix.

- **Windows:** look under `%USERPROFILE%\AppData\LocalLow\VRChat\VRChat\Tools`.
- **Steam/Proton:** check the Steam library that holds the game, including additional libraries and Flatpak Steam. Look for `steamapps/compatdata/438100/pfx/drive_c/users/steamuser/AppData/LocalLow/VRChat/VRChat/Tools`.

Only when the preview is correct, repeat without `--dry-run` and check the recorded target and installation state:

```sh
vrcvh wrapper install vrchat --backend http://127.0.0.1:17654
vrcvh wrapper status vrchat
```

Preserve `yt-dlp.original.exe` if present and the journal shown by the installer. For more than one server, use [adapter TOML]({{< relref "/docs/reference/wrapper" >}}) instead of `--backend`.

## Set VRChat launch options

**Never put the token in Steam launch options.** With `vrcvh launch`, the game command and processes inheriting its environment can read the token. Use a trusted command. The installed adapter must already point to the same backend and use `VRCVH_TOKEN`; launch does not edit `vrcvh.toml`.

For a local server, place a private `token.env` beside the server TOML, outside the game directory. Write just `VRCVH_TOKEN=VALUE`, replacing `VALUE` with the server’s **32 random bytes in hex**, not a password. No quotes, spaces, comments or BOM. Use a regular file, not a symlink. On Linux use mode `0600` or `0400`. On Windows use local NTFS with your account as owner and only your account granted access, including inherited permissions. An existing `VRCVH_TOKEN` takes precedence over this file; `--env-file` overrides both.

In Steam → VRChat → Properties → Launch Options, choose **one** line. Replace the paths with your absolute paths. Leave `%command%` unquoted and keep any game flags **after** it. Start VRChat normally through Steam, without selecting a game EXE or Proton yourself.

**Linux and Proton**

```text
"/home/player/.local/bin/vrcvh" launch --config "/home/player/.config/vrcvh/config.toml" -- %command%
```

**Windows**

```text
"C:\Apps\VRCVH\vrcvh.exe" launch --config "C:\Users\Player\VRCVH\config.toml" -- %command%
```

With `--config`, launch starts a loopback server or verifies that the existing one knows the secret. Its own settings apply if reused. Verification is only at startup; keep the adapter address trusted. A server started here stops when the direct Steam command exits, even if a second game still uses it. If setup fails, the game starts without the token. The adapter will refuse playback, not restore the original resolver.

### Separate service or Steam Flatpak

For a trusted remote server, an older server without launch verification, or a loader that exits early, run the server independently and use `--client-only`. This mode does **not** check the backend. Give the player a private client token file, not access to the service TOML, key or data.

For Flatpak, run the server **outside** the sandbox. Place only the executable Linux `vrcvh` (from `make build`, built without CGO) and a client `token.env` with mode `0600` in `~/vrcvh-steam`. Grant read-only access and restart Steam:

```sh
flatpak override --user --filesystem="$HOME/vrcvh-steam:ro" com.valvesoftware.Steam
```

```text
"/home/player/vrcvh-steam/vrcvh" launch --client-only --env-file "/home/player/vrcvh-steam/token.env" -- %command%
```

Other sandbox processes can also read that file. [Steam Flatpak shares the network](https://github.com/flathub/com.valvesoftware.Steam/blob/master/com.valvesoftware.Steam.yml); no host execution, whole-home or server directory [permissions](https://docs.flatpak.org/en/latest/sandbox-permissions.html) are needed.

## Alternative: start Steam with the token

Without `launch`, start the server separately. Steam and all its children can read the variable. Use a trusted session and fully exit Steam before changing it.

### Windows

Start Steam from PowerShell after entering the token at the hidden prompt. Adjust the executable path for a custom installation.

```powershell
$secret = Read-Host 'VRCVH_TOKEN' -AsSecureString
$env:VRCVH_TOKEN = [Net.NetworkCredential]::new('', $secret).Password
Remove-Variable secret
Start-Process "${env:ProgramFiles(x86)}\Steam\steam.exe"
```

### Linux and Proton

Start Steam from Bash:

```bash
set +x
IFS= read -rs -p 'VRCVH_TOKEN: ' VRCVH_TOKEN; echo
export VRCVH_TOKEN
steam
```

For **Flatpak**, replace the last line with `flatpak run com.valvesoftware.Steam` in the same shell. Check that the sandbox inherits the variable, not its value in logs. If it is filtered, review the launcher’s environment policy rather than putting the secret on the command line.

## Verify in the game

Launch VRChat from that Steam session. [Test a video]({{< relref "/docs/start/play" >}}). The adapter handles only links the game passes to its resolver. If files changed unexpectedly, stop and [check the installation]({{< relref "/docs/guides/adapter" >}}) instead of forcing an overwrite.
