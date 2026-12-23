---
title: Library and queue
description: Preview a download, manage playlists, find and protect variants, transfer files and reclaim space.
weight: 20
---

Use the [private server connection]({{< relref "/docs/start/server" >}}) with `VRCVH_TOKEN` set. The public playback address isn’t a management endpoint. These examples work in Bash and PowerShell with `vrcvh` on `PATH`. Replace the example URLs with public links you have permission to use, and `VIDEO_ID`, `JOB_ID` and `CURSOR` with values from your results.

## Check a source before saving

```sh
vrcvh status
vrcvh inspect 'https://media.example.org/clip.mp4'
vrcvh inspect 'https://media.example.org/clip.mp4' --resolve --player avpro
```

Plain `inspect` sends the link to your server, which explains the rules without contacting the source. Check `action`, `cookies` and `proxy` first. `--resolve` also contacts the source and reports formats, live status and the quality decision. It doesn’t issue a playback link. For an actual session use:

```sh
vrcvh resolve 'https://media.example.org/clip.mp4' --player avpro --quality low
```

Keep the returned URL private: it grants playback. A session can create history and cache entries. It doesn’t guarantee a complete download or prove the world can play it.

## Queue a complete copy

Use [persistent storage]({{< relref "/docs/guides/playback" >}}) and a source that permits saving. Live streams aren’t downloadable this way. Preview first, then submit:

```sh
vrcvh add 'https://media.example.org/clip.mp4' --quality low --pin --dry-run
vrcvh add 'https://media.example.org/clip.mp4' --quality low --pin
vrcvh queue
```

`eligible` means the request passed preliminary checks, not that extraction or disk allocation will succeed. `ready` identifies an existing copy. Without `--dry-run`, `--pin` protects that copy or the completed download from eviction. For new work, follow the **job ID** in `queue`; use the **video ID** from `ls --variants` for library commands.

### Lists and playlists

Create a UTF-8 `links.txt` with one URL per line. Blank lines and lines starting with `#` after trimming are ignored. Use `--file -` for standard input. For a playlist the server must contact the source even for a preview.

```sh
vrcvh add --file links.txt --dry-run
vrcvh add 'https://media.example.org/playlist' --playlist --items 1-5 --dry-run
```

Repeat the chosen command without `--dry-run` to queue it. `--items` requires `--playlist`; the default interval is `1-50`. Read every result: a playlist may contain `duplicate` or `failed` entries even if the command succeeds. A failed request in a file batch produces a nonzero exit status without rolling back earlier successes. Check the queue before retrying only failed items.

### Pause or cancel

```sh
vrcvh queue pause
vrcvh queue
vrcvh queue cancel JOB_ID
vrcvh queue resume
```

Pause affects the **whole background queue** and survives a restart. Skip `cancel` if you just need a break. Cancellation stops that job, not a separate playback session; check `ls --partial --variants` for leftover data. Submit a new `add` to retry a cancelled download.

## Find and protect a variant

```sh
vrcvh ls --source media.example.org --variants --limit 20
vrcvh ls --source media.example.org --variants --limit 20 --cursor CURSOR
vrcvh info VIDEO_ID
vrcvh pin VIDEO_ID
vrcvh ls --pinned --variants
```

Use the source hostname, not the full URL. Run the second command only if `next_cursor` is present; keep the filters unchanged. Pages default to 50 entries (range 1–200). Without `--variants`, related copies may appear as one item. Compare height, title and state before choosing an ID. `unpin VIDEO_ID` removes eviction protection without deleting the copy. A pin is not a backup.

## Import and export

Start with a local file on the **CLI machine**. Import requires persistent mode. Keep the original until you’ve tested the exported file.

```sh
vrcvh import './clip.mp4' --sha256 --title 'Screen test'
vrcvh ls --imported --variants
vrcvh info VIDEO_ID
vrcvh export VIDEO_ID --output './screen-test.mp4'
```

`copy` is the default. The server probes the video and pins the import. For a single file you can bind a permitted source with `--url`; omit it if you only need a library entry. `--recursive` processes a directory and can partially succeed; don’t combine it with `--title` or `--url`. Export requires `ready` and writes the actual bytes, not a format conversion. Pick a new filename with a suitable extension in an existing directory that supports hard links. Existing files are never overwritten.

Choose other import modes deliberately:

- `--mode move` uploads, verifies SHA-256 and **deletes the local original** after a successful commit if unchanged. A failure during removal can leave both copies. Check the library before retrying.
- `--mode link` and `--mode reference` take a **server path relative to `storage.import_root`**, for example `vrcvh import 'shows/clip.mp4' --mode reference`. Configure a dedicated import directory, restart, and use regular files without symlinks. Neither mode uploads a client file.
- `link` requires hard links on the same volume as the cache. Both names share bytes: don’t modify the original. `reference` depends on the external file remaining accessible and unchanged. Leave space for probing. Removing the library entry doesn’t delete the external path.

## Reclaim space and clear history

Export anything irreplaceable first. Check `vrcvh sessions` and stop using the target. For a **single variant**, check its ID, then run:

```sh
vrcvh unpin VIDEO_ID
vrcvh rm VIDEO_ID
```

`rm` by URL can remove **multiple** matching variants in the selected access scope. To narrow it, use `vrcvh rm 'https://media.example.org/clip.mp4' --quality 720`. Here quality is a positive **height**, not a profile name. Even with an ID, specifying a different height can select a related variant. A pinned or active target blocks removal. There is no undo for deleted managed files.

```sh
vrcvh prune --dry-run
```

Review `count`, not a list of IDs. `vrcvh prune` recalculates and removes expired copies first, then older copies if space is needed. It skips pins, active entries and external references. Recheck `vrcvh status` and actual disk space.

```sh
vrcvh history --source media.example.org
vrcvh history clear --before 30d
```

The filter applies only to the listing. The second command permanently removes entries older than 30 days **for all sources and clients**. Without `--before`, it clears all history. Removing media can leave a source-only event; clearing history doesn’t remove media. Review [privacy and backups]({{< relref "/docs/guides/privacy" >}}) before sharing access.
