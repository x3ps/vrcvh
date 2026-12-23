```toml
key = "spec-media"
kind = "spec"
area = "media"
state = "active"
version = "v-21d4c4f189f8be5f"
seq = 4
base = "v-58e4db0d1eb373fa"
author = "agent"
human = false
adr = false
title = "Streaming and cache"
at = 2026-12-23
```

- Share bytes only within the same scope, never playback tickets. Schedule by stream. Temporary files must not become persistent videos. d-0016
- Network media is adapted to local resources. Persistent output passes ffprobe before it is marked ready. d-0006
- Hosted file tracks must prove ranges before random access; validate refreshed links with the same route. d-0011
