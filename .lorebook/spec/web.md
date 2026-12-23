```toml
key = "spec-web"
kind = "spec"
area = "web"
state = "active"
version = "v-e2cf66000891d81a"
seq = 2
base = "v-5300dc5c086a1bda"
author = "agent"
human = false
adr = false
title = "Public playback boundary"
at = 2026-12-23
```

- No Web UI, browser login or events. Only POST resolve and GET/HEAD ticket playback cross Caddy. Never log ticket URIs. d-0015
