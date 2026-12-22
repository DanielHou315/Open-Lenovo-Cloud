# Feasibility

> **Historical.** This is the assessment that started the project, when the plan was a native Mac
> app. The project became `olc-sync`, a Linux sync service: see [sync.md](sync.md). The protocol
> findings here still hold.

Can a native Apple Silicon client replace 联想个人云 for macOS? Assessed 2026-12-15 from the app binary
(see [protocol.md](protocol.md)) and public sources, then confirmed the same day against the live
device over the remote tunnel (see [Live verification](#live-verification)).

## Why the original app is going away

Both binaries (`smartfamily`, `sdvnd`) are x86_64 only and run under Rosetta 2, which Apple has said
ends general support after macOS 27. The cloud service itself is still running: the product was
renamed 联想家庭存储 and its iOS app is still updated.

## Verdict

Feasible. The `/oneapi` file API works over both LAN and the remote tunnel. The one real dependency
is login, which needs Lenovo's cloud.

| Capability | Path | Status |
| --- | --- | --- |
| Browse, upload, download, rename, move, delete, recycle, search | `/oneapi/file` JSON API, plain HTTP | **Verified** over remote tunnel (`list` returned real data) |
| Photos, tags, shares, users, system status, Samba/DLNA settings | Rest of `/oneapi` | Mapped; not yet exercised |
| Login | Lenovo ID → `siot-nas` token → `/oneapi/user access` | **Depends on Lenovo's cloud**: the app re-auths at login (stored access token was expired, yet a fresh session worked) |
| Finder access without any Lenovo dependency | Samba on the device (`smb://<device>`), password set via `/oneapi/user samba` | Reported on; not yet tested |
| Remote (off-LAN) access | MemeNet tunnel (`sdvnd`) | **Verified**: see below |
| Root/SSH on the NAS | Reported via "remote assist" (unverified Bilibili cv18543429) | Unknown; would unlock Plan C |

## Live verification

2026-12-15, Mac on a different network from the NAS:

1. Rosetta 2 installed; a replacement `/Library/LaunchDaemons/net.memenet.sdvn.service.plist` runs
   `sdvnd`. The daemon came up and created its control socket.
2. The original app logged in (Lenovo ID) and `sdvnd` built the tunnel: a new `utun` interface with a
   MemeNet address, routing the whole `25.0.0.0/8` MemeNet range. The device got a virtual IP.
3. `POST http://<vip>/oneapi/sys {"method":"getversion"}` → `{"result":false, -40001 Invalid session}`
   (reachable, needs a session).
4. `POST http://<vip>/oneapi/file {"method":"list","session":<s>,...}` → `{"result":true,...}` with a
   real directory listing. Round-trip ~360 ms (China).

So a native client can drive the NAS remotely through the same tunnel while `sdvnd` runs.

## Stopgap today

The iPad app 联想家庭存储 (App Store id 1631105482) runs natively on M-series Macs. Users report
crashes, but it keeps the device usable while this project is built.

## Still to verify (needs the Mac on the home LAN, or SSH)

1. Whether login still works with the NAS's internet blocked (confirms the cloud dependency).
2. SMB enabled and reachable from Finder with a password set through the app.
3. Firmware arch (ARM or x86) and whether remote-assist SSH is available (the gate for Plan C).

## Remote access plan

The device's Lenovo domain (`<id>.lenovo.com.cn`) does not resolve publicly; remote access exists
only through MemeNet. Chosen path:

- **A — Revive MemeNet (done, stopgap).** The original app never installs its daemon; it only runs
  `launchctl load` on `/Library/LaunchDaemons/net.memenet.sdvn.service.plist`, which a lost installer
  had provided. `sdvnd` takes `[-h|--help] [-v|--version] [-d|--daemon]`, so a plist that runs it with
  `RunAtLoad`/`KeepAlive` is enough. Needs Rosetta 2 (not installed by default on macOS 27). Verified
  working above. Lasts until Rosetta is removed (expected after macOS 28).
- **C — Tailscale on the NAS (durable, next).** Over the revived tunnel, get SSH/root on the NAS
  (remote-assist route, unverified) and run Tailscale there (userspace/`tun`-less mode if the box has
  no `/dev/net/tun`). Then remote access needs neither Rosetta, Lenovo's cloud, nor MemeNet, and is
  faster. Risk: a firmware update may revert it.
- **D — VPN on the router at the NAS's site (fallback).** A router that speaks WireGuard/Tailscale, or a cheap
  travel router (e.g. GL.iNet) plugged in once. No NAS root needed.

## Proposed approach

1. **Core library + CLI** (Swift package, no third-party dependencies): login, file list, download,
   upload. Proves the protocol against the device.
2. **Native SwiftUI app** on top of the library.
3. **Things the original lacks**: Finder integration (File Provider extension or SMB mount helper),
   folder sync/backup, a standard-VPN remote access guide instead of MemeNet.
4. **Cloud independence**: if login turns out to need Lenovo's cloud, fall back to SMB, and look at
   SSH/root to keep the device usable after a shutdown.
