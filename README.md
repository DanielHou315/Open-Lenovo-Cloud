# Open Lenovo Cloud

> **A Linux client for Lenovo Personal Cloud (联想个人云 / 联想家庭存储) NAS devices: two-way folder sync
> from a Docker container, replacing the Intel-only official Mac app.**

Private project. The official Mac client (v2.0.6, `com.lenovo.smartpan`) is x86_64 only and
unmaintained. This repo documents its protocol and builds a replacement that runs on a Linux server
and syncs the device's files to an ordinary folder. Other computers reach that folder over SMB.

**Status:** working prototype. `olc-sync` keeps the personal, public and group spaces of the NAS
in sync with a local folder, tested against a live device: see [docs/sync.md](docs/sync.md). Background is in
[docs/feasibility.md](docs/feasibility.md).

## What is known

- The NAS exposes a JSON-over-HTTP API at `/oneapi/...` covering files, photos, users and system
  settings. See [docs/protocol.md](docs/protocol.md).
- Login goes through a Lenovo ID token from Lenovo's cloud (`siot-nas.lenovo.com.cn`).
- Remote access used a proprietary VPN (MemeNet SDVN).
- The device also runs Samba, which works from Finder with no Lenovo software.

## Stopgap

The iPad app 联想家庭存储 (App Store id 1631105482) runs natively on M-series Macs.

## Layout

| Path | Contents |
| --- | --- |
| `cmd/olc-sync/`, `internal/` | Two-way sync client and the VPN and API code under it |
| `cmd/olc-vpn/` | VPN diagnostics: login, probe, TCP forwarding, TUN |
| `docs/` | Feasibility, protocol reference |
| `scripts/re/` | Reverse-engineering helpers for the original client |

## Reproducing the analysis

```sh
APP="/Applications/联想个人云.app/Contents/MacOS/smartfamily"
otool -tV -arch x86_64 "$APP" > /tmp/sf.dis
python3 -I scripts/re/objc_xref.py "$APP" /tmp/sf.dis > /tmp/xref.txt
```

## Acknowledgements

The Engineering Principles in `AGENTS.md` are adapted from
[Karpathy-inspired coding guidelines](https://github.com/forrestchang/andrej-karpathy-skills).

This project is not affiliated with Lenovo.
