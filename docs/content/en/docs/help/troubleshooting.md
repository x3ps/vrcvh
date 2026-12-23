+++
title = "Video not working?"
description = "Narrow a failure down to the player, adapter, source or server."
weight = 10
+++

Start with the symptom. Change **one thing at a time**. Use only material you may play and wait at least five seconds between new links, even on different players.

## Black screen or no sound

1. In the same world compare a known working, authorized MP4 (H.264/AAC) with the problem source. Try both in another world. If just one world fails, check its controls, permissions and player. `AccessDenied` and `RateLimited` are [VRChat player errors]({{< relref "/docs/start/play" >}}), not necessarily server responses.
2. If even direct MP4 fails everywhere, check the game and codecs before changing the server. On Linux, record the Steam compatibility tool and version. [Linux players report different results with different Proton builds](https://www.reddit.com/r/VRchat/comments/1vlj2wp/). Compare a supported configuration and undo one change at a time; don’t paste arbitrary launch commands.
3. If only hosted videos fail, have the operator compare `vrcvh sessions` during a new request with `vrcvh wrapper status vrchat` on the game PC. Direct links can bypass the resolver, and a failed resolution may create no session. A session but no picture points you toward the playback address, TLS, player or codecs.

## Adapter missing or in conflict

Close the game. If discovery finds zero or multiple directories, repeat [the preview]({{< relref "/docs/start/vrchat" >}}) with the actual `--path` or `--target`. For Proton, check the library containing app `438100`, including Flatpak. Do not invent a directory.

For `missing or invalid backend token` with `launch`, check stderr, the [token source and file permissions]({{< relref "/docs/start/vrchat" >}}) and that the adapter uses `VRCVH_TOKEN`. Without `launch`, quit Steam completely and relaunch from the environment with the correct `token_env`. `cannot read vrcvh.toml beside the wrapper` means the adapter cannot read its own file, not the server TOML. Check the journal and [repair or roll back]({{< relref "/docs/guides/adapter" >}}). If the target, backup or configuration is unfamiliar, preserve it and stop. `--force` does not authorize replacing unknown files.

## Server won’t start

Work as the service account, with the server stopped. Run `vrcvh doctor` in the [private working directory]({{< relref "/docs/start/server" >}}).

- **`configuration file not found; run vrcvh init`** — check the current directory and `--config` path. Run `vrcvh init` only for a new file. For `invalid system TOML: check field names, types and syntax`, compare with the [reference]({{< relref "/docs/reference/config" >}}); unknown keys are rejected.
- **`missing or invalid VRCVH_TOKEN`** — set the variable in the actual server process environment. Re-enter the saved 64-character hex token without quotes, spaces or newlines. Never print it. If you change it, restart and update every client.
- **Tool or encoder `FAIL`** — verify the service’s paths and permissions, not just your shell’s. Check ffprobe, FFmpeg with libx264, libwebp and AAC, and Deno. For `yt-dlp EJS`, install matching yt-dlp and EJS together and make Deno executable. The adapter is not a server tool.
- **`API` / `cannot bind`** — stop the existing instance before running diagnostics. If another program owns the port, choose a free loopback port and update clients and the reverse proxy too.
- **`storage directories must not overlap`** — use distinct writable sibling directories for data, cache, temp and optional imports, even after symlinks resolve. Keep the key separately. For legacy data or sidecars, leave old files intact. Back them up and select **fresh empty locations** for a new installation. Never substitute a new key for an existing database’s lost key.

## HTTP or certificate error

- **401** on resolve: confirm the server address and token environment after rotation. Never send credentials to an unverified origin.
- **403**: for `invalid_origin`, check the local Host and port, or the [trusted proxy address, public Host and HTTPS protocol]({{< relref "/docs/deploy/https" >}}). Otherwise check access rules and whether the playback link expired. Request a fresh link through the player.
- **404**: the public proxy deliberately hides private routes. Run `vrcvh status` locally, not against the public playback address. Verify the public domain and allowed method/path; a stale session may require a new resolution.
- **TLS**: check the hostname, DNS, clock, certificate chain and expiry. Use the final HTTPS origin, not a redirect. Never disable verification.

## One source fails

On the private API, replace the example with an authorized public URL. The first command checks policy; the second may contact the source.

```sh
vrcvh inspect https://media.example.org/clip.mp4
vrcvh inspect https://media.example.org/clip.mp4 --resolve
```

For `no_compatible_format`, compare player, [quality profile and bandwidth limits]({{< relref "/docs/guides/playback" >}}) with available tracks. Restore known good settings and restart. Try AVPro for live. DRM or SABR-only media without a usable format cannot be fixed by retrying. Use another authorized source.

## Report safely

Include `vrcvh version`, OS, Proton version if relevant, player, local vs HTTPS, failed check names, sanitized error code and the two-world comparison. Omit tokens, cookies, keys, profiles, private paths, full URLs, tickets and unredacted logs or screenshots.
