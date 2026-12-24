---
title: Server settings
description: TOML defaults, units and limits for source access, quality, caching, bandwidth, downloads, playback, live streams, thumbnails and history.
weight: 30
---

These are optional **server** settings in `config.toml`. Omitted keys use the defaults below. Unknown keys and wrong TOML types are errors. Restart the server to apply changes. See [Configuration]({{< relref "/docs/reference/config" >}}) for file locations, directories, tools and cookie profiles, and [Policies]({{< relref "/docs/reference/policies" >}}) for nested tables and rule precedence.

## Types and units

Use dotted keys at the top of the file, or put the short key under its section: `cache.max_size = "40GiB"` is equivalent to `max_size = "40GiB"` under `[cache]`. Do not define both.

- **String** values, including names, durations, sizes and rates, need quotes. Spell choices and units exactly as shown. **Boolean** values are `true` or `false`; **integers** have no quotes or unit suffix. Ranges include both ends.
- **Name**: 1–128 ASCII characters. Start with a letter or digit; subsequent characters may also be `_`, `.` or `-`. Quote a table key containing a literal dot.
- **Duration**: a positive string such as `"250ms"`, `"1.5s"` or `"1h30m"`. Combine `ns`, `us` (also `µs` or `μs`), `ms`, `s`, `m`, `h`; alternatively use whole 24-hour days alone, e.g. `"7d"`. The result must fit in a signed 64-bit count of nanoseconds.
- **Size**: a positive number followed immediately by `B`, `KiB`, `MiB`, `GiB` or `TiB` (powers of 1024). Only the free-space reserve accepts zero.
- **Rate**: `"unlimited"` or a positive number with `Kbps`, `Mbps`, `Gbps` (decimal **bits** per second) or `KiB/s`, `MiB/s`, `GiB/s` (binary **bytes** per second). `"8Mbps"` is 1,000,000 B/s, not `"1MiB/s"`.
- Sizes and rates accept decimal fractions, e.g. `"1.5GiB"`. Use no sign, spaces or exponent. Converted values must be at least one byte or byte/s and fit in a signed 64-bit integer; fractions of a byte are discarded.

## Access, proxies and cookies

| Key | Type · default | Values and effect |
|---|---|---|
| `access.default_action` | string · `"allow"` | `"allow"` or `"deny"` when rules leave the source action unspecified. Does not replace API authentication. |
| `rules` | array of tables · `[]` | Ordered `[[rules]]` entries match requests and can change access, routing, quality or caching. |
| `proxies` | table · `{}` | Named outbound routes under `[proxies.<name>]`. Built-in routes do not need entries. |
| `proxy.default` | name · `"direct"` | No proxy (`"direct"`), system proxy (`"system"`) or a configured proxy name, unless overridden by a rule. |
| `cookies.default` | name · `"none"` | No cookies or a configured `profiles.<name>` cookie profile, unless overridden by a rule. Its host restrictions still apply. |

## Quality

| Key | Type · default | Values and effect |
|---|---|---|
| `quality.default` | name · `"default"` | Existing profile used when neither a rule nor the request selects one. A rule takes priority over a request. |
| `quality.profiles` | table · three profiles below | An explicit table **replaces** all built-ins. Include the profile named by `quality.default` and any profiles referenced by rules. |

### Built-in profiles

Heights are pixels, `max_fps` is frames per second and `max_bitrate` is a rate. These are selection constraints and targets, not guaranteed output resolutions.

| Profile | `min_height` | `target_height` | `max_height` | `max_fps` | `max_bitrate` |
|---|---:|---:|---:|---:|---|
| `quality.profiles.default` | 360 | 1080 | 1440 | 60 | `"20Mbps"` |
| `quality.profiles.low` | 240 | 720 | 720 | 30 | `"5Mbps"` |
| `quality.profiles.high` | 480 | 2160 | 2160 | 60 | `"50Mbps"` |

For Unity and AVPro, `default` aims at 1080p, not a guaranteed resolution. A compatible MP4 with sound plays directly. For separate H.264 and AAC tracks with fragment indexes, VRCVH checks the start and prepares later sections on request without re-encoding. Unity gets a seekable MP4 and AVPro gets local HLS. VRCVH does not switch the world's player or upscale the picture.

If the better option fails its checks or takes too long, the server can choose a lower compatible format within the profile, for example 360p. It does this **before** issuing the playback URL. The same ticket keeps the same representation even if a completed file becomes available. See [quality and cache policy]({{< relref "/docs/reference/policies" >}}).

All three share these fields:

