---
title: Playback and cache
description: Tune storage, quality, transfer rates and live buffering for your disk, connection and CPU.
weight: 30
---

Start with a [working server]({{< relref "/docs/start/server" >}}) and a short video you can play legally. Run `vrcvh status` on the private connection. Note `mode`, `cache_bytes`, `cache_limit`, `temporary_bytes` and `bandwidth`. Also check **actual free space** on both the cache and temporary volumes: use `df -h ./cache ./temp` in Bash or `Get-PSDrive -PSProvider FileSystem` in PowerShell for the default layout.

## Apply one change at a time

Save a private copy of the server’s `config.toml`. Merge each example into the existing tables; don’t declare a table twice. Paths in the configuration are relative to that file. These are server settings, not the adapter’s `vrcvh.toml`.

1. Let viewers know that a restart invalidates playback links. Stop a foreground server with Ctrl+C. For a service, use its [deployment instructions]({{< relref "/docs/deploy" >}}) rather than starting a second instance.
2. In the server directory, with the server environment and token, run `vrcvh doctor` while the port is free. Resolve any `FAIL`, then run `vrcvh serve` or start the service.
3. In a second authenticated terminal, check `vrcvh status` and request the original video again. Compare the first frame, seeking and resource use. If results worsen, restore the previous TOML and repeat the restart. This won’t restore evicted files.

## Choose what to keep

For one-off viewing, use a temporary cache:

```toml
[cache]
mode = "temporary"

[temporary]
max_size = "4GiB"
```

Temporary playback still needs working space. The server cleans up temporary transfers after idle sessions and on startup. It won’t accept new `add`, `import` or `pin` requests in this mode. This isn’t a command to erase an existing library or [disable history]({{< relref "/docs/guides/privacy" >}}).

For repeat viewing, replace the previous cache settings with a persistent budget. For example, on a volume with room for a 40 GiB cache **and** a 10 GiB reserve:

```toml
[cache]
mode = "persistent"
policy = "auto"
max_size = "40GiB"
min_free_space = "10GiB"
auto_max_duration = "15m"
auto_max_size = "750MiB"
complete_percent = 85

[temporary]
max_size = "4GiB"
```

- `auto` can finish a public recording in the background when **both** known duration and size fit the thresholds. A persistent public transfer can also qualify at 85% downloaded (not 85% watched). `partial` drops the short-video shortcut but retains that percentage trigger. `always` requests completion for eligible public recordings.
- `manual` leaves saving to explicit requests such as `add`. `never` prevents saving the affected source even with `add`. Private links and server cookie profiles don’t trigger automatic saving. Live playback is temporary.
- A reusable copy must still match access and format requirements. Use `vrcvh ls --variants` and `vrcvh ls --partial --variants` to distinguish ready files from downloaded ranges. Don’t count a partial copy as an offline backup.

Leave additional room for working files if both directories share a disk. Lowering the cache limit can cause eviction. If a reservation fails, normal playback may switch to temporary storage; a requested download can fail instead. Check `vrcvh prune --dry-run` and review [pins and cleanup]({{< relref "/docs/guides/library" >}}) before deleting anything.

## Match quality to the player

Compare the same permitted source with both player profiles. Replace the example URL before running the commands.

```sh
vrcvh inspect 'https://media.example.org/clip.mp4' --resolve --player avpro
vrcvh inspect 'https://media.example.org/clip.mp4' --resolve --player unity
```

Compare `quality` and `reason`. With the built-in profiles, `low` targets 720p (up to 30 fps, 5 Mbps), `default` targets 1080p (up to 1440p, 60 fps, 20 Mbps), and `high` targets 2160p (up to 60 fps, 50 Mbps). These are selection constraints, not promises of resolution. A compatible source that avoids encoding can win over a closer height.

For a slower connection, try `vrcvh resolve 'https://media.example.org/clip.mp4' --player avpro --quality low`. Don’t share the returned URL. To use `low` when the client doesn’t request a profile:

```toml
[quality]
default = "low"
```

A [matching rule]({{< relref "/docs/reference/policies" >}}) takes precedence over the request, then the server default applies if neither specifies quality. An adapter installed with `--backend` explicitly requests `default`. To change that request, set `client.quality` in a separate [adapter configuration]({{< relref "/docs/reference/wrapper" >}}) and [reinstall]({{< relref "/docs/guides/adapter" >}}) rather than editing the installed copy.

## Leave bandwidth for playback

```toml
[bandwidth]
download = "30Mbps"
background = "1MiB/s"
upload = "20Mbps"
stream = "8Mbps"
```

`download` caps incoming media traffic; background downloads also share `background`. `upload` limits outgoing traffic in aggregate and `stream` limits each stream. `1MiB/s` means 1,048,576 **bytes** per second, about 8.39 megabits per second. Use `unlimited` to remove a rate cap.

The format selector normally leaves 20% headroom under each outgoing cap. Here the tighter 8 Mbps limit gives a selection budget of 6.4 Mbps before any stricter profile or rule. Very low caps can eliminate every compatible format. If playback stalls, try `vrcvh queue pause`, compare `vrcvh status` during playback, then `vrcvh queue resume`. Lower the background rate if pausing helps.

## Limit CPU and buffer live streams

```toml
[transcode]
mode = "auto"
threads = 2
concurrent = 1
queue_timeout = "10s"

[live]
storage = "disk"
buffer_duration = "2m"
max_buffer_size = "256MiB"
allow_timeshift = true

[playback]
live_idle = "30s"
```

`auto` permits conversion when needed. This example limits simultaneous encoding work to one slot and sets FFmpeg’s thread count to two; it isn’t a system-wide CPU limit. `never` forbids re-encoding but can still allow repackaging compatible tracks. If you see `no_compatible_format`, restore `auto` and review rate and profile limits. `always` forces encoding and needs more CPU.

For live playback use **AVPro** in VRChat, not Unity. The `web` profile also supports live playback. For supported segmented streams, this example uses disk for a rolling window, bounded by time and size. Seeking back depends on available segments and player support; two minutes aren’t guaranteed. `live_idle` controls how long a started live session can sit idle between reads, not how much video is retained. Open a fresh link after expiry and check `vrcvh sessions`. See [all settings]({{< relref "/docs/reference/settings" >}}) for other limits.
