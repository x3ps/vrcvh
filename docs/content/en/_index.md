---
title: VRChat Video Helper
description: The adapter sends the video link to your server. VRCVH picks a compatible stream and returns a temporary link to the player in your world.
first: Plays in your browser,
second: but not in VRChat?
read: Read the docs
scope: An independent project. The adapter only works when VRChat calls its video resolver.
stages: [Video link, Your server, In-world screen]
story: Why I built VRCVH
features: What you can do
cards:
  - title: Choose a quality profile
    example: Try a lower resolution on a slow connection and check the result in AVPro or Unity.
    link: Tune playback
    path: /docs/guides/playback
  - title: Avoid a second download
    example: Pin a clip for movie night. VRCVH can reuse the saved copy if it still matches the request.
    link: Manage your library
    path: /docs/guides/library
  - title: Watch through your own server
    example: Keep playback on one PC or let friends connect over HTTPS without exposing server controls.
    link: Set up HTTPS
    path: /docs/deploy/https
  - title: Work from the terminal
    example: Check the queue with vrcvh queue and list saved videos with vrcvh ls.
    link: Browse commands
    path: /docs/reference/cli
limits: Before you start
note: Use only videos you have permission to watch. Not every world calls the resolver. DRM and SABR-only sources with no usable format are unsupported.
---

[VRCVideoCacher](https://github.com/EllyVR/VRCVideoCacher) gave me the idea. I wanted something lighter, with no extra window and just one configuration file. That’s how VRCVH started: a video server you can manage from the terminal.
