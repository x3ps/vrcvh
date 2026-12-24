```toml
key = "spec-wrapper"
kind = "spec"
area = "wrapper"
state = "active"
version = "v-fd1525ecb4d8615f"
seq = 2
base = "v-627b6a857f0348ad"
author = "agent"
human = false
adr = false
title = "Wrapper safety"
at = 2026-12-23
```

- Only return a server playback URL. Uninstall must restore a verified original or remove a known installation. d-0007
- Let the server profile override game height filters unless client.respect_player_height is enabled. Send only a numeric ceiling, never a format expression. d-0024
