```toml
key = "spec-credentials"
kind = "spec"
area = "credentials"
state = "active"
version = "v-974b469563c9c5e8"
seq = 2
base = "v-e4d6d24dfc9f0b40"
author = "agent"
human = false
adr = false
title = "Credential lifecycle"
at = 2026-12-23
```

- Use one environment bearer, independent of the master key. Only server cookie profiles and private proxy files are supported. Reject foreign cookies and inactive generations. d-0014
