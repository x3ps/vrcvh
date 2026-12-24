+++
title = "Command line"
description = "Syntax, flags, examples and consequences of each vrcvh command."
weight = 10
+++

Use `vrcvh COMMAND [flags]`. Replace `ID`, `CURSOR` and example filenames with actual values. The sample domains illustrate syntax, not working media. Use authorized sources without secrets in the URL. Unless noted, switches are **off**, optional strings empty and commands take no extra arguments.

## Global flags

- `--config FILE` chooses [config.toml]({{< relref "/docs/reference/config" >}}) in place of the working directory default. Only API clients tolerate an absent implicit file. `wrapper install` and `wrapper repair` use this flag for [vrcvh.toml]({{< relref "/docs/reference/wrapper" >}}) instead.
- `--server NAME_OR_ORIGIN` targets a named `servers` entry or an HTTPS origin (HTTP only on loopback). Default: the local loopback `server.listen`, not `server.public_url`. A non-loopback listener requires an explicit destination. Example: `vrcvh --server office status` on a private connection. Named destinations read their `token_env`; otherwise set `VRCVH_TOKEN` in the environment. No redirects. Connection timeout: 3 seconds.
- `--json` requests compact JSON on stdout and an `error` object with `code` and `message` on stderr for errors. Otherwise strings print as text and structured results as indented JSON. Failure exits with code 1; non-API errors use `command_failed` in JSON. Help, shell scripts and root version flags are Cobra text. Server logs use `logging.format` separately.

## Local commands

| Syntax | Effect and options | Example |
|---|---|---|
| `vrcvh help [COMMAND]` | Show help; `-h` or `--help` also works on each command. | `vrcvh help queue cancel` |
| `vrcvh version` | Print the client version. Root `-v` or `--version` includes the program name. | `vrcvh version` |
| `vrcvh init [--config FILE]` | Create private starter TOML and missing parent directories; print path. Never overwrite. No database or key yet. | `vrcvh init --config config.toml` |
| `vrcvh doctor [--config FILE]` | Check startup settings, token, tools, writable storage and port **before** starting. `FAIL` makes the command fail. No remote probe. | `vrcvh doctor --json` |
| `vrcvh serve [--config FILE]` | Run the server in the foreground with the startup token and TOML. Stop with Ctrl+C; restart to apply changes. | `vrcvh serve --config config.toml` |

### Launch a game

`vrcvh launch (--config FILE | --client-only) [--env-file FILE] -- COMMAND [ARG...]`

Choose exactly one mode. `--config` requires an explicit server TOML and a loopback listener. Launch waits for authenticated readiness and stops only its own server when the direct command exits. `--client-only` skips configuration and backend checks. Neither accepts `--server`. Everything after `--` goes to the game without shell expansion. See [Steam launch options]({{< relref "/docs/start/vrchat" >}}).

The first selected source wins: private `--env-file`, a present `VRCVH_TOKEN` (even empty), or `token.env` beside `--config`. Relative paths start in the working directory. A bad source, configuration or local server produces a warning on stderr (`{"warning":"…"}` with `--json`) and runs the command without the token. Syntax and process start errors exit 1. Otherwise launch returns the game’s exit code, or 1 for termination by signal.

### Shell completion

`vrcvh completion` lists generators. Each command below prints a script; it does not install it. All four accept `--no-descriptions` to omit descriptions (included by default).

```sh
vrcvh completion bash
vrcvh completion fish --no-descriptions
vrcvh completion powershell
vrcvh completion zsh
```

## Playback and diagnostics

Everything below through **History** calls the authenticated private API. **Only `resolve`** also works through the [playback proxy]({{< relref "/docs/deploy/https" >}}). `--player` is `avpro` by default; alternatives are `unity` and `web` (a media profile). `--quality NAME` for playback or downloads requests a [profile]({{< relref "/docs/reference/settings" >}}), otherwise the server default applies. Policy can force another profile.

| Syntax | Effect and options | Example |
|---|---|---|
| `vrcvh inspect URL [--player NAME] [--resolve]` | Show policy without fetching the source. `--resolve` extracts metadata and shows a **preliminary** route (`stage: preliminary`). It does not prepare playback or issue a ticket. | `vrcvh inspect https://media.example.org/clip.mp4 --resolve` |
| `vrcvh resolve URL [--player NAME] [--quality NAME]` | Open a session and print a **private** playback URL. JSON also includes `session_id` and `expires_at`. Initial start window: two minutes. | `vrcvh resolve https://media.example.org/clip.mp4 --player unity --quality low` |
| `vrcvh status` | Read readiness, session count, pause state, bandwidth, space and available profiles. | `vrcvh status` |
| `vrcvh stats` | Show status and cumulative resolution count, independent of history. | `vrcvh stats` |
| `vrcvh sessions [--limit N] [--cursor CURSOR]` | List **all** active sessions without pagination, including readers, expiry, actual `route`, known `height` and optional `fallback_reason` such as `range_unavailable` or `preparation_timeout`. | `vrcvh sessions` |

