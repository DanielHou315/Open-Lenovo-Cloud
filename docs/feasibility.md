# Feasibility

Can a native Apple Silicon client replace 联想个人云 for macOS? Assessed 2026-12-15 from the app binary
(see [protocol.md](protocol.md)) and public sources. The device was not reachable during this pass,
so nothing here is verified against a live NAS yet.

## Why the original app is going away

Both binaries (`smartfamily`, `sdvnd`) are x86_64 only and run under Rosetta 2, which Apple has said
ends general support after macOS 27. The cloud service itself is still running: the product was
renamed 联想家庭存储 and its iOS app is still updated.

## Verdict

Feasible for LAN file access; uncertain for login without Lenovo's cloud and for remote access.

| Capability | Path | Risk |
| --- | --- | --- |
| Browse, upload, download, rename, move, delete, recycle, search | `/oneapi/file` JSON API, plain HTTP | Low: fully mapped |
| Photos, tags, shares, users, system status, Samba/DLNA settings | Rest of `/oneapi` | Low to medium |
| Login | Lenovo ID → `siot-nas` token → `/oneapi/user access` | **High**: depends on Lenovo's cloud and its web login |
| Finder access without any Lenovo dependency | Samba on the device (`smb://<device>`), password set via `/oneapi/user samba` | Low, once SMB is enabled |
| Remote (off-LAN) access | MemeNet tunnel (`sdvnd`) | **High**: proprietary protocol, root daemon; better replaced by a standard VPN at home |
| Root/SSH on the NAS | Reported via "remote assist" (unverified Bilibili cv18543429) | Unknown; would unlock everything else |

## Stopgap today

The iPad app 联想家庭存储 (App Store id 1631105482) runs natively on M-series Macs. Users report
crashes, but it keeps the device usable while this project is built.

## First things to verify on the home LAN

1. Device answers `POST /oneapi/sys {"method":"getversion"}` without a session.
2. Login with a fresh `access_token` works; then whether it still works with the NAS's internet
   blocked (tells us if login needs Lenovo's cloud).
3. SMB is enabled and reachable from Finder with a password set through the app.
4. Firmware arch (ARM or x86) and whether remote-assist SSH is available.

## Proposed approach

1. **Core library + CLI** (Swift package, no third-party dependencies): login, file list, download,
   upload. Proves the protocol against the device.
2. **Native SwiftUI app** on top of the library.
3. **Things the original lacks**: Finder integration (File Provider extension or SMB mount helper),
   folder sync/backup, a standard-VPN remote access guide instead of MemeNet.
4. **Cloud independence**: if login turns out to need Lenovo's cloud, fall back to SMB, and look at
   SSH/root to keep the device usable after a shutdown.
