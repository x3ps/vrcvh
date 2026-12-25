# VRChat Video Helper

A video that plays in a browser may not work in a VRChat world. VRCVH runs a media server that selects a compatible stream and gives the player a temporary playback URL. Manage it from the terminal with one TOML file.

[Website](https://x3ps.dev/vrcvh/) · [English documentation](https://x3ps.dev/vrcvh/docs/) · [Документация на русском](https://x3ps.dev/vrcvh/ru/docs/) · [GitHub Releases](https://github.com/x3ps/vrcvh/releases)

The optional Windows adapter replaces VRChat’s `yt-dlp.exe` and only handles links when the game calls its resolver. Read the [installation warning and rollback instructions](https://x3ps.dev/vrcvh/docs/start/vrchat/) first. VRCVH is independent of VRChat. Use only material you have permission to access.

**Keep the management API private.** The shared `VRCVH_TOKEN` grants full control to anyone who can reach it. For remote players, expose [only resolution and streaming over HTTPS](https://x3ps.dev/vrcvh/docs/deploy/https/). Keep tokens and temporary playback links private.

## Build

From the repository root with Nix, `flakes` and `nix-command` enabled:

```sh
nix develop --no-update-lock-file . -c make build    # bin/vrcvh for this host
nix develop --no-update-lock-file . -c make windows  # bin/vrcvh.exe for Windows x64
```

Both targets embed the Windows x64 adapter. The first build needs network access. For an unpacked source archive, replace `.` with `path:.`. **Keep secrets, private configuration, profiles and runtime data outside the checkout**: a path flake can copy even ignored files to the Nix store.

## Checks and releases

On Linux, run the Go tests, lint checks and packaging without publishing. Run the race detector and vulnerability scans separately:

```sh
nix develop --no-update-lock-file . -c env TAG=v1.2.3-rc.1 make check dist
nix develop --no-update-lock-file .#test -c make race
nix develop --no-update-lock-file .#audit -c make scan
```

`bin/dist/` contains five archives and `SHA256SUMS`. Add `DIST_TARGET=linux/arm64` to `make dist` to replace this output with one target. **Actions → Release → Run workflow** also tests the containers, Compose service and CLI AppImages on native Linux amd64 and arm64 without publishing. Each AppImage includes FFmpeg, ffprobe, yt-dlp with EJS and Deno. See [Linux setup and service installation](https://x3ps.dev/vrcvh/docs/start/get/).

Download all eight release files into an empty directory and run `sha256sum -c SHA256SUMS` there. For one file, compare its `sha256sum` with the matching line in `SHA256SUMS`. To pull the public container without relying on a mutable tag, copy the full `ghcr.io/x3ps/vrcvh@sha256:…` reference from the release notes and pass it to `docker pull`.

Only a pushed `vMAJOR.MINOR.PATCH` tag, optionally followed by a SemVer prerelease suffix, publishes to GitHub Releases and `ghcr.io/x3ps/vrcvh`. Prereleases never advance `latest`.

If publishing fails, inspect the tag, image digests and release. For a transient failure, **re-run failed jobs in the same run**, not the whole workflow. `publish` verifies the index and existing uploads, adds only missing files to that run's draft, or confirms that the complete release is already immutable. Do not delete or recreate the release, move the tag or replace files. If the code needs a fix, use a new version. If only promotion failed, rerun just `promote`.

Review weekly Dependabot PRs manually. **Actions → Dependencies → Run workflow** scans for reachable vulnerabilities and lists available updates without changing the repository.

## Preview the website

```sh
nix develop --no-update-lock-file . -c make docs-serve
```

Open <http://localhost:1414/>. Stop with Ctrl+C and restart after edits. `make docs` in the development shell builds the static site and search index in `docs/public/` without building the application.
