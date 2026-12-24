---
title: Rules and profiles
description: Match source URLs and metadata, rewrite links, select proxies and quality, and limit downloads by host or route.
weight: 40
---

These tables belong in the server’s [config.toml]({{< relref "/docs/reference/config" >}}). You can combine the examples below with a fresh file from `vrcvh init`. Merge existing sections rather than defining them twice. Replace example hosts and proxy addresses before connecting. For built-in profiles and global defaults see [Server settings]({{< relref "/docs/reference/settings" >}}).

Before restarting, run `vrcvh doctor` with the server’s account and environment. The policy checks reject unknown fields, invalid rules and profiles, missing proxy, cookie or quality references in defaults and rules, and invalid proxy secret files **before the server opens storage**. They do not prove a proxy works, a local video exists or a source offers a playable format. Restart to apply changes.

## Rule order

`rules` is an array of tables, empty by default. Each `[[rules]]` starts another rule. Here both old addresses lead to the limits for the new host. The last rule blocks a separate domain and its subdomains.

```toml
[[rules]]
name = "move-trailer"
match.exact_url = "https://old.example/trailer.mp4"
action = "rewrite"
rewrite_url = "https://media.example/new.mp4"
priority = 10

[[rules]]
name = "move-site"
match.host = "legacy.example"
action = "rewrite"
rewrite_host = "media.example"

[[rules]]
name = "limit-site"
match.domains = ["media.example"]
quality = "default"
max_height = 720
max_bitrate = 5000000
policy = "auto"
auto_duration = 600
auto_size = 268435456

[[rules]]
name = "long-videos"
priority = 20
mode = "temporary"
[rules.match]
host = "media.example"
vod = true
duration_gt = 600

[[rules]]
name = "block-site"
match.domains = ["blocked.example"]
action = "deny"
```

1. VRCVH normalizes the URL and checks **all** static matches in ascending `priority`, breaking ties in file order. Later nonempty strings and nonzero limits replace earlier ones, field by field. Limits do not automatically take the smallest value. An explicit `deny` cannot be undone (403 `denied`). If no action was set, `access.default_action` applies (`allow` by default). A default denial needs a static exception; metadata cannot rescue it.
2. If the resulting action is `rewrite`, evaluation starts over on the new URL. Only the list of matched names survives. A repeated URL or a sixth rewrite gives 422 `rewrite_loop`. Set credentials and limits on the **destination**. Host replacement preserves the path, query, fragment and remaining port; only redirect to hosts you trust with that data.
3. The server selects the route and cookies, then looks for usable cached media before fetching from the source. When metadata is available it replays static and metadata matches in the same order, retaining static matches. A newly discovered ID cannot change routing, cookies, rewrites or local substitution. A metadata-only restriction may therefore stop playback **after** a network request.

### Rule fields

Names are case-sensitive. Rule and proxy identifiers use `^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`. Quality names, rate keys and names used as global defaults must start with an ASCII letter or digit instead. Quote dotted TOML keys. Below, “inherit” means leave the earlier value in place, otherwise use the indicated fallback.

| Key | Type and default | Meaning |
|---|---|---|
| `rules.name` | String, required | Unique rule identifier, shown in matches. |
| `rules.priority` | Signed integer, `0` | Smaller numbers run first; negatives allowed. |
| `rules.match` | Table, empty | All supplied conditions must match. Omit to match everything. |
| `rules.action` | String, inherit | `allow` permits normal resolution; `deny` blocks it; `cache_only` requires a usable cached variant; `serve_local` selects a library item; `rewrite` changes the URL. |
| `rules.rewrite_url` | String, unset | Fixed replacement for the entire URL, no capture substitution. |
| `rules.rewrite_host` | String, unset | Replace only the hostname or IP, without scheme or port. Exactly one replacement is required for `rewrite` and forbidden otherwise. |
| `rules.local_id` | String, unset | Library identifier, not a path. Required only for `serve_local`; forbidden otherwise. Neither local action fetches a missing copy. |
| `rules.proxy` | String, inherit `proxy.default` (`direct`) | Proxy identifier, `direct` or `system`. |
| `rules.cookies` | String, inherit `cookies.default` (`none`) | A `profiles.<name>` identifier or `none`. Cookies apply only to the matching service. Any permitted player can trigger their use. |
| `rules.quality` | String, inherit | Force an existing quality name ahead of the request and `quality.default`. |
| `rules.mode` | String, inherit `cache.mode` (`persistent`) | `temporary` or `persistent`. Global `temporary` always wins. |
| `rules.policy` | String, inherit `cache.policy` (`auto`) | `always` aims to finish eligible downloads; `partial` relies on the completion percentage; `auto` also checks size and duration; `manual` requires explicit saving; `never` disables persistence. |
| `rules.max_height` | Integer ≥ 0, `0` | Filter formats above this height in pixels. |
| `rules.max_bitrate` | Integer ≥ 0, `0` | Filter individual formats above this many **bits/s**, not a transfer speed or a rate string. |
| `rules.auto_duration` | Integer ≥ 0, `0` | Inclusive `auto` threshold in seconds instead of `cache.auto_max_duration` (20 minutes). |
| `rules.auto_size` | Integer ≥ 0, `0` | Inclusive `auto` threshold in bytes instead of `cache.auto_max_size` (1 GiB). |