```toml
video_codecs = ["h264", "vp9", "av1"]
audio_codecs = ["aac", "opus", "vorbis"]
hdr = false
cached_higher = "accept"
cached_lower = "upgrade"
prefer_no_transcode = true
```

For a complete custom profile and the meaning of each field, see [Policies]({{< relref "/docs/reference/policies" >}}).

## Persistent and temporary storage

| Key | Type · default | Values and effect |
|---|---|---|
| `cache.mode` | string · `"persistent"` | `"persistent"` allows library writes. Global `"temporary"` overrides rules, blocks new downloads via `add`, imports and pinning, and stops queue scheduling. It does not erase existing media or disable history. |
| `cache.policy` | string · `"auto"` | `"auto"`, `"always"`, `"partial"`, `"manual"` or `"never"`; controls saving and completion as described below. Rules can override it. |
| `cache.max_size` | size · `"100GiB"` | Budget for managed library bytes and pending reservations, excluding external references. Not a limit on the entire data directory. |
| `cache.min_free_space` | size · `"10GiB"` | Free space to leave on the cache filesystem during reservation. `"0"` or `"0B"` disables the reserve. |
| `cache.auto_max_duration` | duration · `"20m"` | Maximum known video length for automatic completion by size and duration. |
| `cache.auto_max_size` | size · `"1GiB"` | Maximum known total bytes for the same test. Both limits must pass. |
| `cache.complete_percent` | integer · `85` | 1–100% of known total bytes downloaded, not elapsed viewing time. Triggers completion even for `"partial"`. |
| `cache.partial_grace` | duration · `"30s"` | Session idle allowance after a request for an incomplete persistent file. Not the file's retention time. |
| `cache.lru_target_percent` | integer · `85` | 1–100% of `cache.max_size` to aim for when a reservation exceeds the limit or cleanup starts at or above it. |
| `cache.partial_ttl` | duration · `"48h"` | Expiry since last access for incomplete variants. |
| `cache.primary_ttl` | duration · `"90d"` | Expiry since last access for primary variants, including downloads marked primary by matching the default quality. |
| `cache.secondary_ttl` | duration · `"7d"` | Expiry since last access for other complete variants. |
| `cache.segment_ttl` | duration · `"1h"` | At most `"1h"`. Idle lifetime of unused, locally generated video-on-demand segments, not the live window. |
| `cache.max_variants` | integer · `3` | 1–100 stored variants per video within the same access scope. At the limit the library refuses a new variant rather than replacing one. |
| `temporary.max_size` | size · `"10GiB"` | Shared budget for temporary transfer reservations, including temporary playback in persistent mode. Excess reservations fail with `507 storage_full`. |

### When downloads finish

For eligible persistent **public** video on demand, `"always"` requests background completion immediately. `"auto"` does so if both duration and size are known and within their limits, **or** the downloaded percentage reaches the threshold. `"partial"` uses only the percentage test. A rule can change the two automatic limits.

`"manual"` allows explicit saves but does not persist ordinary playback. `"never"` prevents new persistent downloads even on explicit request. Cookie-scoped media requires an explicit save for persistence; live playback is not an automatic download. Temporary playback can still use disk. These settings do not clear previously saved copies.

### When files expire

Hourly maintenance and `vrcvh prune` remove eligible expired items. Under space pressure the server considers expired variants first, then the least recently used, even before expiry. It skips pinned, external and active items. A lifetime is not a guaranteed minimum or an exact deletion deadline. Preview cleanup with `vrcvh prune --dry-run`.

## Bandwidth and downloads

| Key | Type · default | Values and effect |
|---|---|---|
| `bandwidth.download` | rate · `"unlimited"` | Shared inbound media rate from upstream sources. |
| `bandwidth.background` | rate · `"unlimited"` | Additional shared limit for background downloads. |
| `bandwidth.sources` | table of rates · `{}` | Additional inbound limit per source hostname, e.g. `{ "video.example.org" = "8Mbps" }`. |
| `bandwidth.proxies` | table of rates · `{}` | Additional inbound limit per outbound proxy name. |
| `bandwidth.upload` | rate · `"unlimited"` | Shared outbound media rate, including served thumbnails. |
| `bandwidth.stream` | rate · `"unlimited"` | Outbound rate per playback session; library media responses use the video ID instead. |
| `bandwidth.burst` | duration · `"3s"` | Each finite rate can accumulate this much time's worth of bytes for a short burst, at least one byte. |
| `bandwidth.max_streams` | integer · `0` | 0–1,000,000 open playback sessions, not HTTP connections. `0` removes the cap. A new ticket at capacity fails with `429 stream_limit`. |
| `download.concurrent` | integer · `4` | 1–1024 distinct active media transfers with upstream connections; also limits concurrent queue jobs. |
| `download.connections_per_video` | integer · `4` | 1–1024 simultaneous upstream connections per transfer. Does not force parallel requests. |

