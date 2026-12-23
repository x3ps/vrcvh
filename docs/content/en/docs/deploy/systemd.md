---
title: "Linux: systemd"
description: "Run VRCVH at login or boot, supply its private token file and update without losing your library."
weight: 10
---

Choose **one** service. A user unit starts with your user manager, usually at login. A system unit runs at boot under a dedicated account. Never start both on the same port or data directory.

First [test a foreground server]({{< relref "/docs/start/server" >}}), then stop it with Ctrl+C. These Bash examples assume a trusted `./vrcvh` binary and new directories outside the checkout. Use the same trusted tools as before: install them in the service PATH or set absolute paths in `[tools]`. A shell alias or temporary Nix shell is not enough.

## At login: user service

Run as your ordinary user, without sudo. Keep `--user` on every service action. If you already tested with these exact files as this user, skip the corresponding creation steps.

```bash
umask 077
app="$HOME/.local/bin/vrcvh"
dir="$HOME/.config/vrcvh"
mkdir -p "$HOME/.local/bin" "$dir"
install -m 755 ./vrcvh "$app"
"$app" init --config "$dir/config.toml"
```

Save the token from your password manager (32 random bytes as 64 hex digits). With shell tracing off, enter it at the hidden prompt. This writes a new owner-only file and refuses to replace an existing one.

```bash
set +x
(
  set -eC
  read -rsp 'VRCVH_TOKEN: ' token; echo
  [[ $token =~ ^[[:xdigit:]]{64}$ ]]
  printf 'VRCVH_TOKEN=%s\n' "$token" > "$dir/token.env"
  VRCVH_TOKEN="$token" "$app" doctor --config "$dir/config.toml"
)
```

Fix any `FAIL` before continuing. The unit always reads `%h/.config/vrcvh/token.env`, even with a custom TOML location or `XDG_CONFIG_HOME`. Relative storage paths start at the TOML directory.

```bash
"$app" service --user install --config "$dir/config.toml"
"$app" service --user start
"$app" service --user status
```

## At boot: system service

Use this **instead** of the user instructions. The example uses Linux `useradd` with a dedicated non-root user and group, and a writable home. Skip account creation if already provisioned. The executable and TOML must not be writable by the service.

```bash
sudo useradd --system --user-group --create-home --home-dir /var/lib/vrcvh --shell /usr/sbin/nologin vrcvh
sudo install -m 755 ./vrcvh /usr/local/bin/vrcvh
sudo install -d -m 750 -o root -g vrcvh /etc/vrcvh
sudo /usr/local/bin/vrcvh init --config /etc/vrcvh/config.toml
sudo chown root:vrcvh /etc/vrcvh/config.toml
sudo chmod 640 /etc/vrcvh/config.toml
```

Edit `/etc/vrcvh/config.toml` as root. Replace the existing `[storage]` section: `ProtectSystem=full` makes `/etc` read-only inside the unit and `PrivateTmp=yes` isolates temporary files.

```toml
[storage]
data = "/var/lib/vrcvh/data"
cache = "/var/lib/vrcvh/cache"
temp = "/var/lib/vrcvh/temp"
key_file = "/var/lib/vrcvh/secrets/master.key"
```

With tracing off, supply the same 64-digit hex token at the prompt. The system manager reads `/etc/vrcvh/token.env` as root, not as the service user. Run diagnostics with that file under the service identity before installing.

```bash
sudo bash -eC -c '
  umask 077
  read -rsp "VRCVH_TOKEN: " token; echo
  [[ $token =~ ^[[:xdigit:]]{64}$ ]]
  printf "VRCVH_TOKEN=%s\n" "$token" > /etc/vrcvh/token.env
'
sudo systemd-run --wait --pipe --collect --uid=vrcvh \
  -p EnvironmentFile=/etc/vrcvh/token.env \
  /usr/local/bin/vrcvh doctor --config /etc/vrcvh/config.toml
```

If diagnostics pass:

```bash
sudo /usr/local/bin/vrcvh service install --config /etc/vrcvh/config.toml
sudo /usr/local/bin/vrcvh service start
sudo /usr/local/bin/vrcvh service status
```

## Verify and operate

`install` registers the running executable and an **absolute** TOML path, then enables `vrcvh.service`. It neither writes the token nor starts the server. An existing unit is not overwritten. Expect `active` after start, then check the application itself:

```bash
curl -fsS http://127.0.0.1:17654/healthz
```

Expect `ready`. For failures look at `journalctl --user -u vrcvh.service -n 50` or `sudo journalctl -u vrcvh.service -n 50`. Check the required environment file, directory ownership and tool paths. Stop the service before rerunning `doctor`: it tests binding the port.

| Action | User | System |
|---|---|---|
| Apply TOML or token changes | `"$app" service --user restart` | `sudo /usr/local/bin/vrcvh service restart` |
| Stop | `"$app" service --user stop` | `sudo /usr/local/bin/vrcvh service stop` |
| Remove | `"$app" service --user uninstall` | `sudo /usr/local/bin/vrcvh service uninstall` |

## Update or roll back

Stop, [back up the stopped server]({{< relref "/docs/guides/privacy" >}}) and save the old binary. Keep a separate protected copy of the matching master key. Replace only the executable at the same path using the corresponding `install -m 755` line above. Repeat diagnostics, start and check readiness. If rollback is necessary, stop and restore the old binary, configuration and matching pre-update storage and key, not an old binary against a newer database. To change executable or TOML paths, uninstall before reinstalling.

`uninstall` stops, disables and removes the managed unit only. It leaves the account, binary, configuration, token file and data. Protect those files even when the service is gone. For remote players, [configure HTTPS]({{< relref "/docs/deploy/https" >}}).