Zero leaves a limit unchanged. Automatic completion applies to eligible persistent public non-live transfers. For the `auto` shortcut both measurements must be known, positive and within bounds. Reaching `cache.complete_percent` can still trigger completion independently.

### URL and request conditions

Strings default to empty (no condition); comparisons are exact unless noted. URLs must be HTTP(S), at most 16,384 bytes, without credentials, whitespace, control characters or backslashes. Hostnames are lowercased, converted to ASCII and stripped of a trailing dot. Default ports disappear; an empty path becomes `/`. Query order matters.

| Key | Type | Match |
|---|---|---|
| `rules.match.exact_url` | String | Entire normalized public URL. |
| `rules.match.host` | String | Exact hostname or IP without port. |
| `rules.match.domains` | Array of strings, absent | If present, nonempty. Any listed host or its subdomains. |
| `rules.match.glob` | String, ≤ 4096 bytes | Whole normalized URL; `*` matches any sequence, `?` one character, including across path separators. |
| `rules.match.regex` | String, ≤ 4096 bytes | Go regular expression, substring unless anchored. Use TOML literal strings to preserve backslashes. |
| `rules.match.client` | String | `cli` for inspection and queue jobs; resolve uses `wrapper` even from the CLI, except `web` for the web player. Not an authenticated identity. |
| `rules.match.player` | String | `avpro`, `unity` or `web`. Some library checks have no client or player. |
| `rules.match.extractor` | String | Extractor name, case-insensitive. |
| `rules.match.video_id` | String | Exact source video ID. Recognized YouTube aliases supply both ID and extractor offline; other matches may require extraction. |

`exact_url` and `rewrite_url` reject potentially secret links: opaque path runs of 24 or more letters, digits, underscores or hyphens, path characters `=;?&#%`, repeated or unknown query parameters and arbitrary fragments. Use plain public URLs. Exceptions include recognized YouTube `v` IDs, timestamps in `t`, `start` or `end`, and `#t=` timestamps. Never put secrets in patterns.

### Metadata conditions

All are optional and absent by default. A rule using **any** of these cannot set `proxy`, `cookies`, `rewrite` or `serve_local`. Lower bounds must be ≥ 0, upper bounds > 0 and lower < upper. Comparisons are strict; zero or unknown measurements fail either bound.

| Key | Type | Match |
|---|---|---|
| `rules.match.channel_id` | String | Exact channel ID. |
| `rules.match.uploader` | String | Exact uploader name. |
| `rules.match.protocol` | String | Exact reported format protocol. |
| `rules.match.duration_gt`, `rules.match.duration_lt` | Number | Longer or shorter than this many seconds. |
| `rules.match.size_gt`, `rules.match.size_lt` | Integer | Larger or smaller than this many bytes. |
| `rules.match.height_gt`, `rules.match.height_lt` | Integer | Taller or shorter than this many pixels. |
| `rules.match.live` | Boolean | Live status. |
| `rules.match.vod` | Boolean | Opposite of `live`; if both are set, values must differ. |
| `rules.match.short` | Boolean | Whether the resolved source URL contains `/shorts/`, not a duration test. |

Fresh extraction takes height, size and protocol from the **last tallest format**, not necessarily the selected one. Cache checks use the stored variant; protocol is empty and live and short flags are false there.

