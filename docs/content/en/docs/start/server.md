+++
title = "Run a local server"
description = "Start on one PC, check prerequisites and verify private access."
weight = 20
+++

Already have an address and token? [Connect directly]({{< relref "/docs/start/vrchat" >}}). Otherwise, put [VRCVH]({{< relref "/docs/start/get" >}}) on `PATH` and keep the default `127.0.0.1:17654` listener private. Anyone with the shared token and access to that API has full control.

## Prepare the server

Install trusted builds of FFmpeg with **libx264, libwebp and AAC**, ffprobe, yt-dlp with its matching **EJS** package, and Deno. Include required DLLs on Windows. Set [tool paths]({{< relref "/docs/reference/config" >}}) explicitly or use `tools/` beside the executable, then the service account’s `PATH`. Never use the game’s `yt-dlp.exe` as a server tool.

Generate **32 random bytes encoded as 64 hex characters** in a password manager. Keep this token there. The prompts below hide your input, but the resulting environment variable is readable by child processes. Don’t put it in TOML or arguments.

## Create a private working directory

Choose **one** shell. Use a fresh folder outside the source tree on local storage. `init` writes `config.toml` without replacing an existing file. For a restart, return to that directory, skip `init` and repeat just the token prompt and export.

### Bash

```bash
umask 077
mkdir -p "$HOME/.local/share/vrcvh"
cd "$HOME/.local/share/vrcvh"
vrcvh init
set +x
IFS= read -rs -p 'VRCVH_TOKEN: ' VRCVH_TOKEN; echo
export VRCVH_TOKEN
```

### PowerShell

Use your private Windows profile and check that other users have no access to the folder.

```powershell
$dir = Join-Path $env:LOCALAPPDATA 'VRCVH'
New-Item -ItemType Directory -Path $dir -Force | Out-Null
Set-Location $dir
vrcvh init
$secret = Read-Host 'VRCVH_TOKEN' -AsSecureString
$env:VRCVH_TOKEN = [Net.NetworkCredential]::new('', $secret).Password
Remove-Variable secret
```

## Check, then start

```sh
vrcvh doctor
```

Fix each `FAIL` [before proceeding]({{< relref "/docs/help/troubleshooting" >}}). This checks local programs, the account, storage and whether the port is free. It cannot verify remote playback. When checks pass, leave this terminal running:

```sh
vrcvh serve
```

## Verify in a second terminal

On this PC expect `ready` from `GET http://127.0.0.1:17654/healthz`. In Bash:

```bash
curl -fsS http://127.0.0.1:17654/healthz
```

In PowerShell:

```powershell
Invoke-RestMethod http://127.0.0.1:17654/healthz
```

In that second terminal, switch to the same folder and set the **same token** via the prompt above. Check that the private API returns server details:

```sh
vrcvh status
```

Next, [install the adapter]({{< relref "/docs/start/vrchat" >}}). To stop, press Ctrl+C in the server terminal. Restart after editing TOML or changing the token; existing playback links expire on restart.
