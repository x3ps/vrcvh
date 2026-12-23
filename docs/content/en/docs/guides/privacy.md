---
title: Privacy and backups
description: Limit what players can request, rotate the shared token and back up the server without losing its key.
weight: 40
---

**Only connect to an operator you trust.** The adapter sends the original link to that server. A world or another player may choose what your game asks it to open. Don’t submit personal links, signed URLs or account credentials. Don’t post the returned playback address either: anyone with that temporary link can try to use it.

## Separate viewing from administration

There is one shared `VRCVH_TOKEN`, not a separate account per viewer. Anyone with the token **and access to the private API** can control the queue, export or delete media and read or clear shared history. Keep management on loopback. For remote players expose only [HTTPS playback]({{< relref "/docs/deploy/https" >}}), not the private listener. Don’t log request URLs or authorization headers.

Keep the working directory outside the checkout, Nix store and public sync folders. Give only the server account access. Never put secrets in `config.toml`, game launch arguments, screenshots or shell history. A `token_env` setting names an environment variable; it doesn’t create a separate permission level.

## Reduce shared history

By default history is enabled for 90 days and IP recording is off. An issued playback link can create an event even if nobody watches the video. Events include time and source, and may refer to a library entry. Temporary cache mode does not turn recording off.

To stop recording new history, merge this table into the server’s `config.toml`, then [restart the server]({{< relref "/docs/start/server" >}}):

```toml
[history]
enabled = false
record_ip = false
```

This doesn’t clear previous events or stop aggregate resolve counting. From an authenticated Bash or PowerShell terminal, run `vrcvh history`, request a fresh test link, then check history again. To permanently remove **everyone’s** old events, use `vrcvh history clear --before 30d` for entries older than 30 days or `vrcvh history clear` for all entries. Neither removes media or copies in backups. Set `enabled = true` and restart to resume recording.

## Rotate a leaked token

1. If exposure is ongoing, take the public endpoint offline. Generate 32 random bytes as 64 hexadecimal characters in a password manager. The server accepts bearer tokens of 32–512 characters, not arbitrary passwords.
2. Stop the server. Replace `VRCVH_TOKEN` in its protected launch environment or [service configuration]({{< relref "/docs/deploy" >}}). Use [hidden input]({{< relref "/docs/start/server" >}}) for a manual launch. Don’t change `storage.key_file`.
3. Restart the server. The old token is no longer accepted, and old playback links are invalid. Run `vrcvh status` with the new token on the private connection. A client still using the old value should receive HTTP 401 there.
4. Distribute the replacement securely only to trusted clients. Update each CLI and [game environment]({{< relref "/docs/start/vrchat" >}}), fully restart Steam and VRChat, then request a new link. If the variable name hasn’t changed, no adapter reinstall is necessary. Restore public playback only after checking access.

Rotation affects **everyone**. It doesn’t erase downloads, revoke a site login or change a proxy password. If those secrets leaked too, revoke them with the relevant provider.

## Restrict server credentials

Prefer anonymous playback. A matching request can use the server’s account even when the viewer never sees its cookies. That includes links chosen by a world. Use a dedicated, minimally privileged account and a separate browser profile. **Never export your entire browser profile.** If you can’t trust everyone allowed to request matching links, leave cookies disabled.

For a server dedicated to one approved host, start with this example. Replace the sample host and service with your own. The rule allows that exact hostname; the default blocks other source URLs unless other rules permit them. Review existing [rules]({{< relref "/docs/reference/policies" >}}) first. A host restriction still allows different videos on that host.

```toml
[access]
default_action = "deny"

[cookies]
default = "none"

[profiles.screen]
service = "example.org"
kind = "file"
source = "secrets/screen.txt"

[[rules]]
name = "screen-only"
match.host = "media.example.org"
action = "allow"
cookies = "screen"
```

Use a private Netscape cookie file, at most 1 MiB, containing only cookies for that service with valid, unexpired credentials. The server checks service matching; an unavailable or expired selected profile can produce `credentials_required`, not a retry under a different account. Don’t fix this by broadening permissions.

If this source also requires an authenticated outbound proxy, define a separate table and add `proxy = "office"` **inside the existing `[[rules]]` entry**, alongside `cookies`. Replace the sample address.

```toml
[proxies.office]
type = "https"
address = "proxy.example.org:443"
secret_file = "secrets/office"
```

Put one `user:password` line (at most 4096 bytes before the line ending) in the private regular file, not in the address. Omit `secret_file` for an unauthenticated proxy. On Linux, as the server account, use `chmod 700 secrets` and `chmod 600 secrets/screen.txt secrets/office` for the files you created. On Windows, in **Properties → Security → Advanced**, make the server account the owner, disable inherited permissions and allow only that account access to the secret files.

Stop the server, run `vrcvh doctor`, then restart. Check `vrcvh inspect 'https://media.example.org/clip.mp4'` with your actual host for the expected `cookies`, `proxy` and `matches`. Check an unrelated host is denied. Only then add `--resolve` to the permitted request to test extraction. Static inspection alone doesn’t validate credentials.

To withdraw access, remove the rule and unused profile or proxy together, then restart. **Back up first:** changing a cookie file can invalidate copies tied to its previous contents. Removing the profile can retire even pinned and incomplete copies. A pin doesn’t override access checks.

## Back up and restore as a set

1. Stop the server completely. Copy `config.toml`, the entire `storage.data` directory (including `media.db` and any sidecars), and `storage.cache` together. Back up files used by external references under `storage.import_root` too. Temporary work files aren’t a substitute for the cache.
2. Store the matching **32-byte binary key** from `storage.key_file` (normally `secrets/master.key`) separately in protected backup storage. Secure any required cookie and proxy files separately too. Protect the backup itself: don’t assume the key encrypts the whole library.
3. Restore a matching snapshot into separate, private directories with the server stopped. Restore the exact key, file access and external paths **before** starting. Keep the original snapshot untouched. Run `vrcvh doctor`, start one server, and check `vrcvh status`, `vrcvh ls --variants` and a known ready file.

If you see `master key missing, insecure, invalid or does not match this database`, stop. Check the path, owner, permissions and snapshot pairing. **Don’t substitute the token, create a replacement key or delete the database.** If the key is lost, preserve the old files and use fresh, separate storage for a new server. See [configuration paths]({{< relref "/docs/reference/config" >}}).
