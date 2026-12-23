```toml
key = "plan-delivery"
kind = "plan"
state = "active"
version = "v-a39829e3700aaee8"
seq = 2
base = "v-6548ee88802bdc01"
author = "agent"
human = false
adr = false
title = "VRCVH delivery"
at = 2026-12-23
```

Deliver in dependency order. Do not equate browser and HTTP tests with in-game acceptance.

1. Locked shell, lb check and MCP handshake.
2. Server, typed settings, SQLite migrations, API and CLI.
3. Authentication and isolated cookie generations.
4. Deny-first rules, pinned egress and yt-dlp resolution.
5. Seekable concurrent streams, bounded temporary and persistent storage, bandwidth.
6. Quality selection, VOD, adaptive and live media.
7. Library, jobs, imports and history.
8. VRChat adapter and reversible installation.
9. Bilingual WebUI, services and deployment guide.

Acceptance requires race and integration checks, clean Linux/Windows builds, Playwright, Docker restart, native service and protection tests, then authorized Windows and Proton game playback and rollback.

Verified independently: locked toolchain and MCP, clean Linux and Windows builds, Go race and integration checks, Chromium, Docker restart and Caddy HTTPS, Linux VM systemd and immutable-file rollback. Under Wine the Windows adapter returned local playback for Internet Archive, MP4 and HLS VOD/live; failover and original restoration passed. Wine did not persist deny ACEs. The local resolver returned a reserved address for YouTube, rejected by network policy.

Open acceptance: native Windows SCM and NTFS protection; authorized Windows and Steam/Proton VRChat runs with real argv, YouTube and second provider, MP4, HLS VOD/live, AVPro seek, late join, startup, quality switching, Unity, failover, traffic attribution and rollback.
