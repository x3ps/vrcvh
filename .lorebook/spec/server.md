```toml
key = "spec-server"
kind = "spec"
area = "server"
state = "active"
version = "v-4bf9cafbe4fd6862"
seq = 4
base = "v-9ddd46eede8959d2"
author = "agent"
human = false
adr = false
title = "Server contracts"
at = 2026-12-23
```

- Load a single strict TOML at startup. No settings API or overrides; restart to reconfigure. d-0012
- Use fresh storage, reject legacy layouts, concurrent owners and schema downgrades. d-0013
- Inspect is network-free by default. Rewrite before selecting the destination profile and route. d-0004
- Only opted-in direct profiles accept FakeIP DNS answers in 198.18.0.0/15. Literal and other restricted destinations stay blocked. d-0019
