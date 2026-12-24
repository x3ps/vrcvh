```toml
key = "spec-media"
kind = "spec"
area = "media"
state = "active"
version = "v-8863a2e5c671d48e"
seq = 15
base = "v-d2955f14ecc76a3f"
author = "agent"
human = false
adr = false
title = "Streaming and cache"
at = 2026-12-23
```

- Share bytes only within the same scope, never playback tickets. Schedule by stream. Temporary files must not become persistent videos. d-0016
- Network media is adapted to local resources. Persistent output passes ffprobe before it is marked ready. d-0006
- Hosted file tracks must prove ranges before random access; validate refreshed links with the same route. d-0011
- Start split AVPro and web VOD on demand when every track has an indexed playlist or proven file ranges. Do not wait for MP4 assembly. d-0021
- Game playback aims at the profile target (default 1080p, minimum 360p). Index compatible separate tracks without full assembly. Choose a safe fallback before issuing a stable ticket; keep a lower cache hit while trying an online improvement. d-0023
- Use bounded on-demand fragments for indexed game VOD: local HLS for AVPro, stable padded MP4 for long Unity playback by default. Validate each requested interval and revoke broken representations. d-0025
- Try one intermediate split quality above ready alternatives under shared game deadlines. Never retry a known bad shared audio track. d-0026
- Derive HLS durations from absolute boundaries in integer microseconds. Preserve track timestamps and AAC preroll; put the entry video sample first at seek points. d-0031 d-0032
- Prefer verified progressive or fully indexed HD for Unity, then lazy HD over compatible SD. Preserve video SAP information only when attributable. d-0033
- Prioritize actual HTTP jumps per viewer temporarily. Coalesce identical demands; cancel obsolete speculation, never replace requested bytes. d-0034
- Share strongly validated active input tracks across layouts with independent lifetimes, scoped credentials, exit and storage. d-0035
- Reuse bounded complete index windows and retry transient failures without joining bytes from different versions. d-0036
- Warm one to three lazy HLS segments in memory only after settled demand, within playback.ahead and at most 30 seconds. d-0037
- Coalesce game extraction briefly within one authorization and exit; recheck every decision. Probe tracks in parallel and preserve time for a pinned local copy. d-0038
- Join validated previews and promote blocked work on demand without charging bytes twice. d-0039
- Account open sources separately from outputs and retire unreachable partial variants. d-0041
- Permit verified short video-only intervals; preserve packet ownership and restrict SAP copying to matching clocks. d-0042
- Enforce probed dimensions and compare a second eligible HD layout before issuing Unity playback. d-0043
- Bound recovery per GET and charge native segment files independently of published outputs. d-0044
- Recheck measured outputs and retained candidates under the current resolve’s constraints. d-0046
- Validate generated tiers and keep their storage charged separately. d-0047
- Admit link renewals independently and distinguish missing proof from a conflicting validator. d-0048
- Assign AAC preroll using exact clock comparisons. d-0049
