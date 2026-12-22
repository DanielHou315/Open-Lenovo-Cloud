# Open Lenovo Cloud

[![CI](https://github.com/DanielHou315/Open-Lenovo-Cloud/actions/workflows/ci.yml/badge.svg)](https://github.com/DanielHou315/Open-Lenovo-Cloud/actions/workflows/ci.yml)

> **A Linux client for Lenovo Personal Cloud (联想个人云 / 联想家庭存储) NAS devices: two-way sync
> between the NAS and an ordinary local folder, running in Docker.**

Lenovo's own desktop client is an unmaintained, Intel-only Mac app, and there is no Linux client at
all. `olc-sync` signs in with a Lenovo account, connects to the NAS through Lenovo's remote-access
VPN, and keeps its files and a local folder in sync, both ways, like Nextcloud or Syncthing would.
The NAS does not need to be on the same network. Share the folder from the host over SMB, back it
up, or point a media server at it.

**Unofficial.** This project is not affiliated with or endorsed by Lenovo. It talks to the NAS and to
Lenovo's services through a protocol recovered from the original client, which may change without
notice. It is tested against one device. Use it at your own risk, and keep backups.

## Features

- **Two-way sync** of the personal space, the public space, group spaces, or single folders in them,
  each into its own subfolder. Changes made on either side while the other was offline are merged.
- **Safe deletions.** Files deleted locally go to the NAS's recycle bin. A large deletion is held back
  until you approve it. Edits on both sides keep both versions as a conflict copy.
- **`keep` mode** per space: files deleted or moved away locally stay on the NAS.
- **Resumable transfers** that are checked after download, over a slow or unreliable link.
- **A small CLI** to see what is going on and choose what to sync, with a health check for Docker and
  monitoring tools.
- **Runs locked down:** read-only container, no capabilities, no open ports, no root.

## Requirements

- A Linux host with Docker and Docker Compose.
- A Lenovo account with a Lenovo Personal Cloud NAS bound to it, and a browser to sign in once.
- Disk space for everything you sync: these are full copies.
- Patience for the first sync. Traffic goes through Lenovo's relay, at roughly 0.5 MB/s, so a few
  hundred GB take days. After that, only changes move.

## Quick start

```sh
git clone https://github.com/DanielHou315/Open-Lenovo-Cloud.git && cd Open-Lenovo-Cloud
cp .envrc.example .envrc            # set OLC_SYNC_DIR, the folder to sync into; then: direnv allow
mkdir -p "$OLC_SYNC_DIR" "${XDG_CONFIG_HOME:-$HOME/.config}/open-lenovo-cloud"
mkdir -p -m 700 "${XDG_DATA_HOME:-$HOME/.local/share}/open-lenovo-cloud"
docker compose build
docker compose run --rm olc-sync login      # sign in, then paste the address of the page you land on
docker compose up -d                        # starts with your personal space
docker exec olc-sync olc-sync spaces        # what else is on the NAS
docker exec olc-sync olc-sync add Public public
docker exec olc-sync olc-sync status
```

Without direnv, `source .envrc` before running `docker compose`. Full setup, settings and commands
are in [docs/sync.md](docs/sync.md).

## Everyday use

```sh
olc-sync status                     # what each space is doing, and what needs you
olc-sync spaces                     # what is on the NAS, and what is synced
olc-sync add <name> <NAS path>      # sync another space or folder; --keep for keep mode
olc-sync pause <name>               # and resume <name>
olc-sync remove <name>              # stop syncing; local files stay
olc-sync approve <id>               # allow a large deletion that status reports
olc-sync login                      # when status says "sign-in needed"
```

Run these in the container with `docker exec olc-sync olc-sync ...`. Changes take effect within
seconds, with no restart.

## Things to know

- **Two-way means deletions go both ways.** A file deleted on the NAS is deleted here, and a file
  deleted here goes to the NAS's recycle bin, for everyone who uses that space. Files replaced by a
  newer version from the NAS stay in `.olc-trash` for 30 days. **Group spaces have no
  recycle bin**: there, a deletion is permanent. Use `keep` mode where that is a concern.
- **Keep the data folder** (`~/.local/share/open-lenovo-cloud`). It holds your sign-in and a device
  identity. Every new identity uses up one of the account's limited device slots.
- **One Lenovo account** per data folder.
- **Changes on the NAS arrive within minutes,** not instantly: the NAS offers no change feed, so
  olc-sync looks every 5 minutes (configurable; large spaces less often), and renames in the public
  space can take up to 15 minutes. Local changes start syncing within seconds.

## Documentation

- [docs/sync.md](docs/sync.md): setup, settings, commands, behaviour, design and tests of `olc-sync`.
- [docs/protocol.md](docs/protocol.md): the NAS and Lenovo cloud API, as recovered from the original client.
- [docs/memenet-protocol.md](docs/memenet-protocol.md): the MemeNet VPN, byte by byte.
- [docs/feasibility.md](docs/feasibility.md): the original assessment that started the project.
- [SECURITY.md](SECURITY.md): reporting a vulnerability, and what never to post publicly.

`olc-vpn` (`cmd/olc-vpn/`) is a diagnostic tool for the VPN: sign-in, probing the NAS, and TCP or TUN
forwarding. Run `go run ./cmd/olc-vpn -h` for its options.

## Layout

| Path | Contents |
| --- | --- |
| `cmd/olc-sync/` | The sync service and its CLI |
| `cmd/olc-vpn/` | VPN diagnostics: login, probe, TCP forwarding, TUN |
| `internal/` | Sync engine (`syncer`), NAS file API (`oneapi`), VPN (`memenet`, `netstack`, `tun`), Lenovo sign-in (`lenovo`) |
| `docs/` | Usage, protocol reference, design |
| `scripts/` | A sign-in helper, and reverse-engineering helpers for the original client |

## Development

```sh
go vet ./... && go test -race ./...
docker compose build
```

Go 1.27 or newer. Without Go on the host, run the tests in the `golang:1.27` image. `AGENTS.md`
describes the conventions for contributions. When testing against a real NAS, always reuse one
data folder: each new device identity uses up a slot of the account.

## Reproducing the analysis

The protocol was recovered from the original Mac client (v2.0.6, `com.lenovo.smartpan`):

```sh
APP="/Applications/联想个人云.app/Contents/MacOS/smartfamily"
otool -tV -arch x86_64 "$APP" > /tmp/sf.dis
python3 -I scripts/re/objc_xref.py "$APP" /tmp/sf.dis > /tmp/xref.txt
```

## License

[MIT](LICENSE).

## Acknowledgements

The Engineering Principles in `AGENTS.md` are adapted from
[Karpathy-inspired coding guidelines](https://github.com/forrestchang/andrej-karpathy-skills).

This project is not affiliated with Lenovo.
