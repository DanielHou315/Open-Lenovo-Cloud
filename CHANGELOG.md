# Changelog

All notable changes to this project. The format follows [Keep a Changelog](https://keepachangelog.com/),
and versions follow [Semantic Versioning](https://semver.org/). Before 1.0.0, the CLI, `spaces.conf`
and the folder layout may still change between minor versions.

## [0.1.0] - 2026-12-22

The first public release: a working prototype, tested against one device.

### Added

- `olc-sync`, a Docker service that keeps a Lenovo Personal Cloud NAS and a local folder in two-way
  sync, through Lenovo's MemeNet VPN, from anywhere (#2).
  - Three-way comparison against a saved state, so changes made on either side while the other was
    offline are merged.
  - Local deletions go to the NAS's recycle bin; NAS deletions remove the local file. Large deletions
    wait for `olc-sync approve`. Edits on both sides keep a conflict copy.
  - Resumable uploads and downloads, checked after download; sync markers that stop a space whose
    folder went missing or was swapped.
  - `olc-sync login`, `status` (with `--check` for health checks), and a locked-down container.
- Personal, public and group spaces, or single folders in them, each synced into its own subfolder;
  `spaces` lists what the NAS offers, `pause` and `resume` switch a space off and on, and `keep` mode
  leaves the NAS copy alone when a file is deleted locally (#3).
- Progress and an estimate in `status` during long transfers (#4).
- A quick change check for the public space through the NAS's file index, listing several folders per
  request, and faster downloads (#5).
- The spaces live in `spaces.conf` in the XDG config folder; `olc-sync add` and `remove` change them,
  and the running sync applies changes within seconds (#8).
- `olc-vpn`, a diagnostic tool for the VPN: sign-in, probing the NAS, and TCP or TUN forwarding (#1).
- CI: gofmt, vet, race tests and a Docker build (#7).
- Documentation of the NAS API, the MemeNet protocol, setup and usage; MIT license; security policy
  (#10, #12).

### Fixed

- A run ends on time, so a long first sync stays healthy and other spaces get their turn (#4).
- Uploads go in requests of at most 1 MiB, one large file at a time, which the NAS handles reliably (#6).
- Renames on the NAS arrive within 15 minutes once a space has caught up, and olc-sync never makes a
  NAS folder implicitly, which the NAS would leave out of its index (#9).
- A flaky test (#11).

[0.1.0]: https://github.com/DanielHou315/Open-Lenovo-Cloud/releases/tag/v0.1.0