## Outbound proxies

`proxies` defaults to an empty table. The built-in names `direct` and `system` cannot be redefined. This example routes only the exact host through two alternatives, without adding a direct fallback.

```toml
[proxies.office]
type = "https"
address = "proxy.example.org:443"
# secret_file = "secrets/office"

[proxies.backup]
type = "socks5"
address = "backup.example.org:1080"

[proxies.group]
type = "failover"
members = ["office", "backup"]

[[rules]]
name = "route-site"
match.host = "media.example"
proxy = "group"
cookies = "none"
```

| Key | Type and default | Meaning |
|---|---|---|
| `proxies.<name>.type` | String, required | `direct` bypasses proxies; `system` reads the service’s `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` environment; `http`, `https`, `socks5`, `socks5h` use explicit endpoints; `failover` groups routes. |
| `proxies.<name>.address` | String, unset | Required only for explicit endpoints: `host:port` or `[IPv6]:port`, port 1–65535. No URL scheme, path or credentials. |
| `proxies.<name>.interface` | String, unset | Local network interface name to select a source address. Not for groups. An unavailable interface or address family can prevent connection. |
| `proxies.<name>.secret_file` | String, absent | Nonempty private credentials path relative to the TOML file or absolute. Only for explicit endpoints. |
| `proxies.<name>.trusted_remote_dns` | Boolean, `false` | Must be `true` for `socks5h`; also permitted for `system` to enable that scheme. Otherwise keep false. |
| `proxies.<name>.members` | Array of strings, empty | Nonempty ordered route names for `failover` only. Nested groups expand in order; duplicates run once. Missing members and cycles are invalid. |

With `socks5` the server resolves destinations locally and checks public addresses. With `socks5h` you trust the proxy to resolve names safely. An `allow` rule does not bypass destination checks. `system` can connect directly when no proxy applies.

The server can try another member when setting up a route or after an upstream extraction failure. API errors below 500, policy rejection and extraction failures with a selected cookie profile do not trigger a retry on another route. A running media transfer does not switch proxies mid-request.

### Proxy credentials

Use a regular file, not a symlink: one `user:password` line, at most 4096 bytes excluding one optional LF or CRLF. The username cannot be empty. The first colon separates fields; further colons and spaces are preserved. No embedded CR, LF or NUL. Keep passwords out of TOML and use a protected connection to the proxy.

On Unix use mode `0400` or `0600`. On Windows the server account must own the file and its nonempty access list must contain only allow entries for that account. Every configured secret file is checked, even on unused routes. See [Privacy]({{< relref "/docs/guides/privacy" >}}).

## Custom quality profiles

Defining `quality.profiles` **replaces the whole built-in set**. Supply at least one profile, including `quality.default` and every name used by rules or clients. This example retains the name `default` requested by the [adapter]({{< relref "/docs/reference/wrapper" >}}) but removes `low` and `high`. An unknown requested name is invalid even if a rule forces another profile.

```toml
[quality]
default = "default"

[quality.profiles.default]
min_height = 240
target_height = 720
max_height = 1080
max_fps = 60
max_bitrate = "8Mbps"
video_codecs = ["h264", "vp9"]
audio_codecs = ["aac", "vorbis"]
hdr = false
cached_higher = "transcode"
cached_lower = "accept"
prefer_no_transcode = true
```

| Key | Type and default | Meaning |
|---|---|---|
| `quality.profiles.<name>.min_height` | Integer, required | Minimum known height, pixels, ≥ 1. |
| `quality.profiles.<name>.target_height` | Integer, required | Preferred height in pixels, between minimum and maximum inclusive. |
| `quality.profiles.<name>.max_height` | Integer, required | Maximum known height in pixels, ≤ 65535. |
| `quality.profiles.<name>.max_fps` | Number, required | Frames per second, > 0 and ≤ 1000. |
| `quality.profiles.<name>.max_bitrate` | Rate string, required | Combined track budget, including separate audio. Converted bits/s must fit a signed 64-bit integer. |
| `quality.profiles.<name>.video_codecs` | String array, required | Nonempty unique subset of `h264`, `vp8`, `vp9`, `av1`, `hevc`. |
| `quality.profiles.<name>.audio_codecs` | String array, required | Nonempty unique subset of `aac`, `opus`, `vorbis`, `mp3`, `ac3`, `eac3`. |
| `quality.profiles.<name>.hdr` | Boolean, `false` | Allow HDR candidates, not a requirement or conversion request. |
| `quality.profiles.<name>.cached_higher` | String, required | Above target: `accept`, `transcode` toward target, or `download` to skip that copy. |
| `quality.profiles.<name>.cached_lower` | String, required | Below target: `accept` or `upgrade` allows the copy as a fallback for game playback. `download` skips it during online selection. |
| `quality.profiles.<name>.prefer_no_transcode` | Boolean, `false` | Rank encoding cost ahead of distance from target instead of after it. |

