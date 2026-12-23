```toml
key = "spec-server"
kind = "spec"
area = "server"
state = "active"
version = "v-897c24ac1f1d50be"
seq = 5
base = "v-4bf9cafbe4fd6862"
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
- Launch binds loopback before opening storage. Verify readiness with a fresh direct health challenge, never the bearer. Reuse a verified listener without taking ownership. d-0028
