```toml
key = "spec-tooling"
kind = "spec"
area = "tooling"
state = "active"
version = "v-2f38b3affcc1c337"
seq = 4
base = "v-cf333931adbc934a"
author = "agent"
human = false
adr = false
title = "Toolchain"
at = 2026-12-23
```

- The locked shell provides Go, media tools, lb and stdio gopls MCP. d-0001
- Keep Go aligned on all four systems, including Intel macOS. Build and embed the Windows wrapper without frontend tooling. d-0018
- Build the bilingual public site separately with Hugo and Pagefind in the locked shell. Only docs/public goes to Pages, never the application or its state. d-0020
