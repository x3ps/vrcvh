```toml
key = "spec-server"
kind = "spec"
area = "server"
state = "active"
version = "v-907e236999ddf518"
seq = 9
base = "v-f3c3305d5c20d39a"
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
- Record playback stages and stream completion only at debug level. Never include remote text, secrets, URLs or capabilities. Count delivered bytes, not just headers. d-0030
- Bound shared preparation independently of viewers; issue tickets only to live requests. d-0040
- Distinguish network reserve expiry, offline selection, and pinned cache checks in playback diagnostics. d-0045
- A delivered media prefix counts as activity even on an interrupted seek, not as a completed response. d-0050
