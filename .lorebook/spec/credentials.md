```toml
key = "spec-credentials"
kind = "spec"
area = "credentials"
state = "active"
version = "v-da27cbbdc249b8ca"
seq = 3
base = "v-974b469563c9c5e8"
author = "agent"
human = false
adr = false
title = "Credential lifecycle"
at = 2026-12-23
```

- Use one bearer independent of the master key. Only server cookie profiles and private proxy files are supported. Reject foreign cookies and inactive generations. d-0027
- Only launch passes the bearer to the game. Choose an explicit private file, then the environment, then token.env beside an explicit server TOML. Reject a bad source without trying another. d-0027
