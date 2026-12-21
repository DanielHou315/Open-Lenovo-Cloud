# olc-sync: a synced folder for a Lenovo Personal Cloud NAS

`olc-sync` keeps one local folder and one Lenovo account's files in sync, in both directions, through
the MemeNet VPN. The folder is an ordinary one: share it over SMB from the host if you like.

## Setup

```sh
export OLC_SYNC_DIR=/path/to/folder           # or put it in .env next to docker-compose.yml
mkdir -p "$OLC_SYNC_DIR"
mkdir -p -m 700 "${XDG_DATA_HOME:-$HOME/.local/share}/open-lenovo-cloud"
docker compose build
docker compose run --rm olc-sync login        # sign in, then paste the address of the icon-only page you land on
docker compose up -d
docker compose exec olc-sync olc-sync status
```

The files belong to user 1000 unless `OLC_UID` and `OLC_GID` say otherwise.

`${XDG_DATA_HOME:-~/.local/share}/open-lenovo-cloud` holds the credentials (`session.json`), the sync
database and `machine-id`. **Keep `machine-id`.** Every new one registers another device with the
Lenovo account, and after several the account refuses new ones (`ret=203`).

## Shared spaces

By default only the personal space is synced. The public space and group spaces are separate folders on
the NAS, so name the ones you want in `OLC_SPACES`, as `local folder=NAS path`:

```sh
OLC_SPACES="public=public"                                    # the whole public space
OLC_SPACES="Films=public/films,Family=group/<id>"             # one folder of it, and a group space
```

Each becomes a subfolder of the synced folder, with its own database, marker and deletion check.

- **It is a full, two-way copy.** Check the size first, and remember that deleting a file here deletes
  it for everyone who uses that space.
- Everyone who can see the space also sees a small `.olc-sync` file in it.
- The local subfolder must be new or empty the first time, so that private files are never published.
- After removing an entry from `OLC_SPACES`, its local folder stays as it is and is no longer synced.
- Large spaces take minutes to list, so they are checked less often than `OLC_INTERVAL`.

## What to expect

- Local changes start syncing within seconds. Changes on the NAS are found by listing it every
  `OLC_INTERVAL` (default 5 minutes), because the NAS offers no usable change feed.
- **Deleted and replaced files are kept.** Deletions here go to the NAS recycle bin. Files deleted or
  replaced here by a change on the NAS go to `.olc-trash` in the folder, for 30 days. A version on the
  NAS that is replaced by an edit made here is not kept.
- **Edited on both sides:** the NAS version keeps the name, the local one becomes
  `name (conflict <time>).ext`, and both are synced. An edit beats a deletion.
- **Large deletions wait.** If a run would delete everything, or at least five files that make up more
  than half, it holds the deletions back until `olc-sync approve <id>`. The rest keeps syncing.
- Not synced: links, `.DS_Store`, `Thumbs.db`, `desktop.ini`, and Office lock files (`~$*`, `.~lock.*`).
- Modification times set here are not kept on the NAS, which stamps files itself.

## "Stopped: sync marker missing or different"

Both sides carry a `.olc-sync` file with the same ID. If one is missing, the disk may not be mounted,
or the login may be for another account, and syncing would look like a mass deletion. Fix the cause.
To deliberately start over with a different folder, stop the container and remove `sync.db*` from the
data folder; both sides are then merged, and nothing is deleted.

## How it works

Each run (`internal/syncer`):

1. checks both markers;
2. scans both sides completely, and gives up if any part cannot be read;
3. compares them with the state of the last sync, kept in SQLite. This is what tells a new file from
   one deleted on the other side. `Plan` makes all decisions and does no I/O;
4. applies the changes, small files first and deletions last. Just before each step it checks that the
   file is still as scanned, and leaves it for the next run if not.

For slow and broken links: uploads go in chunks sized to take about 20 seconds, downloads go to
`.olc-tmp`, and both resume after a restart. A file appears under its name only when complete. Long
transfers pause every 10 minutes so that other changes get through.

NAS behaviour that the code depends on is listed at the top of `internal/oneapi/client.go`. Two limits
follow from it: an edit on the NAS that changes neither size nor timestamp goes unnoticed, and uploads
are checked by size only, because the NAS ignores checksums.

## Tests

```sh
go test -race ./...
OLC_TEST_SEEDS=1500 go test -run Randomised ./internal/syncer   # more random histories
```

`internal/syncer` runs against a fake NAS with the real one's quirks. `TestRandomised` edits both
sides over a failing connection and checks that they converge and no version is lost. The TUN test
skips itself without `CAP_NET_ADMIN` and `/dev/net/tun`.
