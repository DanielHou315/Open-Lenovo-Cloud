# olc-sync: a synced folder for a Lenovo Personal Cloud NAS

`olc-sync` keeps a local folder and one Lenovo account's files in sync, in both directions, through
the MemeNet VPN. The folder is an ordinary one: share it over SMB from the host if you like.

## Setup

Copy the olc-sync part of `.envrc.example` into `.envrc`, adjust it, and run `direnv allow`.
`docker-compose.yml` reads the settings from there, so run `docker compose` in this folder. Without
direnv, run `source .envrc` first.

```sh
mkdir -p "$OLC_SYNC_DIR"
mkdir -p -m 700 "${XDG_DATA_HOME:-$HOME/.local/share}/open-lenovo-cloud"
mkdir -p "${XDG_CONFIG_HOME:-$HOME/.config}/open-lenovo-cloud"
docker compose build
docker compose run --rm olc-sync login        # sign in, then paste the address of the icon-only page you land on
docker compose up -d                          # syncs your personal space to start with
docker compose exec olc-sync olc-sync spaces  # what else there is; then add what you want
docker compose exec olc-sync olc-sync status
```

After changing a setting, run `docker compose up -d` again.

| Setting | Meaning | Default |
| --- | --- | --- |
| `OLC_SYNC_DIR` | The local folder. Every space gets a subfolder in it. | required |
| `OLC_INTERVAL` | How often to look for changes on the NAS. | `5m` |
| `OLC_UID`, `OLC_GID` | Owner of the local files. | `1000` |
| `TZ` | Time zone of the log and status times. | `UTC` |
| `XDG_DATA_HOME` | Its `open-lenovo-cloud` folder holds credentials and databases. | `~/.local/share` |
| `XDG_CONFIG_HOME` | Its `open-lenovo-cloud/spaces.conf` lists what to sync; see below. | `~/.config` |

That data folder contains `session.json` (credentials), one `sync.<name>.db` per space, and
`machine-id`. **Keep `machine-id`.** Every new one registers another device with the Lenovo account,
and after several the account refuses new ones (`ret=203`).

## Commands

Every command but `run` works on the files in the data and config folders, so it can be run in the
container or on the host. The running sync notices what they change within seconds.

**In the container**, from anywhere on the host:

```sh
docker exec olc-sync olc-sync status                # while the container runs
docker exec -it olc-sync olc-sync login             # -it for commands that ask something
docker compose run --rm olc-sync login              # while it is stopped; in this folder, with .envrc loaded
```

**On the host**, take the binary out of the container (or build it with
`CGO_ENABLED=0 go build ./cmd/olc-sync`), and run it as the user the container runs as (`OLC_UID`):

```sh
docker cp olc-sync:/usr/local/bin/olc-sync ~/.local/bin/
olc-sync status
```

It uses the same folders as `docker-compose.yml` by default: `$XDG_DATA_HOME/open-lenovo-cloud` and
`$XDG_CONFIG_HOME/open-lenovo-cloud`. Set `OLC_DATA_DIR` and `OLC_CONFIG_DIR` if they are elsewhere.
Copy the binary again after updating the container. `olc-sync run` refuses to start while the
container syncs, since both would use the same data folder.

Paths in messages from the container are its own: `/sync`, `/data`, `/config`.

| Command | Meaning |
| --- | --- |
| `status` | What every space is doing, what needs you, with progress and an estimate during transfers, and any problems. `--check` exits with an error if something needs attention; a long first sync counts as fine while it moves. |
| `spaces` | The folders on the NAS with their sizes, and which are synced. Refreshed on connecting, at most hourly. |
| `add <name> <NAS path> [--keep]` | Start syncing a NAS folder into the subfolder `name`. |
| `remove <name>` | Stop syncing a space. Its local files stay. |
| `pause <space>`, `resume <space>` | Switch one space off and on. Lasts across restarts. |
| `approve <id>` | Allow a large deletion that is being held back. |
| `fetch <space> [path]` | Download again what a `keep` space has on the NAS only. |
| `login` | Sign in, or sign in again. |
| `help` | All commands and files, in short. |

Common tasks:

```sh
olc-sync status                            # is everything fine, and what needs me?
olc-sync spaces                            # what is on the NAS, and what is synced
olc-sync add Films public/films --keep     # sync one more folder
olc-sync pause Public                      # stop one space for now; resume Public continues
olc-sync remove Films                      # stop syncing it; its local files stay
olc-sync approve <id>                      # after status reports a held-back deletion
olc-sync login                             # after status says "sign-in needed"
```

## Choosing what to sync

The NAS keeps your personal space, the public space and group spaces apart. `olc-sync spaces` lists
them. The ones to sync are in `spaces.conf`, one `name = NAS path` per line:

```
Me = /                      # the personal space
Films = public/films keep   # one folder of the public space
Family = group/<id>         # a group space
```

Change it with `olc-sync add` and `olc-sync remove`, or edit it by hand. The running sync notices
within seconds and starts again with the new spaces; a file it cannot read is shown by `status`, and
syncing goes on as before. The first start makes the file, from `OLC_SPACES` if an older setup set it.

