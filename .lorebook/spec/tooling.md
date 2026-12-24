```toml
key = "spec-tooling"
kind = "spec"
area = "tooling"
state = "active"
version = "v-9116f1fe3d00e6e2"
seq = 6
base = "v-182d670ae0ed5d2e"
author = "agent"
human = false
adr = false
title = "Toolchain"
at = 2026-12-24
```

- The locked shell provides Go, media tools, lb and stdio gopls MCP. d-0001
- Keep Go aligned on all four systems, including Intel macOS. Build and embed the Windows wrapper without frontend tooling. d-0018
- Build the bilingual public site separately with Hugo and Pagefind in the locked shell. Only docs/public goes to Pages, never the application or its state. d-0020
- Check and package the event commit. Publish only verified tag pushes with native Linux images, keeping latest on the highest stable release. d-0051
- Review weekly Go, Actions and Nix updates manually. Audit available versions and scan Linux and Windows code without write access. d-0052
- Build the Nix package from filtered sources after vendoring. Keep media tools private to the executable and check them without a system PATH. d-0053
