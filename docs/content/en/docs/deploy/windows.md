---
title: "Windows service"
description: "Register VRCVH with Windows, restrict the service environment and give the service its own storage."
weight: 20
---

Use **PowerShell 7.3 or later as Administrator** on a trusted PC. First [test in a terminal]({{< relref "/docs/start/server" >}}) in a separate scratch directory. Press Ctrl+C to stop that server. Do not copy its database or master key: the service runs as `NT SERVICE\vrcvh`, not your desktop account. The first real start must create its own private key.

## Prepare a fresh installation

Start in the directory containing the trusted `vrcvh.exe` and a `tools` folder with the server tools, not the VRChat adapter. Use new local NTFS directories outside the source tree. Run these blocks in order in the same window. Stop on any error.

```powershell
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
$bin = 'C:\Program Files\VRCVH'
$root = 'C:\ProgramData\VRCVH'
$app = "$bin\vrcvh.exe"
$cfg = "$root\config.toml"
New-Item -ItemType Directory -Path $bin,$root | Out-Null
icacls $root /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F'
Copy-Item .\vrcvh.exe $app
Copy-Item .\tools $bin -Recurse
& $app init --config $cfg
```

`init` creates a private TOML. Keep the four default relative paths (`data`, `cache`, `temp` and `secrets/master.key`) for this example. Edit the TOML now if needed. Installation registers **this executable** with the Windows Service Control Manager (SCM) for automatic startup; it neither starts it nor sets the token. Use an absolute local path, not a network share or a literal `%VARIABLE%`.

```powershell
& $app service install --config $cfg
icacls $bin /grant 'NT SERVICE\vrcvh:(OI)(CI)RX'
icacls $root /grant 'NT SERVICE\vrcvh:RX'
icacls $cfg /grant 'NT SERVICE\vrcvh:R'
foreach ($name in 'data','cache','temp','secrets') {
    $path = Join-Path $root $name
    New-Item -ItemType Directory -Path $path | Out-Null
    icacls $path /grant 'NT SERVICE\vrcvh:(OI)(CI)M'
}
```

Only the storage subdirectories need modification rights. Keep the executable, tools and TOML read-only for the service. When replacing the TOML, check its permissions again.

## Set the service token

A token in the current PowerShell session does not configure SCM. The following is for the **new** `vrcvh` service only. It restricts its registry key to SYSTEM and local Administrators before writing the service-specific `Environment` value (`REG_MULTI_SZ`). The token is stored in plaintext. Do not use a machine-wide environment variable, command argument, transcript or shared registry export.

```powershell
$key = 'HKLM:\SYSTEM\CurrentControlSet\Services\vrcvh'
$acl = Get-Acl -LiteralPath $key
$acl.SetSecurityDescriptorSddlForm('D:P(A;;KA;;;SY)(A;;KA;;;BA)')
Set-Acl -LiteralPath $key -AclObject $acl
try {
    $token = Read-Host 'VRCVH_TOKEN' -MaskInput
    if ($token -notmatch '^[0-9a-fA-F]{64}$') { throw 'Expected 64 hex digits' }
    New-ItemProperty -LiteralPath $key -Name Environment -PropertyType MultiString -Value ([string[]]@("VRCVH_TOKEN=$token")) -Force | Out-Null
} finally {
    Remove-Variable token -ErrorAction SilentlyContinue
}
```

Enter 32 random bytes encoded as 64 hex digits from a password manager. The block replaces the entire environment list, so preserve any other entries separately if customizing an existing deployment. To rotate this one-entry list, repeat the block with the new token and restart; update every client.

## Start and verify

```powershell
& $app service start
& $app service status
Invoke-RestMethod http://127.0.0.1:17654/healthz
```

Look for `running`, then `ready`. Windows can report running before the HTTP listener is ready. If startup fails, check `service status` again, then inspect the System event log for Service Control Manager events. Check the registry permissions and value type, tool locations and service account access. A successful `doctor` as Administrator cannot prove the service has access. For local API commands, use a separate shell with the token and **no local config.toml** so the client doesn't try to open the service's key.

## Change, update or remove

- After editing the TOML, run `& $app service restart`. To stop, run `& $app service stop`.
- Before updating, stop and [back up storage and configuration]({{< relref "/docs/guides/privacy" >}}). Use backup software that preserves NTFS ownership and permissions, including the separately protected key. Only the service identity should own and have access to that key. Do not grant yourself ongoing access or generate a replacement.
- Keep the previous executable. Copy the new one to the same path with `Copy-Item .\vrcvh.exe $app -Force` while stopped. Start and verify again. To roll back, stop, restore the previous executable and the matching pre-upgrade data, key and configuration, then start. Never point an older build at a newer database.
- `& $app service uninstall` stops and unregisters the service. It refuses to modify a service registered under another account. Files and data remain; do not rely on the SCM registry entry surviving removal. Keep the token in your password manager.

For remote access, publish [playback only over HTTPS]({{< relref "/docs/deploy/https" >}}).
