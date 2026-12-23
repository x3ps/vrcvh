---
title: "HTTPS with Caddy"
description: "Allow remote playback on a dedicated domain while keeping the management API on loopback."
weight: 40
---

Give remote players **only** the HTTPS origin of a media server you control and a token over a private channel. This is not a GitHub Pages address. The same token gives full control to anyone who can reach the private API. The proxy must enforce the boundary, even for requests with a valid token.

## Prepare the host

1. [Run the server locally]({{< relref "/docs/start/server" >}}). On the server itself, `curl -fsS http://127.0.0.1:17654/healthz` should print `ready`. Keep port 17654 off the network. The example uses Caddy 2 on the **same Linux host**, not in a separate container network.
2. Replace `video.example.org` throughout with a dedicated DNS name you own. Point its A record and any AAAA record at the host. Allow incoming HTTPS on TCP 443 to Caddy only. Make sure Caddy can issue and renew a trusted certificate, for example via TLS-ALPN-01 on 443. Do not expose its admin endpoint. Do not put a caching or URI-logging proxy in front.
3. Save copies of the working TOML and Caddyfile. Update the existing `[server]` table, or add it if absent:

```toml
[server]
listen = "127.0.0.1:17654"
public_url = "https://video.example.org"
trusted_proxies = ["127.0.0.1/32"]
```

`public_url` is the origin used in playback links, not a path or a management endpoint. `trusted_proxies` here trusts just the source address of the local Caddy connection. VRCVH also checks the public Host and `X-Forwarded-Proto: https`. Do not trust all addresses. Keep local processes trustworthy too.

Restart VRCVH: use `vrcvh service --user restart` for a user unit or `sudo /usr/local/bin/vrcvh service restart` for the system service. With [Compose]({{< relref "/docs/deploy/compose" >}}), mount your TOML using the override and recreate the container. Check local readiness again.

## Allow exactly two routes

For a dedicated Caddy installation, copy `packaging/Caddyfile` to `/etc/caddy/Caddyfile` and replace the example domain. The full configuration is below. If sharing Caddy, merge the global logging settings into the single global block and check the effect on other sites before reloading.

```text
{
    log default {
        exclude http.log.error http.log.access
    }
}

video.example.org {
    @resolve {
        method POST
        path /api/v1/resolve
    }
    @stream {
        method GET HEAD
        path /stream/*
    }
    handle @resolve {
        reverse_proxy 127.0.0.1:17654 {
            flush_interval -1
        }
    }
    handle @stream {
        reverse_proxy 127.0.0.1:17654 {
            header_up -Authorization
            flush_interval -1
        }
    }
    handle {
        respond 404
    }
}
```

Only `POST /api/v1/resolve` passes the client's bearer token to obtain a temporary URL. `GET` and `HEAD` on `/stream/*` use the ticket in the URL; Caddy removes `Authorization`. All other requests on this HTTPS site return 404. Keep request URIs out of access **and error** logs, tracing and monitoring: the path itself can grant playback.

On Linux with a packaged `caddy.service`, validate, then reload an already running service:

```bash
sudo caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
sudo systemctl reload caddy
```

For a stopped instance, use `sudo systemctl start caddy` instead of reload. Do not send a token until the domain and certificate are correct.

## Verify from a different network

Use Bash with the client CLI and curl. First test without credentials. A POST without a token must reach VRCVH and return **401**. A GET on that same path and a request to the site root should both return **404**.

```bash
origin=https://video.example.org
curl -sS -o /dev/null -w '%{http_code}\n' -X POST "$origin/api/v1/resolve"
curl -sS -o /dev/null -w '%{http_code}\n' "$origin/api/v1/resolve"
curl -sS -o /dev/null -w '%{http_code}\n' "$origin/"
```

A certificate failure is not a reason to use `-k`. Check DNS, reachability and certificate issuance. For `403 invalid_origin`, compare `public_url`, the forwarded Host, HTTPS scheme and the actual proxy source IP. For 404 on POST, check the hostname, method and exact path. Do not use remote `status` or `/healthz` as readiness tests: they are intentionally blocked.

Next enter the shared token and a **non-sensitive, permitted** video URL. This example keeps the returned ticket out of the terminal and curl arguments, checks its origin and makes a HEAD request without a bearer token. Use an ordinary playable MP4, not a live stream.

```bash
(
  set +x
  set -e
  read -rsp 'VRCVH_TOKEN: ' token; echo
  read -rp 'Video URL: ' video
  ticket=$(VRCVH_TOKEN="$token" vrcvh --server "$origin" resolve "$video")
  [[ $ticket == "$origin"/stream/* ]]
  printf 'url = "%s"\n' "$ticket" | curl -sS -I -o /dev/null -w '%{http_code}\n' -K -
)
```

Expect HTTP 200 for a working file. If resolution fails, [diagnose the source]({{< relref "/docs/help/troubleshooting" >}}). Check actual seeking and playback [inside VRChat]({{< relref "/docs/start/play" >}}) after [setting the adapter backend]({{< relref "/docs/start/vrchat" >}}) to the HTTPS origin. Never post the temporary URL in chat or issue reports.

## Update or close access

After changing Caddy, validate, reload and repeat both external checks. If an update fails, restore the previous Caddyfile and TOML, reload Caddy and restart VRCVH. To close public access immediately on a dedicated host, run `sudo systemctl stop caddy` and close inbound 443. On a shared host, remove only this site and reload. Remove `public_url` and `trusted_proxies` for loopback-only use, restart VRCVH and reconnect clients locally. Keep the data and key. If a token leaked, [rotate it for everyone]({{< relref "/docs/guides/privacy" >}}).
