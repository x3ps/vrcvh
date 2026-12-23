---
title: Adapter maintenance
description: Check, update or repair the VRChat resolver and safely restore the original file.
weight: 10
---

**Close VRChat before changing `yt-dlp.exe`.** If you want the game’s resolver back, go straight to [Restore the original](#restore-the-original). For a new installation, follow [Connect VRChat]({{< relref "/docs/start/vrchat" >}}).

## Check the installation

Use the Windows account that installed the adapter, or the same Linux account and configuration directory you used for Steam/Proton. Run these commands in PowerShell or Bash with `vrcvh` on `PATH`. They manage local files; you don’t need a running server or a token.

```sh
vrcvh wrapper status vrchat
```

Check `target` against your game’s Tools directory. The `journal` path points to `vrcvh/wrapper/vrchat.json` under your user configuration directory. It records **one installation per user**, including file paths and SHA-256 checksums. `has_original` tells you whether the installer saved the previous resolver alongside the adapter as `yt-dlp.original.exe`.

Keep the journal, backup and adjacent `vrcvh.toml` intact. If `installed` is false but the adapter is still there, check the account and recover the matching journal from backup. Don’t install over it. If verification reports a changed file, see [Handle a conflict](#handle-a-conflict).

## Update or repair

Choose **update** for a new adapter version. Run the new [VRCVH binary]({{< relref "/docs/start/get" >}}); it contains the Windows adapter, even on Linux. Check the planned target and digest before running the second command.

```sh
vrcvh wrapper update vrchat --dry-run
vrcvh wrapper update vrchat
vrcvh wrapper status vrchat
```

An update keeps the original backup and client settings. To go back to a known adapter version, repeat the update with the trusted older VRCVH binary.

Choose **repair** if the unprotected adapter disappeared or the exact saved original is back in its place. Use the same VRCVH version that installed it, or specify the exact trusted adapter executable with `--source`.

```sh
vrcvh wrapper repair vrchat --dry-run
vrcvh wrapper repair vrchat
```

If the installer created `vrcvh.toml` and it is missing, add the original `--backend` or `--config` to **both** commands. The resulting bytes must match the journal. Restore a pre-existing file yourself from backup. To **change** servers or quality, save a separate copy of the [client configuration]({{< relref "/docs/reference/wrapper" >}}), uninstall, then install with the new settings. Don’t edit a tracked file in place.

After either operation check `installed`, then [test playback]({{< relref "/docs/start/play" >}}). A successful file check doesn’t test the connection.

## Protect against replacement

Protection is optional and can block game updates. Windows adds a rule denying writes and deletion on the adapter. Linux uses the immutable flag, which requires filesystem support and suitable privileges. A preview doesn’t set the flag or prove the OS will allow it. If protection fails, check status; don’t switch to a different user’s journal to force it.

```sh
vrcvh wrapper protect vrchat --dry-run
vrcvh wrapper protect vrchat
vrcvh wrapper status vrchat
```

Check that `protected` is `true`. Before allowing the game to replace the file, undo protection and uninstall the adapter.

```sh
vrcvh wrapper unprotect vrchat --dry-run
vrcvh wrapper unprotect vrchat
```

## Restore the original

Remove protection first if needed. Review `target` and `has_original` before committing:

```sh
vrcvh wrapper uninstall vrchat --dry-run
vrcvh wrapper uninstall vrchat
vrcvh wrapper status vrchat
```

Uninstall restores the verified backup or, if there was no original, removes just the adapter executable. It also removes the journal and only the client file it created. Expect `installed` to be false. If no resolver was saved, let the game restore its own tools. Restore your previous Steam launch options, remove the token from the game’s environment if no longer needed and restart Steam. The server and library are separate.

## Handle a conflict

`vrcvh wrapper uninstall vrchat --force` can remove **verified protection**, not overwrite an unknown resolver, backup or configuration. `unprotect` can still undo known protection if only the backup or configuration conflicts.

Stop changes, keep copies of the conflicting files and journal, and identify what replaced them. Restore only exact known files from a trusted backup, then repeat `status` and the preview. If you can’t verify them, don’t edit the journal, rename an unknown executable as the original or delete backups. Collect [safe diagnostic details]({{< relref "/docs/help/troubleshooting" >}}) instead.