`inspect --resolve` predicts a route: `virtual_mp4` means separate tracks were selected. Check `sessions` for the actual route: `progressive_mp4` is MP4 with sound, verified range reads and a front index, `virtual_mp4` is fully indexed MP4, `lazy_mp4` is on-demand MP4 for Unity and `lazy_hls` is local on-demand HLS for AVPro. `native_hls` uses the source playlist and `cache` uses a ready copy. `direct` alone does not confirm seek support.

For a 504, temporarily set `logging.level = "debug"` and compare stages of the same operation: page, extraction, track probes, index and fallback. For streams, check the range or segment number, time to first byte, bytes sent and cancellation. A 206 status does not prove complete delivery. The server sees HTTP, not `SetTime` calls: if the player continues one sequential GET, the server cannot tell where the slider moved or which frame appeared.

## Library

`ls`, `queue` and `history` accept `--limit N` (1–200; default and nonpositive values use 50, larger values cap at 200) and `--cursor CURSOR` (empty starts at the beginning). Pass back `next_cursor` with the same filters until empty. Example: `vrcvh ls --limit 20 --cursor CURSOR`. Use video IDs from `ls`, or an unambiguous prefix; a collision returns `ambiguous_id`.

| Syntax | Effect and options | Example |
|---|---|---|
| `vrcvh ls [filters]` | List visible videos. `--source HOST` matches the source exactly ignoring case; `--variants` includes other qualities. Combine `--pinned`, `--partial`, `--imported` to require all selected properties. | `vrcvh ls --variants --source media.example.org` |
| `vrcvh info ID` | Show one video and its state. | `vrcvh info ID` |
| `vrcvh pin ID` | Protect a variant from ordinary eviction. Not available in temporary mode. | `vrcvh pin ID` |
| `vrcvh unpin ID` | Allow eviction without deleting now. | `vrcvh unpin ID` |
| `vrcvh rm ID [--quality HEIGHT]` | Delete one entry. A positive integer height in pixels can select a related variant instead. **Not a profile name**; omitted means no height filter. | `vrcvh rm ID --quality 720` |
| `vrcvh rm URL [--quality HEIGHT]` | Remove matching variants in the selected access scope. Pinned or active targets block removal. No undo for managed files. | `vrcvh rm https://media.example.org/clip.mp4 --quality 720` |
| `vrcvh prune [--dry-run]` | Reclaim expired or excess cache entries. `--dry-run` reports the count without removal. | `vrcvh prune --dry-run` |

## Add downloads

`vrcvh add URL` or `vrcvh add --file FILE` queues full downloads. Supply exactly one input form. A ready matching copy can be reused. Temporary mode blocks this operation, including previews.

- `--file FILE`: read one URL per line (`-` for stdin), trimming whitespace and skipping empty lines and lines beginning with `#`.
- `--quality NAME`: request a profile. `--pin` protects the completed or reused copy. `--dry-run` previews eligibility without queuing or pinning, but expanding a playlist still contacts the source.
- `--playlist`: explicitly expand a playlist. `--items N` or `--items A-B` requires it. Default `1-50`; inclusive ascending positions 1–2147483647, up to 1000 entries per interval. Check each item’s `state` and `error`: duplicates and failures can appear even on a successful playlist request.

```sh
vrcvh add https://media.example.org/clip.mp4 --quality low --pin --dry-run
vrcvh add --file urls.txt --dry-run
vrcvh add https://media.example.org/list --playlist --items 1-10 --dry-run
```

For `add --file` and recursive imports, results stay in input order. Individual request failures appear alongside successes and cause a nonzero exit; earlier successes are not rolled back. Empty input fails. Retry only failed items.

## Import and export

`vrcvh import PATH [--mode MODE] [--recursive] [--sha256] [--url URL] [--title TEXT]` creates a **pinned** entry after checking a nonempty regular video file. All modes require persistent storage.

- `copy` (default): upload a client file, keeping the original. `--sha256` verifies the upload against a client digest.
- `move`: always verify SHA-256, then **delete the client file** after the server commits and the original passes identity, size and modification-time checks. Keep a backup. A local deletion failure can leave both copies.
- `link` and `reference`: no upload. Use a relative path under the server’s configured `storage.import_root`, not a client path, absolute path, symlink or path escaping that directory. The server reads and hashes the file; `--sha256` does not add a client check. `link` requires a hard link on the same filesystem as the cache. Treat both names as immutable: they share bytes. `reference` relies on the original path and becomes unavailable if the file disappears; probing may require temporary space. Removing either entry leaves the source name alone.
- `--recursive` walks a directory on the selected side for MP4, M4V, MOV, WebM, MKV, AVI, TS, MPEG, MPG, FLV, OGV or WMV files. `--url` binds an allowed, unclaimed source and `--title` sets a title (trimmed UTF-8, up to 1024 bytes, no control characters; otherwise an automatic title). Both are single-file options.