The lowest positive ceiling from the selected profile, `rules.max_height` and any enabled [player hint]({{< relref "/docs/reference/wrapper" >}}) also caps the target. It never lowers `min_height`. The selector counts video and audio together and reserves 20% of each applicable `bandwidth.upload` and `bandwidth.stream` limit for overhead. Download limits do not set quality. Codec lists are not preference orders. Conversion requires permission to encode H.264 or AAC for the affected track.

For **Unity**, within the profile and cache rules, prefer compatible HD: a ready copy, MP4 with sound and a front index, or fully indexed MP4. For example, verified 720p can beat on-demand fragmented 1080p, but that 1080p beats 360p. The server checks an actual 206 response and sample tables; a `.mp4` extension is not enough. It checks at most two track pairs and two combined candidates before issuing a link. This does not guarantee seeking on a particular decoder.

For **AVPro**, at equal quality prefer a file with sound, then native HLS, then separate H.264 and AAC. With suitable indexes AVPro gets local HLS without padding. The server does not switch the world's player or send HLS to Unity. `transcode.mode = "always"` still requires processing. No fit gives `no_compatible_format`.

Of the 18 seconds available for startup, 15 are for primary preparation, including up to 9 for indexing across attempts. The final 3 seconds are for fallback. If a ready local copy is held, the last second is reserved for returning it. On repeat playback the server may reuse extraction results in memory for up to 10 seconds for the same URL, access and network route. Rules are checked again and playback links are independent.

For transient read failures the server can retry the source request up to twice within the remaining time. If a changed file or corrupt fragment breaks an issued link, reopen the original URL: switching formats under an existing link is unsafe.

A ready target or accepted higher copy starts immediately. For an online video with alternatives, both `accept` and `upgrade` keep a lower copy available while the server tries to start a better one. It won't download an equal copy or queue a second download just to improve quality. Direct files, imports, `serve_local` and `cache_only` do not trigger this search. If the source is offline, even `download` copies can be reconsidered, never bypassing access or playback limits. Explicit jobs and the web player retain their separate policies.

## Rate maps

```toml
[bandwidth.sources]
"media.example" = "12Mbps"

[bandwidth.proxies]
office = "2MiB/s"
backup = "10Mbps"
```

| Key | Type and default | Meaning |
|---|---|---|
| `bandwidth.sources.<name>` | Rate string, no limit | Shared downloads for the exact normalized source hostname after rewrites, not an extractor, URL, subdomain pattern or final CDN host. |
| `bandwidth.proxies.<name>` | Rate string, no limit | Shared downloads for the actual selected route name, not the failover group. |

Both tables default to empty. Rate strings here and in quality profiles accept `unlimited` or a positive decimal immediately followed by `Kbps`, `Mbps`, `Gbps` (decimal bits/s) or `KiB/s`, `MiB/s`, `GiB/s` (binary bytes/s). Rates must represent at least one byte/s and fit signed 64-bit bytes/s; fractional bytes are truncated. `1Mbps` is 125,000 bytes/s, not `1MiB/s`.

Keys match literally. A valid but unused name has no effect; the server does not check rate keys against configured routes. Metered media downloads share all applicable limits simultaneously: global download, background if applicable, source and route. `bandwidth.burst` permits brief peaks. These maps do not limit delivery to players.

## Check a decision

With the examples above, run `vrcvh inspect https://legacy.example/new.mp4` against the restarted server. Expect `move-site`, `limit-site` and `route-site` in the static matches. No DNS or download is needed. To check metadata and format selection, use [inspect --resolve]({{< relref "/docs/reference/cli" >}}) on a real permitted source. It contacts the source rather than testing cached playback; local-only actions can return `cache_miss` there.
