# Lenovo Personal Cloud protocol

What the original macOS client (联想个人云 2.0.6, `com.lenovo.smartpan`, x86_64 only) speaks, recovered
from its binary. Unverified against a live device unless marked **verified**.

## Pieces

| Piece | Where | Role |
| --- | --- | --- |
| Account cloud | `https://siot-nas.lenovo.com.cn` | Lenovo ID login, device list, token refresh, sharing, invites |
| Lenovo ID | `https://passport.lenovo.com/wauthen5/...`, realm `com.lenovo.smartpan` | Web login; callback `https://lestore.lenovo.com/callback/smartpan` carries the code |
| Device API | `http://<device>/oneapi/...` (plain HTTP, port 80) | Everything on the NAS: files, users, system, apps |
| Remote tunnel | `sdvnd` daemon, MemeNet SDVN by CiferNet (`app.memenet.net`) | `utun` VPN that gives the NAS a virtual IP when off-LAN |
| Samba, DLNA, qBittorrent | on the device | Standard services; qBittorrent Web API under `/qbt/api/v2/` |

## Login flow

1. Lenovo ID web login in a WebView; the redirect to the `lestore` callback carries a `code`.
2. `GET siot-nas/api/v2/oauth/lenovo?code=<code>` returns `access_token`, `refresh_token`, user info,
   and MemeNet credentials (`memeUsername`, `memePassword`).
3. `GET siot-nas/api/v1/user/devices?...` lists bound devices: `sn`, `devicemac`, LAN `deviceIP`,
   tunnel `vip`, `domain` (`<id>.lenovo.com.cn`), `model`, `sysVersion`.
4. `POST http://<device>/oneapi/user` `{"method":"access","params":{"token":"<access_token>"}}`
   returns a device `session` plus `user`, `username`, `uid`, `admin`. Error `-40001` = token not
   accepted.
5. Refresh with `siot-nas/api/v1/user/refresh/token`.

**Open question:** does the device check the token against Lenovo's cloud, or validate it locally? No
password login to `/oneapi` exists in the client. If the cloud goes away, step 4 may stop working;
Samba is then the fallback.

## Device API

Every call is `POST /oneapi/<module>` with a JSON body:

```json
{"method": "list", "session": "<session>", "params": {"path": "/", "page": 0, "num": 100}}
```

Responses are `{"result": true, "data": {...}}` or `{"result": false, "error": {"code": ..., "msg": ...}}`.
Sub-commands sit in `params.cmd` (e.g. `method: "manage"`, `cmd: "rename"`).

Downloads and previews are plain GETs:
`GET /oneapi/file/download?path=<path>&session=<session>&action=download&client=ios` (`action=open`
streams for preview). Uploads go to `/oneapi/file/upload` (v1: `/oneapi/v1/file/upload`) in chunks
with `pid offset name todir size overwrite md5 cttime`. **Verified:** only v1 resumes. Send the first chunk
with an empty `pid`; the reply assigns one for the rest. See `internal/oneapi/client.go` for the pitfalls. Live events: `GET /oneapi/event/sub` as
`text/event-stream`.

Two generations coexist: `/oneapi/<module>` and `/oneapi/v1/<module>`. Feature flags come from
`/oneapi/v1/sys {"method":"feature"}`; version from `/oneapi/sys {"method":"getversion"}`.

Path roots seen: `/sata/storagedisk`, `/sata/usbdisk`, `/sata/download`, plus per-user spaces,
`.recycle`, `.SafeBox`, `.Share`.

### Modules and methods

Methods with `cmd` list the commands. Param names are as the client sends them.

