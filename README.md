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

On Linux, run the same checks and packaging as CI without publishing:

```sh
nix develop --no-update-lock-file . -c env TAG=v1.2.3-rc.1 make check dist
```

`bin/dist/` contains five archives and `SHA256SUMS`. **Actions → Release → Run workflow** also tests the containers and CLI AppImages on native Linux amd64 and arm64 without publishing. On GitHub Releases, `SHA256SUMS` covers the five archives and both AppImages. Each AppImage includes FFmpeg, ffprobe, yt-dlp with EJS and Deno. See [Linux setup and service installation](https://x3ps.dev/vrcvh/docs/start/get/).

Only a pushed `vMAJOR.MINOR.PATCH` tag, optionally followed by a SemVer prerelease suffix, publishes to GitHub Releases and `ghcr.io/x3ps/vrcvh`. Prereleases never advance `latest`.

If publishing fails, inspect the release and image tags. Delete only a confirmed incomplete draft, keep the Git tag and retry the failed job. Never replace a published release. If only promotion failed, rerun just `promote`.

Review weekly Dependabot PRs manually. **Actions → Dependencies → Run workflow** scans for reachable vulnerabilities and lists available updates without changing the repository.

## Preview the website

```sh
nix develop --no-update-lock-file . -c make docs-serve
```

Open <http://localhost:1414/>. Stop with Ctrl+C and restart after edits. `make docs` in the development shell builds the static site and search index in `docs/public/` without building the application.