```sh
vrcvh import movie.mp4 --sha256 --title Movie
vrcvh import screenings --mode reference --recursive
vrcvh export ID --output saved.mp4
```

`vrcvh export ID --output FILE` requires a new destination name and a ready video. Writes a temporary file in the destination directory and publishes by hard link; existing paths are never overwritten. Returns `output` and `bytes`. Use a filesystem that supports hard links.

## Queue

| Syntax | Effect and options | Example |
|---|---|---|
| `vrcvh queue [--limit N] [--cursor CURSOR]` | List jobs and progress. Use job IDs, not video IDs. | `vrcvh queue --limit 10` |
| `vrcvh queue pause` | Pause background transfers across restarts, not active playback. | `vrcvh queue pause` |
| `vrcvh queue resume` | Resume background transfers. | `vrcvh queue resume` |
| `vrcvh queue cancel ID` | Cancel one download. | `vrcvh queue cancel ID` |

## History

| Syntax | Effect and options | Example |
|---|---|---|
| `vrcvh history [--source HOST] [--limit N] [--cursor CURSOR]` | Shared playback history, newest first. Optional exact source filter. | `vrcvh history --source media.example.org` |
| `vrcvh history clear [--before AGE]` | Delete shared history, **all** by default. A positive duration such as `12h` or whole days like `30d` restricts deletion to older entries. Videos and stats remain. | `vrcvh history clear --before 30d` |

## Local adapter

`vrcvh wrapper` lists actions. Close VRChat before changes. Every action requires the literal `vrchat` argument. All except `status` accept `--dry-run` to preview without changes. See [maintenance and rollback]({{< relref "/docs/guides/adapter" >}}).

- `install`: choose **one** of `--backend ORIGIN` (uses `VRCVH_TOKEN`) and `--config FILE` (adapter TOML). Automatic discovery unless you give an existing Tools directory via `--path DIR` **or** a full executable path via `--target FILE`. `--protect` requests reversible file protection.
- `repair` optionally takes the same mutually exclusive `--backend` or `--config` to reproduce a missing managed file. It cannot change the recorded configuration.
- `install`, `update` and `repair` accept `--source FILE` for a trusted Windows x64 executable instead of the embedded adapter. All actions after install use the user’s recorded installation.

| Syntax | Effect and options | Example |
|---|---|---|
| `vrcvh wrapper install vrchat` | Back up an existing resolver and install the adapter. | `vrcvh wrapper install vrchat --backend http://127.0.0.1:17654 --dry-run` |
| `vrcvh wrapper status vrchat` | Check local files and journal, not connectivity. | `vrcvh wrapper status vrchat` |
| `vrcvh wrapper update vrchat` | Replace a verified adapter with a new build. | `vrcvh wrapper update vrchat --dry-run` |
| `vrcvh wrapper repair vrchat` | Restore a known installation using matching files. | `vrcvh wrapper repair vrchat --dry-run` |
| `vrcvh wrapper protect vrchat` | Apply OS protection to the adapter only, if supported. | `vrcvh wrapper protect vrchat` |
| `vrcvh wrapper unprotect vrchat` | Undo verified protection. | `vrcvh wrapper unprotect vrchat` |
| `vrcvh wrapper uninstall vrchat [--force]` | Undo known changes. `--force` removes verified protection, never bypasses file checks. | `vrcvh wrapper uninstall vrchat --dry-run` |

## Local service

`vrcvh service` lists actions for [systemd]({{< relref "/docs/deploy/systemd" >}}) and [Windows SCM]({{< relref "/docs/deploy/windows" >}}). Omit `--server`. Use administrator rights for system changes. Linux alone supports `service --user` before **every** action for an unprivileged user unit; otherwise the system manager is used. Example: `vrcvh service --user status`.

`install` requires `--config FILE`: a clean absolute path to an existing regular TOML. Both files must be local regular files; on Windows use a literal drive path without `%` references. Other actions use the registration, not a new configuration path.

| Syntax | Effect and options | Example |
|---|---|---|
| `vrcvh service install --config FILE` | Register this executable for automatic startup. Does **not** start it or set a token. | `vrcvh service install --config /etc/vrcvh/config.toml` |
| `vrcvh service start` | Start the registered server. | `vrcvh service start` |
| `vrcvh service stop` | Request graceful shutdown. | `vrcvh service stop` |
| `vrcvh service restart` | Stop and start to load changes. | `vrcvh service restart` |
| `vrcvh service status` | Read the service manager’s state, not HTTP readiness. | `vrcvh service status` |
| `vrcvh service uninstall` | Stop and unregister; keep configuration and data. | `vrcvh service uninstall` |
