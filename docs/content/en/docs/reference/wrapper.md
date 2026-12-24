+++
title = "Adapter configuration"
description = "Set quality, token variables and fallback order in vrcvh.toml."
weight = 50
+++

The Windows adapter reads `vrcvh.toml` beside its `yt-dlp.exe` each time the game calls it. This is **not** the server’s `config.toml` or the CLI’s `servers` table. Unknown fields fail validation. Do not store tokens in either file.

## One server

For [simple installation]({{< relref "/docs/start/vrchat" >}}), `--backend http://127.0.0.1:17654` uses `VRCVH_TOKEN` and requests profile `default`. For explicit settings, create a separate private file, for example `vrcvh.toml` in your own working directory:

```toml
[client]
quality = "default"

[[backends]]
name = "local"
url = "http://127.0.0.1:17654"
token_env = "VRCVH_TOKEN"
```

With the game closed, preview the target, then repeat without `--dry-run` if correct. Use `--config` **instead of** `--backend`.

```sh
vrcvh wrapper install vrchat --config vrcvh.toml --dry-run
```

`vrcvh wrapper repair vrchat --config vrcvh.toml --dry-run` can preview restoring an installer-created file from an exact matching copy. Do not change tracked files in place. To switch settings, follow [uninstall and reinstall]({{< relref "/docs/guides/adapter" >}}).

## Multiple servers

Use this **instead** of the previous example. Replace the sample domain with a trusted playback origin. Set each variable separately in the environment inherited by Steam and restart Steam. Every operator tried may see the video link.

```toml
[client]
quality = "low"

[[backends]]
name = "home"
url = "http://127.0.0.1:17654"
token_env = "VRCVH_HOME_TOKEN"
priority = 1
connect_timeout = "2s"

[[backends]]
name = "friends"
url = "https://video.example.org"
token_env = "VRCVH_FRIENDS_TOKEN"
priority = 2
connect_timeout = "3s"
```

## Fields

| Path | Type · default | Meaning |
|---|---|---|
| `client.quality` | string · `default` | Nonblank profile name sent to every server. Choose a [profile]({{< relref "/docs/reference/settings" >}}) each server knows. |
| `client.respect_player_height` | boolean · `false` | Set to `true` in `[client]` to cap the server's target at the game's numeric height limit. Server rules and profile limits always apply. |
| `backends` | array of tables · required | One or more `[[backends]]` entries. |
| `backends.name` | string · required | Nonblank, unique, case-sensitive label. |
| `backends.url` | string · required | HTTPS origin; HTTP only on loopback. Optional port 1–65535. No credentials, query, fragment or path beyond `/`. |
| `backends.token_env` | string · required | Environment variable name `[A-Za-z_][A-Za-z0-9_]*`. Unique ignoring case, including on Proton. |
| `backends.priority` | integer · `0` | Ascending, including negative values. Ties keep file order. |
| `backends.connect_timeout` | string · `3s` | Positive Go duration, e.g. `500ms` or `2.5s`. Limits dialing and the TLS handshake, not playback. |

By default the game’s `[height<=?720]` does not override the 1080p target. With the option enabled, `[height<=?720]`, `[height<=720]` and `[height<721]` in `-f` or `--format` all send `max_height = 720`. No recognized ceiling means no extra field. The expression itself is neither executed nor forwarded. **Upgrade the server first:** older servers reject the new field. Older adapters continue to work.

The server budgets 18 seconds for game resolution. It aims to finish the main attempt by 15 seconds, including up to 9 seconds for MP4 indexing, leaving time for an alternative. These are preparation limits, not guarantees of startup speed or player support.

## When the next server is tried

The adapter has **20 seconds total** for resolution. Before returning a link, it tries the next entry only on connection refusal, dial timeout, or HTTP 503 other than `credentials_required`. A missing or invalid token, rejected certificate, redirect, response timeout, bad response or other HTTP error stops the request. A TLS handshake timeout is not a dial timeout.

There is no handover after playback starts, fallback to a raw CDN link or automatic invocation of the original resolver. The resulting URL must use `/stream/` and must not expose the token. It may use the server’s separately configured public origin. On failure check [the token, address and player]({{< relref "/docs/help/troubleshooting" >}}).

## What the game can pass

`--version` alone prints the adapter version. Resolution requires `-g` or `--get-url` and **one** HTTP(S) URL with a host, no embedded credentials, whitespace or backslashes. `--` ends options. `-f` or `--format` accepts one format expression: `[protocol^=http]` selects Unity, otherwise the adapter requests AVPro. This is not a general yt-dlp format selector.

`--exp-allow` accepts a single comma-separated list; domains match themselves and subdomains, IPs match exactly. `--no-check-certificate`, `--no-cache-dir` and `--rm-cache-dir` are accepted for compatibility only. They neither disable TLS verification nor clear caches. Other unsupported invocations fail rather than running arbitrary yt-dlp options.