All applicable limits apply together. `"unlimited"` removes only that particular limit. Format selection also leaves 20% headroom under each finite upload and stream rate, even for cached media. Download limits do not reduce the bitrate of a cache hit. See [Policies]({{< relref "/docs/reference/policies" >}}) for named rate tables.

## Transcoding and playback

| Key | Type · default | Values and effect |
|---|---|---|
| `transcode.mode` | string · `"auto"` | `"auto"` permits conversion when needed. `"never"` rejects formats requiring re-encoding but still allows remuxing. `"always"` requires re-encoding; some sources, including live streams, may no longer work. |
| `transcode.threads` | integer · `4` | 1–1024 threads for media tool operations such as decoding, filtering and encoding. Not a server-wide CPU limit. |
| `transcode.concurrent` | integer · `2` | 1–1024 simultaneous media processing slots. When busy, selection may be restricted to formats that need no transcoding. |
| `transcode.queue_timeout` | duration · `"10s"` | Maximum wait for a processing slot, not a conversion deadline. Timeout returns `503 transcode_busy`. |
| `playback.unity_lazy_mp4` | boolean · `true` | Prepare Unity MP4 on demand when the two global track indexes list more than 32 fragments in total. Fixed byte ranges add local traffic but padding is not downloaded from the source. If seeking or sound fails under Proton, set `false` and restart the server to restore full indexing for Unity. Does not affect AVPro. |
| `playback.segment_duration` | duration · `"2s"` | Target length of video-on-demand segments generated by FFmpeg. Requires at least `"250ms"` and at most 100,000 segments per video. Indexed playback uses the source's segment lengths. |
| `playback.start_buffer` | duration · `"3s"` | **Validated only.** Does not set a startup delay or the player's initial buffer. |
| `playback.ahead` | duration · `"20s"` | FFmpeg rounds up to whole segments, with a minimum of two. For `lazy_hls`, after serving a media segment and about 150 ms without jumps, the server may prepare the next segment in memory, up to three during sequential playback. Only whole segments within the window, at most 30 s and 8 MiB per pass. HEAD and playlist requests do not start prefetching. Prefetching does not save the movie to the library. |
| `playback.vod_idle` | duration · `"120s"` | Idle timeout for started temporary video-on-demand sessions. Persistent sessions use six hours unless `cache.partial_grace` applies. |
| `playback.live_idle` | duration · `"30s"` | Idle timeout for started live sessions. |

A newly issued ticket initially lasts two minutes. After playback starts, stream requests refresh the idle timeout. Non-live sessions cannot extend beyond the later of six hours or the video's duration plus one hour from issue.

## Live streams

These limits apply to the server's sliding window for live segments. Use a compatible AVPro or web player, not Unity.

| Key | Type · default | Values and effect |
|---|---|---|
| `live.buffer_duration` | duration · `"5m"` | Target maximum duration per track. Oldest whole segments leave first; the newest segment can outlast the target. |
| `live.max_buffer_size` | size · `"512MiB"` | Shared byte limit across tracks of one live stream. Can shorten the window; a segment that cannot fit may fail. |
| `live.storage` | string · `"auto"` | `"memory"` keeps live segments in RAM; `"disk"` uses files. `"auto"` uses files and may keep recent data in RAM, dropping idle memory copies about 20 seconds behind the live edge. |
| `live.allow_timeshift` | boolean · `true` | `true` allows seeking within the available window if the player supports it. `false` keeps at most the latest three segments per track. |

## Thumbnails and history

| Key | Type · default | Values and effect |
|---|---|---|
| `thumbnails.mode` | string · `"auto"` | `"auto"` reuses a saved preview, otherwise tries the source image then a frame from ready media. `"original"` only uses the source image, `"generate"` only a frame, `"disabled"` returns 404. |
| `history.enabled` | boolean · `true` | Record successful playback resolutions, including temporary ones. `false` stops new entries, not the resolve counter or access to existing history. |
| `history.retention` | duration · `"90d"` | Older entries are hidden from queries and removed at startup and during hourly maintenance. |
| `history.record_ip` | boolean · `false` | Include the immediate peer's IP in new entries. Behind a reverse proxy this can be the proxy address. Turning it off does not redact old entries. |

Previews are served as WebP, even in `"original"` mode. Temporary mode can reuse existing previews but creates none. History is shared and records a source label and time, not proof that someone watched the video. A playable library ID may be absent. See [Privacy]({{< relref "/docs/guides/privacy" >}}) before enabling IP recording.
