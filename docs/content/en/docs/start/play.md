+++
title = "Test playback"
description = "Check a real world, first frame, sound and seeking."
weight = 40
+++

After [connecting VRChat]({{< relref "/docs/start/vrchat" >}}), use the actual game client, a world you trust and a short video you have permission to play. A successful HTTP request or an Editor preview does not test the whole path.

## Check the screen

1. Enter the **original video link** in the world’s player. Never paste the temporary playback URL into public chat: anyone holding it may be able to watch.
2. Wait for the first frame and sound. Seek forward and check that motion and audio resume together.
3. Wait **at least five seconds between new URLs**, even across different players. Try the same recorded clip in AVPro and Unity separately. For live streams use **AVPro**, not Unity. Check the delay and what a late joiner sees.
4. If you operate the server, run `vrcvh sessions` against the private API during playback. A matching session helps confirm the route. A direct MP4 may bypass the resolver entirely.

## If VRChat refuses the URL

[VRChat’s player documentation](https://creators.vrchat.com/worlds/udon/video-players/) explains `AccessDenied`: a host outside the allowlist can require **Allow Untrusted URLs**. Enabling this also lets worlds contact other hosts, potentially revealing your IP. Only opt in if you accept that risk; switch it off again after testing.

For `RateLimited`, wait before retrying. For `InvalidURL`, check the original address. For `PlayerError` or `Unknown`, [compare another clip and world]({{< relref "/docs/help/troubleshooting" >}}). If necessary, [restore the original resolver]({{< relref "/docs/guides/adapter" >}}).