Each becomes the subfolder `name`, with its own database, marker and deletion check.

- **These are full copies.** Check the size first.
- **Two-way is the default.** Deleting or moving away a file here also deletes it on the NAS, for
  everyone who uses that space.
- **`keep`** leaves the NAS copy alone when a file is deleted or moved away here, and does not download
  it again. Use it to take files over into another library. Everything else stays two-way: new files,
  edits and renames go both ways, and deletions on the NAS arrive here. If a kept file changes on the
  NAS, the new version is downloaded. Switching back to two-way does not delete what was kept.
- **Group spaces have no recycle bin on the NAS.** There, a deletion is for good. Consider `keep`.
- To stop syncing a space, pause it or remove it. Its local files stay. If you add the entry
  back, it continues where it was, and **catches up on deletions made meanwhile**.
- The local subfolder must be new or empty the first time, so that private files are never published.
- Everyone who can see a space also sees a small `.olc-sync` file in it.
- Large spaces take minutes to list, so they are checked less often than `OLC_INTERVAL`. The exception
  is `public` and folders in it; see below.

## What to expect

- Local changes start syncing within seconds. Changes on the NAS are found by listing it every
  `OLC_INTERVAL` (default 5 minutes), because the NAS offers no usable change feed.
- In `public`, a look at the NAS's file index takes seconds and shows whether a file was added,
  replaced or deleted. The space is listed in full only then, after this client changed something
  there, and at least every 15 minutes, or hourly while a backlog transfers. **Renames and moves on
  the NAS can take that long to arrive.** The index does not show them, nor anything in a folder that
  another client made together with its parent in one step: the NAS never indexes such a folder.
  olc-sync makes folders one at a time, and puts nothing into a folder the NAS does not have yet.
- **Deleting here** moves the NAS copy to its recycle bin.
- **Deleting on the NAS** deletes the local file for good. Restore it from the recycle bin on the NAS.
- **Replaced versions:** when an edit on the NAS replaces a local file, the old version goes to
  `.olc-trash` in the space's folder for 30 days. When an edit here replaces a file on the NAS, the old
  version there is not kept.
- **Edited on both sides:** the NAS version keeps the name, the local one becomes
  `name (conflict <time>).ext`, and both are synced. An edit beats a deletion.
- **Large deletions wait.** A run holds its deletions back until `olc-sync approve <id>` if they are all
  files, more than half of them (and at least five), or 500 or more. The rest keeps syncing.
- Not synced: links, `.DS_Store`, `Thumbs.db`, `desktop.ini`, and Office lock files (`~$*`, `.~lock.*`).
- Modification times set here are not kept on the NAS, which stamps files itself.

## "Stopped: sync marker missing or different"

Both sides carry a `.olc-sync` file with the same ID. If one is missing, the disk may not be mounted,
or the login may be for another account, and syncing would look like a mass deletion. Fix the cause.
To deliberately start over with an empty folder, stop the container and remove `sync.<name>.db*` from
the data folder; everything is then downloaded again, and nothing is deleted.

## How it works

Each run (`internal/syncer`):

1. checks both markers;
2. scans both sides completely, and gives up if any part cannot be read. NAS folders are listed several
   to a request. In `public` the last listing is reused while the file index is unchanged, for at most
   15 minutes, or an hour while work is waiting (like Syncthing's hourly full rescan);
3. compares them with the state of the last sync, kept in SQLite. This is what tells a new file from
   one deleted on the other side. `Plan` makes all decisions and does no I/O;
4. applies the changes, small files first and deletions last. Just before each step it checks that the
   file is still as scanned, and leaves it for the next run if not.

For slow and broken links: uploads go in chunks of up to 1 MiB, one large file at a time (the NAS stalls on larger requests and is slower with several at once), downloads go to
`.olc-tmp`, and both resume after a restart. A file appears under its name only when complete. After 10
minutes a run starts no new transfer, and a long one pauses, so that new changes get through. Small
files download six at a time, large ones three. A finished download is checked before it goes live:
a small one by the size and time that the NAS sent with it, one of 4 to 10 MiB against the NAS's
SHA-1 where it has one, like Syncthing's block hashes, and otherwise by asking the NAS again. Above
10 MiB the NAS's checksum is not the file's SHA-1 (it is the same however the file is uploaded, but
matches no known way of hashing it), so those files are checked by size and time only. Should the
NAS reject a file of 4 to 10 MiB, it is downloaded once more, and kept if both downloads agree and
the NAS says the file did not change.

NAS behaviour that the code depends on is listed at the top of `internal/oneapi/client.go`. Two limits
follow from it: an edit on the NAS that changes neither size nor timestamp goes unnoticed, and uploads
are checked by size only, because the NAS ignores checksums.

## Tests

```sh
go test -race ./...
OLC_TEST_SEEDS=1500 go test -run Randomised ./internal/syncer   # more random histories
```

`internal/syncer` runs against a fake NAS with the real one's quirks. `TestRandomised` edits both
sides over a failing connection and checks that they converge and no version is lost. Half of the runs use
`keep`, where it also checks that nothing is deleted on the NAS. The TUN test
skips itself without `CAP_NET_ADMIN` and `/dev/net/tun`.
