+++
title = "The config.toml file"
description = "Startup TOML, storage paths, tools, credentials and named destinations."
weight = 20
+++

`vrcvh init` creates a private, commented `config.toml` without overwriting an existing file. `serve` and `doctor` require it in the working directory unless you give `--config FILE`. An API client may omit the implicit file, but an explicitly named file must exist. Relative paths in the document start at **the directory containing the TOML**, not the executable. No shell expansion.

Unknown fields, duplicate keys and wrong types are errors. Use a single document: [application settings]({{< relref "/docs/reference/settings" >}}) and [rules and profiles]({{< relref "/docs/reference/policies" >}}) are top-level sections too. Environment variables do not override these settings. Stop, edit, run `vrcvh doctor` and restart to apply changes. The [adapter file]({{< relref "/docs/reference/wrapper" >}}) has a different schema.

## Token and master key

`VRCVH_TOKEN` is required in the server and diagnostic process environment. Use a password manager to generate **32 random bytes as 64 hex digits**. Accepted: 32–512 ASCII bytes, letters, digits and `._~+/-`, with optional `=` padding only at the end. No whitespace. See [hidden input examples]({{< relref "/docs/start/server" >}}). Never put the value in TOML, command arguments or logs.

One token serves all clients. It grants **full control** wherever the private API is reachable. Rotate by changing the service environment, restarting and updating every client. This is not the 32-byte binary master key: preserve that file separately with the matching [backup]({{< relref "/docs/guides/privacy" >}}). Restart also ends existing playback sessions.

## Listener and playback address

| Path | Type · default | Meaning |
|---|---|---|
| `server.listen` | string · `127.0.0.1:17654` | TCP host and port (1–65535). Keep on loopback. A non-loopback bind requires HTTPS `public_url` and a nonempty trusted proxy list. |
| `server.public_url` | string · local HTTP origin | Base for playback tickets, not management. Derived from a loopback listener; otherwise required. |
| `server.trusted_proxies` | string array · `[]` | IP addresses or CIDR networks of immediate reverse proxies allowed to forward HTTPS. |

An origin here and in `servers` means HTTPS with a host and optional port 1–65535, no credentials, path except `/`, query, fragment or percent escapes. HTTP is only valid on loopback. Direct local requests need a loopback peer and local Host with the listener port. Forwarded requests require a trusted peer, the configured public Host and `X-Forwarded-Proto: https`. **This check does not restrict routes.** Keep management private; use [Caddy’s two-route configuration]({{< relref "/docs/deploy/https" >}}) for external playback.

## Storage

| Path | Type · default | Meaning |
|---|---|---|
| `storage.data` | string · `data` | Local database and state. One server per directory. |
| `storage.cache` | string · `cache` | Managed persistent media under `vrcvh-media`. |
| `storage.temp` | string · `temp` | Working files under `vrcvh-work`; not a library. |
| `storage.key_file` | string · `secrets/master.key` | Private binary key path. If omitted or empty, `secrets/master.key` under the **parent of data**. Created on first fresh start. |
| `storage.import_root` | string · disabled | Existing root for server-side `link` and `reference` imports. Does not limit client uploads. |

Data, cache and temp must be nonempty paths. All directories, including imports, must be distinct and non-nested even through symlinks. Keep the key outside them. `init` explicitly writes a TOML-relative key path: adjust it if moving storage. Use a regular 32-byte file, mode `0600` or `0400` on Unix, owned by and accessible only to the running identity on Windows. Do not mix in legacy data.

## Programs and logs

| Path | Type · default | Meaning |
|---|---|---|
| `tools.yt_dlp` | string · automatic | Path to yt-dlp with EJS. The VRChat adapter is rejected. |
| `tools.ffmpeg` | string · automatic | Path to FFmpeg with libx264, libwebp and AAC. |
| `tools.ffprobe` | string · automatic | Path to ffprobe for media analysis. |
| `tools.deno` | string · automatic | Path to the Deno runtime used with EJS. |
| `logging.level` | string · `info` | Minimum severity: `debug`, `info`, `warn`, `error`. |
| `logging.format` | string · `text` | Server stderr: `text` or `json`. |

Explicit paths win. Otherwise VRCVH checks `tools/` beside its executable first, then absolute service `PATH` entries excluding the working directory. On Windows include `.exe`. API clients need no media programs.

## Named CLI destinations

```toml
[servers.office]
url = "http://127.0.0.1:17654"
token_env = "VRCVH_OFFICE_TOKEN"
```

| Path | Type · default | Meaning |
|---|---|---|
| `servers.<name>.url` | string · required | Origin used by `--server NAME`. |
| `servers.<name>.token_env` | string · required | Variable name, not a value: `[A-Za-z_][A-Za-z0-9_]*`. |

Both `servers` and `profiles` are empty by default. Names match `[A-Za-z0-9_-][A-Za-z0-9_.-]*`; quote dotted names in TOML. `vrcvh --server office status` uses the named variable containing the same server token. This does not create another token or change the server listener.

## Server cookie profiles

```toml
[profiles.video]
service = "youtube"
kind = "file"
source = "secrets/youtube.txt"
```

| Path | Type · default | Meaning |
|---|---|---|
| `profiles.<name>.kind` | string · required | `file` for Netscape cookies, `browser` for a dedicated profile, `none` for no credentials. |
| `profiles.<name>.service` | string · required except `none` | Service name or domain. Only matching hosts use it. |
| `profiles.<name>.source` | string · required except `none` | Private file path or `browser[:profile]`. Must be empty for `none`. |

Recognized service names: `youtube`, `twitch`, `vimeo`, `tiktok`, `twitter` (including x.com), `instagram`, `bilibili`, `vk`, `rutube`, `dailymotion`, `soundcloud`. Domains are matched by registrable domain, not substring. The Netscape file must contain only that service’s cookies, at least one usable cookie and at most 1 MiB. Keep it private.

Browser names: `brave`, `chrome`, `chromium`, `edge`, `firefox`, `opera`, `safari`, `vivaldi`, `whale`. A suffix with a path separator resolves relative to TOML unless absolute. The process needs the OS account’s browser and keyring access. Use a separate profile only. Select the profile via `cookies.default` or a [rule]({{< relref "/docs/reference/policies" >}}); anyone allowed to request matching media may trigger use of that account. Read [privacy precautions]({{< relref "/docs/guides/privacy" >}}) first.
