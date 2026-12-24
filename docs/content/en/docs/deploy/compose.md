---
title: "Docker Compose"
description: "Build the local Linux image, keep four persistent volumes and check readiness on the host."
weight: 30
---

Use Linux with Docker Engine, the Compose v2 plugin and Bash. Building from source also requires Nix flakes. Run commands from the repository root. The packaged service uses **host networking**: it shares the Linux host's network, binds `127.0.0.1:17654` and needs no port mapping. Stop any [manual server]({{< relref "/docs/start/server" >}}) on that port. Do not expose it on all interfaces.

## Pull a release by digest

For Linux amd64 or arm64, copy the complete `ghcr.io/x3ps/vrcvh@sha256:…` reference from the [release notes](https://github.com/x3ps/vrcvh/releases). On first install, pull it and assign the local name used by Compose. For an existing service, follow the update steps below **before** replacing the local tag.

```bash
read -r -p 'Container reference: ' image
docker pull "$image" && docker image tag "$image" vrcvh:local
```

This uses the public image without a login. Skip the source build below. The digest identifies the exact release; do not switch Compose to `latest`.

## Build and load the image

Keep secrets, private configuration, backups and state **outside the checkout**: Nix can copy the source tree to its store. Build before entering a token.

```bash
nix develop --no-update-lock-file . -c make image
```

For an unpacked source archive, replace `.` after `--no-update-lock-file` with `path:.`. The target builds the executable and image and runs `docker load`. The tag is `vrcvh:local`. The image includes FFmpeg, yt-dlp, Deno, curl and CA certificates. It runs `/bin/vrcvh serve --config /etc/vrcvh/config.toml` as UID:GID `10001:10001`. Compose makes the root filesystem read-only, drops capabilities and supplies a 256 MiB `/tmp` in memory.

## Choose storage and settings

Pick a new, unique project name on first launch. Keep it unchanged for all later commands, including updates. Compose prefixes these four named volumes with the project name:

| Volume | Container path | Contents |
|---|---|---|
| `media-data` | `/var/lib/vrcvh` | Database and server data |
| `media-cache` | `/var/cache/vrcvh` | Cached media |
| `media-temp` | `/var/tmp/vrcvh` | Temporary media, not `/tmp` |
| `media-key` | `/run/vrcvh-key` | Private `master.key` |

Use fresh, separate volumes. Their mount points in the image are private and owned by 10001. If you supply storage yourself, ensure the container identity can write it. Never reuse an unrelated key or attach a second running server to this data.

The built-in TOML sets only the four storage paths. **Optional:** to configure [HTTPS]({{< relref "/docs/deploy/https" >}}) or other settings, create a private host file `/etc/vrcvh/config.toml` readable by UID 10001. Start with this exact storage section, then add your settings:

```toml
[storage]
data = "/var/lib/vrcvh"
cache = "/var/cache/vrcvh"
temp = "/var/tmp/vrcvh"
key_file = "/run/vrcvh-key/master.key"
```

Save this separate override as `/etc/vrcvh/compose.override.yaml` on the host:

```yaml
services:
  vrcvh:
    volumes:
      - /etc/vrcvh/config.toml:/etc/vrcvh/config.toml:ro
```

When using it, add `-f /etc/vrcvh/compose.override.yaml` **after** `-f packaging/compose.yaml` in every Compose command below. Without it, Compose uses the file in the image. Keep the listener unchanged for the health check.

## Check and launch

Use a private Bash session. Enter 32 random bytes as 64 hex digits from a password manager. The Compose file requires the token even for commands like `ps` and `down`. Repeat this block for new sessions. Never save a token in the checkout, build arguments or image. Docker administrators can read container environment values; do not share `docker inspect` or rendered Compose configuration.

```bash
set +x
export COMPOSE_PROJECT_NAME=vrcvh_home
read -rsp 'VRCVH_TOKEN: ' VRCVH_TOKEN; echo
export VRCVH_TOKEN
```

Run local diagnostics with the same mounts and network before starting the long-running container:

```bash
docker compose -f packaging/compose.yaml run --rm vrcvh doctor --config /etc/vrcvh/config.toml
```

Resolve any `FAIL`, then launch:

```bash
docker compose -f packaging/compose.yaml up -d
docker compose -f packaging/compose.yaml ps
curl -fsS http://127.0.0.1:17654/healthz
```

Expect `ready`. Repeat `ps` after the first health check (every 10 seconds) and look for `healthy`. If startup fails, check `docker compose -f packaging/compose.yaml logs --tail 50 vrcvh` privately, then check the port, mount ownership and project name. The restart policy is `unless-stopped`. To query the private API from the running container use `docker compose -f packaging/compose.yaml exec vrcvh /bin/vrcvh status`.

## Update, roll back or remove

1. Stop cleanly and save the old image under an unused tag:

```bash
docker compose -f packaging/compose.yaml stop
docker image tag vrcvh:local vrcvh:previous
```

2. [Back up]({{< relref "/docs/guides/privacy" >}}) the stopped volumes, keeping the key separately protected. Save the matching Compose files and configuration. Run `unset VRCVH_TOKEN` before rebuilding from updated sources. Repeat the input, diagnostics and launch steps. For a token or mounted TOML change alone, use the new environment and `docker compose -f packaging/compose.yaml up -d --force-recreate`; a simple restart won't import a new environment.
3. For rollback, stop the new container. Restore the matching files, volumes and key from before the update. Run `docker image tag vrcvh:previous vrcvh:local`, then recreate and verify. Don't open an upgraded database with an older image.
4. To remove the container while retaining named volumes, run `docker compose -f packaging/compose.yaml down` **without `-v`**. Do not prune the volumes. Finish each session with `unset VRCVH_TOKEN`.
