```toml
key = "spec-tooling"
kind = "spec"
area = "tooling"
state = "active"
version = "v-d8055e969677b25a"
seq = 9
base = "v-247b46b78d3d5a23"
author = "agent"
human = false
adr = false
title = "Toolchain"
at = 2026-12-25
```

- The locked shell provides Go, media tools, lb and stdio gopls MCP. d-0001
- Keep Go aligned on all four systems, including Intel macOS. Build and embed the Windows wrapper without frontend tooling. d-0018
- Build the bilingual public site separately with Hugo and Pagefind in the locked shell. Only docs/public goes to Pages, never the application or its state. d-0020
- Check and package the event commit. Publish only verified tag pushes with native Linux images, keeping latest on the highest stable release. d-0051
- Review weekly dependency changes manually. Inventory pinned tools and scan all five targets with the patched compiler before release. d-0058
- Build the Nix package from filtered sources after vendoring. Keep media tools private to the executable and check them without a system PATH. d-0053
- Package the verified Linux binaries as native AppImages with private tools and static sources. Test without Nix or FUSE before extending release checksums. Install services from permanent extractions only. d-0056
- Check Compose and read back each image by digest before opening a draft. Resume only verified uploads from the same run. d-0057
- Only trusted main jobs populate Go and AppImage dependency caches. d-0059
- Publish by release ID. Resolve uncertain writes with bounded reads and accept a complete immutable release from the same run without writing again. d-0060