| Endpoint | method (cmd) | params |
| --- | --- | --- |
| `/oneapi/user` | `access` | `token` |
| | `list` | `type` (`all`) |
| | `add`, `delete`, `admin` | `username`, `password` |
| | `space` | `username`, quota |
| | `samba` | `alisname`, `password` — sets the user's SMB password |
| | `clear` | |
| `/oneapi/file` | `list` | `path`, `show_hidden`, `order` (`name_asc`…`time_desc`), `ftype`, `page`, `num` |
| | `listdb`, `recent`, `searchdb` | `ftype` (`pic`,`doc`,`pdf`,…), `area`, `pattern`, `month` |
| | `manage` (`mkdir`, `rename`, `copy`, `move`, `delete`, `deleteshift`, `encrypt`, `decrypt`, `extract`, `share`, `attributes`) | `path`, `todir`, `newname`, `password`, `touser` |
| | `recycle` (`restore`, `clean`) | `path`, `area` |
| | `tags` / `tag` (`list`, `create`, `update`, `delete`, `add`, `remove`, `files`) | `id`, `name`, `color`, `path` |
| | `timeline`, `locations`, `location` | photo timeline and places |
| `/oneapi/v1/file` | `info` | `path`, `id` |
| | `star`, `share`, `safebox`, `shortcutdir`, `typedir`, `redundant`, `operation`, `media_filter` | see client catalog |
| `/oneapi/v1/file/task` | list/`manage` | `types`, `area`, `pid` — background copy/move tasks |
| `/oneapi/v1/smartkit` | `person`, `thing`, `memory`, `addr`, `status` | AI photo albums |
| `/oneapi/sys` | `getversion`, `hdsmart`, `hdinfo`, `upgrade`, `install`, `reboot`, `halt`, `mysql`, `usbmount` | |
| `/oneapi/v1/sys` | `feature`, `stat`, `sn`, `hdinfo`, `hdgroup`, `raidsync`, `disktest`, `led`, `switchAutoUpgrade` | |
| `/oneapi/net`, `/oneapi/v1/net` | `infowire`, `ifconfig`, `getwire`, `setwire` | `iface` |
| `/oneapi/v1/user` | `fperm`, `group_space` (`cmd`: `list`, `add`, `del`, `add_member`, …) | **Verified:** `list` returns each group's `name` and `path` |
| `/oneapi/v1/app/samba` | `conf` | `guest`, `visiable`, `dirs` |
| `/oneapi/v1/app/dlna` | `conf`, `rescan` | `path` |
| `/oneapi/v1/app/download` | `auth`, `scan` | offline (BT) download permissions |
| `/oneapi/app` | `list`, `stat`, `delete` | `pack` |
| `/oneapi/standby`, `/oneapi/v1/hd` | sleep schedule, disk spin-down | |
| `/oneapi/backup` | `contacts` | |
| `/oneapi/camera` | `mi` | Xiaomi camera recording |
| `/oneapi/app/netdisk/baidu` | `register`, `upload`, `download`, `list`, `manage` | Baidu Netdisk sync |

## LAN discovery

The client broadcasts on UDP (`UdpScanDeviceTask`, CocoaAsyncSocket) to find devices; the port and
payload are not yet recovered. The cloud device list also carries the LAN IP.

## Remote access (MemeNet)

`sdvnd` is a root daemon (`/Library/LaunchDaemons/net.memenet.sdvn.service.plist`, config
`/etc/sdvn/service.cfg`, encrypted). The app talks to it over the Unix socket
`/tmp/6EFA2413-E2BF-4CD1-B89C-24DF9E9623F2.sock` and logs in with the MemeNet credentials from the
cloud. It opens a `utun` interface; the NAS is then reachable at its `vip` with the same HTTP API.
Protocol between `sdvnd` and the MemeNet servers is protobuf (`sdvn.astoc.*`, `sdvn.dautoreg.*`).

## How this was recovered

`strings`, `otool -tV`, and a small Mach-O parser that maps each Objective-C method to the CFStrings
and selectors it references (chained-fixup pointers decoded by hand). The Swift parts (cloud API in
`ONENetworkServerManager.swift`) are only known from their path strings so far.
