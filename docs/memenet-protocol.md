# MemeNet SDVN Wire Protocol Specification

Recovered from `sdvnd` (`3.0.0.1931`, x86_64) and `smartfamily` (`2.0.6`) in 联想个人云.
This document specifies the exact wire protocol required to implement an open-source client in Go
(supporting both userspace TCP/SMB forwarding and full TUN mode on macOS and Linux).

## 1. Overview & Static Lenovo Parameters

MemeNet (CiferNet SDVN) separates control plane and data plane:

| Layer | Transport | Endpoint | Purpose |
| --- | --- | --- | --- |
| Auth Server (AS) | Plain TCP | `app.memenet.net:8100` | Account auth, device logon, gateway assignment, peer directory, push updates |
| Gateway (GW) | UDP | IP:port from AS `CNC_DEVICE` | Authenticated encrypted L2-over-UDP relay tunnel (sufficient for full VPN access) |
| Direct Link (DLK) | UDP | Peer WAN/LAN IP:port | Optional P2P UDP hole-punching + NIST P-224 (`secp224r1`) ECDH; falls back to GW |

Static client parameters passed by Lenovo's official client:

- `partner_id`: `PEMHF59RKYXDO9BMGAID`
- `app_id`: `MJHGN1TKP1FUB20JPCMZ`
- `as_host`: `app.memenet.net` (selected when `partner_id` does not start with `'C'` and is not a hardcoded partner override)
- `as_port`: `8100` (`0x1fa4`, TCP)
- `auth_uuid_salt`: `85D75FA3-D7D0-4BAE-9F14-3761D6881C32` (36 ASCII bytes, used in AS I1)
- `session_rc4_key`: `7a6015e84b1c539bb227817210397445` (16 bytes, used in AS R2 key derivation)

Account credentials (`memeUsername` as `account`, `memePassword` as `password`) come from Lenovo's
cloud OAuth endpoint (`GET https://siot-nas.lenovo.com.cn/api/v2/oauth/lenovo?code=<code>`).

---

## 2. AS TCP Framing (`communicationTCP`)

Every message on TCP port `8100` has a **16-byte header** followed by an optional payload:

```text
Offset  Size  Type       Field
0       1     uint8      version (= 0x03)
1       2     uint16 BE  cmd
3       2     uint16 BE  payload_len (plaintext byte length, 0..65535)
5       2     uint16 BE  ret_code (0 on requests; error code on responses)
7       4     uint32 BE  crc32 (IEEE 802.3 CRC-32 of plaintext payload; 0 if payload_len == 0)
11      5     bytes      reserved (0x00 * 5)
```

### Encryption (enabled after AS `R2` succeeds)

- Before `R2` completes: header and payload are sent in plaintext.
- After `R2` completes: TX and RX each maintain a **stateful AES-256-CBC** cipher (`CRijndael` with
  `reset_chain = false`, so the CBC IV chains continuously across blocks and messages within a
  direction).
  - The 16-byte header is encrypted/decrypted as 1 AES block.
  - If `payload_len > 0`, plaintext is **zero-padded** to a 16-byte boundary
    (`wire_len = (payload_len + 15) & ^15`) before encryption. On RX, read `wire_len` bytes,
    decrypt, truncate to `payload_len`, and verify `crc32`.

### AS Command IDs

| `cmd` | Direction | Payload | Meaning |
| --- | --- | --- | --- |
| `1` | C ↔ S | `ACMessage` (protobuf) | Auth Step 1 (`I1` / `R1`) |
| `2` | C ↔ S | `ACMessage` (protobuf) | Auth Step 2 (`I2` / `R2`) |
| `3` | C ↔ S | JSON | `CNC_DEVICE` device logon / registration |
| `4` | C → S | empty | Keepalive (`KA`) |
| `5` | C ↔ S | JSON | Get networks list |
| `6` | C ↔ S | JSON | Switch network |
| `9`, `11`, `12`, `15` | C ↔ S | JSON | Local info (`lanip`/`lanport`), pubinfo, servers/geo, logout |

---

## 3. Protobuf Schema (`sdvn.astoc`)

Used only during AS `I1`/`R1` (`cmd=1`) and `I2`/`R2` (`cmd=2`):

```protobuf
syntax = "proto2";
package sdvn.astoc;

enum AC_OP_TYPE {
  OP_AUTH         = 1;
  OP_KEY_EXCHANGE = 2;
}

message AccountAuthMessage {
  optional string account = 1;
  optional bytes  enc_rc  = 2; // 32 bytes: AES-256-CBC(key_pw, iv=pw_md5, R_c)
  optional bytes  hmac    = 3; // 20 bytes: HMAC-SHA1(key_pw, R_c || SHA1(account))
}

message SMSAuthMessage {
  optional string phone = 1;
  optional string code  = 2;
}

message DispatchMessage {
  optional int32 device_class = 1;
  optional int32 os_type      = 2;
}

message AuthMessage {
  optional int32              auth_mode     = 1; // 1 = account/password
  optional string             partner_id    = 2;
  optional string             app_id        = 3;
  optional bytes              nonce_r2      = 4; // 32 random bytes (R_2)
  optional bytes              sha1_rc4_r2   = 5; // 20 bytes: SHA1(RC4(MD5(auth_uuid_salt), R_2))
  optional AccountAuthMessage account_auth  = 6;
  optional SMSAuthMessage     sms_auth      = 7;
  optional DispatchMessage    dispatch      = 8;
}

message HostDefine {
  optional bool   is_domain = 1;
  optional bool   is_ipv4   = 2;
  optional bytes  host      = 3;
  optional int32  port      = 4; // wire value is htonl(port) when > 65535 (high 16 bits hold htons(port))
}

message AuthRetMessage {
  optional bytes      enc_rs        = 1; // 32 bytes: AES-256-CBC(key_pw, iv=pw_md5, R_s)
  optional bytes      hmac_rs       = 2; // 20 bytes: HMAC-SHA1(key_pw, R_s)
  optional HostDefine redirect_host = 3; // set when AS returns ret_code == 211 (0xd3)
}

message KeyExchangeMessage {
  optional bytes enc_nonce = 1; // 32 bytes
  optional bytes hmac      = 2; // 20 bytes
}

message ACMessage {
  optional AC_OP_TYPE         op_type = 1;
  optional AuthMessage        auth    = 2;
  optional AuthRetMessage     authret = 3;
  optional KeyExchangeMessage keyex   = 4;
}
```

---

## 4. AS Authentication Handshake

### Step 1 (`cmd = 1`: `I1` → `R1`)

1. Derive password key material:
   - If `hashed_password` is true (32 hex chars): `pw_md5 = hex_decode(lowercase(password))` (16 bytes).
   - Otherwise: `pw_md5 = MD5(password)` (16 bytes).
   - `key_pw = pw_md5 || MD5(pw_md5)` (32 bytes).
2. Generate two 32-byte random nonces: `R_c` and `R_2`.
3. Compute `AccountAuthMessage` fields:
   - `enc_rc = AES-256-CBC-Encrypt(key=key_pw, iv=pw_md5, plaintext=R_c)` (32 bytes).
   - `hmac = HMAC-SHA1(key=key_pw, data=R_c || SHA1(account))` (20 bytes).
4. Compute `AuthMessage` anti-replay fields:
   - `uuid_md5 = MD5("85D75FA3-D7D0-4BAE-9F14-3761D6881C32")` (16 bytes).
   - `sha1_rc4_r2 = SHA1(RC4(key=uuid_md5, data=R_2))` (20 bytes).
5. Send `ACMessage{op_type: 1, auth: ...}` with TCP header `cmd = 1`, `ret_code = 0`.
6. Read `R1` (`cmd = 1`):
   - If `ret_code == 0xd3` (211): server redirected; reconnect to `authret.redirect_host` and repeat Step 1.
   - If `ret_code != 0`: authentication error.
   - Decrypt `R_s = AES-256-CBC-Decrypt(key=key_pw, iv=pw_md5, ciphertext=authret.enc_rs)` (32 bytes).
   - Verify `HMAC-SHA1(key=key_pw, data=R_s) == authret.hmac_rs`.
   - Re-key the two stateful AES-256-CBC contexts (preserving each context's chaining IV from Step 1):
     - `tx_ctx = AES-256-CBC(key=R_s, iv=enc_rc[16:32])`
     - `rx_ctx = AES-256-CBC(key=R_c, iv=authret.enc_rs[16:32])`

### Step 2 (`cmd = 2`: `I2` → `R2`)

1. Encrypt `R_c` with `tx_ctx`: `enc_i2 = tx_ctx.Encrypt(R_c)` (32 bytes; `tx_ctx` IV becomes `enc_i2[16:32]`).
2. Compute `hmac_i2 = HMAC-SHA1(key=R_s, data=R_c)` (20 bytes).
3. Send `ACMessage{op_type: 2, keyex: {enc_nonce: enc_i2, hmac: hmac_i2}}` with `cmd = 2`.
4. Read `R2` (`cmd = 2`, `ret_code == 0`):
   - Decrypt `dec_r2 = rx_ctx.Decrypt(keyex.enc_nonce)` (32 bytes; `rx_ctx` IV becomes `keyex.enc_nonce[16:32]`).
   - Verify `dec_r2 == R_s`.
   - Verify `HMAC-SHA1(key=R_c, data=R_s) == keyex.hmac`.
5. Derive persistent AS TCP stream AES-256-CBC keys using `session_rc4_key = 7a6015e84b1c539bb227817210397445`:
   - **RX key & IV:**
     - `t_rx = RC4(session_rc4_key, R_s)` (32 bytes)
     - `as_rx_key = MD5(t_rx) || MD5(MD5(t_rx))` (32 bytes)
     - `as_rx_iv = rx_ctx.chain` (`keyex.enc_nonce[16:32]`, 16 bytes)
   - **TX key & IV:**
     - `t_tx = RC4(session_rc4_key, R_c)` (32 bytes)
     - `as_tx_key = MD5(t_tx) || MD5(MD5(t_tx))` (32 bytes)
     - `as_tx_iv = tx_ctx.chain` (`enc_i2[16:32]`, 16 bytes)
6. Enable AES-256-CBC encryption on both TX and RX of the AS TCP connection.

### Step 3: Device Logon (`cmd = 3`, encrypted JSON)

Send JSON with `cmd = 3`:
```json
{
  "machineId": "<stable-machine-id>",
  "osver": "macOS",
  "name": "<hostname>",
  "X64": true,
  "sgeo": 0,
  "devid": "<saved-devid-or-empty>",
  "deviceClass": 7143489,
  "auxAuthMode": 0,
  "auxAuthValue": "",
  "lang": "en",
  "version": "3.0.0.1931",
  "networkid": ""
}
```

Response (`cmd = 3`) JSON contains:
- `devid`, `userid`, `ticket`, `devdomain` (used in GW `I1`!)
- `gw`: gateway host/IP + UDP port
- `subnet`: `{ "net": "25.0.0.0", "mask": "...", "vip": "<client-vip>" }`
- `devices` / `smartnodes` / `gateways` (either inline or delivered via network switch / push messages)

Keep the AS TCP connection open and send empty `cmd = 4` (`KA`) heartbeats periodically.

---

## 5. Gateway (GW) UDP Protocol (`gatewayInterface`)

All UDP datagrams between client and Gateway share a single **9-byte inner header**:

```text
Offset  Size  Type       Field
0       2     uint16 BE  cmd
2       2     uint16 BE  payload_len (unpadded payload length)
4       1     uint8      ver_flags (low nibble = 0x04; normally 0x04)
5       4     uint32     dst_vip (IPv4 network byte order, or 0xFFFFFFFF if none)
9       N     bytes      payload (N = payload_len)
```

For commands `0x1f` (`CfgGet`), `0x20` (`BuildTunnel`), and `0x22`: if `9 + payload_len <= 21`,
zero-pad plaintext to 22 bytes (`0x16`) before encrypting.

### GW Command IDs

| `cmd` | Hex | Phase | Payload |
| --- | --- | --- | --- |
| `1` | `0x01` | Data plane | 14-byte Ethernet II header (`dst_mac[6]`, `src_mac[6]`, `ethertype=0x0800`) + raw IPv4 packet |
| `11` | `0x0b` | Handshake error | 4-byte BE error code |
| `14` | `0x0e` | `HELO` (C ↔ S) | 21-byte cipher/HMAC negotiation |
| `15` | `0x0f` | `R3` (S → C) | 52-byte encrypted status + HMAC |
| `24` | `0x18` | `I1` (C → S) | 148 bytes: `devdomain` (128B null-padded) + `SHA1(128B)` (20B) |
| `25` | `0x19` | `I2` (C → S) | 52 bytes: `AES-256-CBC(R_c_gw)` (32B) + `HMAC-SHA1(R_c_gw)` (20B) |
| `26` | `0x1a` | `I3` (C → S) | 52 bytes: `AES-256-CBC(R_s_gw)` (32B) + `HMAC-SHA1(R_s_gw)` (20B) |
| `27` | `0x1b` | `R1` (S → C) | 148 bytes: echoes `devdomain` + SHA1 |
| `28` | `0x1c` | `R2` (S → C) | 52 bytes: `AES-256-CBC(R_s_gw)` (32B) + `HMAC-SHA1(R_s_gw)` (20B) |
| `31` | `0x1f` | `CfgGet` (C ↔ S) | Request: empty; Response: zlib-compressed JSON (`vip`, `pisces`, routes) |
| `32` | `0x20` | `BuildTunnel` (C ↔ S) | Request: empty; activates tunnel forwarding |

### Encryption & HMAC (enabled on all packets AFTER `R3` succeeds)

Before `R3` completes (`HELO`, `I1`–`R3`), UDP datagrams are sent **unencrypted** (no SA attached).
After `R3` succeeds, a Security Association (SA) is created from the 32-byte `R_s_gw`:

```text
k1  = MD5(R_s_gw)    // 16 bytes
k2  = MD5(k1)        // 16 bytes
iv1 = MD5(k2)        // 16 bytes
iv2 = MD5(iv1)       // 16 bytes

enc_key = k1 || k2   // 32 bytes (RC4 uses first 16 bytes; AES-256-CBC uses all 32)
iv      = iv1 || iv2 // 32 bytes (AES-256-CBC uses first 16 bytes, reset fresh per packet!)
```

Cipher & HMAC selection (`algo_level` table):

| `algo_level` | `algo_type` | Cipher | `key_len` | `block_size` | `hmac_type` | HMAC | `hmac_len` |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `0` / `1` | `10` (`0x0a`) | None | 16 | 1 | `10` (`0x0a`) | Zeroes (none) | 16 |
| `2` (default) | `20` (`0x14`) | RC4 (fresh per packet) | 16 | 1 | `20` (`0x14`) | HMAC-MD5 | 16 |
| `3` | `50` (`0x32`) | AES-256-CBC (fresh IV per packet) | 32 | 16 | `30` (`0x1e`) | HMAC-SHA1 | 20 |

Wire format when SA is active:
1. Start with `raw = header[9] || payload[N]` (total `raw_len`).
2. Zero-pad to `padded_len = (raw_len + block_size - 1) & ~(block_size - 1)`; `pad_len = padded_len - raw_len`.
3. Encrypt `buf[0:padded_len]` in-place (`RC4(enc_key[:16])` or `AES-256-CBC(enc_key[:32], iv[:16])`).
4. Append 1 byte: `pad_len`.
5. Compute `tag = HMAC(key=enc_key[:key_len], data=buf[0 : padded_len+1])` (`16` or `20` bytes) and append `tag`.
6. On RX: verify `tag` over `pkt[0 : len-hmac_len]`, strip `hmac_len + 1` bytes, decrypt, parse 9-byte header, slice `payload = plain[9 : 9+payload_len]`.

### GW Handshake Sequence

1. **`HELO` (`cmd = 0x0e`, 21 bytes):**
   - Map `algo_type` → wire code (`10→11`, `20→10`, `50→12`) and `hmac_type` → wire code (`10→3`, `20→2`, `30→1`).
   - Send 21 bytes (all integers **big-endian**):
     - `[0:4]` = `uint32 BE(0x69)` (`00 00 00 69`)
     - `[4:8]` = `uint32 BE(algo_wire)`
     - `[8:12]` = `uint32 BE(0x0c)` (`00 00 00 0c`)
     - `[12:16]` = `uint32 BE(hmac_wire)`
     - `[16:21]` = `00 00 00 00 01`
   - Receive `cmd = 0x0e` ack.
2. **`I1` / `R1` (`cmd = 0x18` / `0x1b`, 148 bytes):**
   - `buf[0:128]` = `devdomain` (copied with `strncpy(..., 127)`, zero-padded to 128 bytes).
   - `buf[128:148]` = `SHA1(buf[0:128])`.
   - Receive `R1` (`cmd = 0x1b`) and verify `buf[0:128]` matches `devdomain`.
3. **`I2` / `R2` (`cmd = 0x19` / `0x1c`, 52 bytes):**
   - Derive password keys from `password`:
     - `p0 = pw_md5` (16B), `p1 = MD5(p0)` (16B) → `gw_pw_key = p0 || p1` (32B).
     - `iv0 = MD5(p0)` (16B), `iv1 = MD5(iv0)` (16B) → `gw_pw_iv = iv0` (first 16B).
   - Generate 32 random bytes `R_c_gw`.
   - Send `AES-256-CBC-Encrypt(key=gw_pw_key, iv=gw_pw_iv, R_c_gw)` (32B) || `HMAC-SHA1(key=gw_pw_key, data=R_c_gw)` (20B).
   - Receive `R2` (`cmd = 0x1c`, 52B):
     - Decrypt `R_s_gw = AES-256-CBC-Decrypt(key=R_c_gw, iv=MD5(R_c_gw), R2[0:32])` (32B).
     - Verify `HMAC-SHA1(key=gw_pw_key, data=R_s_gw) == R2[32:52]`.
4. **`I3` / `R3` (`cmd = 0x1a` / `0x0f`, 52 bytes):**
   - Send `AES-256-CBC-Encrypt(key=gw_pw_key, iv=gw_pw_iv, R_s_gw)` (32B) || `HMAC-SHA1(key=gw_pw_key, data=R_s_gw)` (20B).
   - Receive `R3` (`cmd = 0x0f`, 52B):
     - Derive `k_r3 = MD5(gw_pw_key) || MD5(MD5(gw_pw_key))` (32B), `iv_r3 = MD5(k_r3[:16])` (16B).
     - Decrypt `plain = AES-256-CBC-Decrypt(key=k_r3, iv=iv_r3, R3[0:32])`.
     - Verify `HMAC-SHA1(key=gw_pw_key, data=plain) == R3[32:52]`.
     - Verify `uint32(plain[0:4]) == 0`.
   - Activate GW SA using `R_s_gw`.
5. **`CfgGet` (`cmd = 0x1f`, cipher-only — no `pad_len`/HMAC trailer yet):**
   - Send empty payload (`cmd = 0x1f`, padded to 22 bytes before encryption).
   - Receive 10-byte metadata: `[total_len:4 BE][meta:4 BE][chunk_size:2 BE]`.
   - For `idx = 0, 1, ...`, send `cmd = 0x1f` with 4-byte `uint32 BE(idx)` and append `resp[4:]` until `len(resp[4:]) < chunk_size` or `total_len` bytes are received; skip the 4-byte BE uncompressed-length prefix and zlib-decompress → XML config (`<pisces><vip ip="..." mask="..."/>...</pisces>`).
6. **`BuildTunnel` (`cmd = 0x20`, cipher-only):**
   - Send empty payload (`cmd = 0x20`, padded to 22 bytes before encryption).
   - Receive `cmd = 0x20` ack. Enable `pad_len` + HMAC trailer on the GW SA (`sdvnd` flag `0x958 = 1`). Tunnel is now established!

### Data Plane (`cmd = 0x01`, encrypted)

- **TX (IPv4 packet → GW):**
  - Wrap raw IPv4 packet in 14-byte Ethernet II header: `dst_mac = 00:00:00:00:00:00`, `src_mac = <client virtual MAC>`, `ethertype = 0x0800`.
  - Pack 9-byte GW header (`cmd = 1`, `payload_len = 14 + len(ipv4)`, `ver = 4`, `dst_vip = ipv4.dst`), encrypt + HMAC via GW SA, send UDP to Gateway.
- **RX (GW → IPv4 packet):**
  - Verify HMAC + decrypt via GW SA, verify `cmd == 1`.
  - Strip 14-byte Ethernet header (check `ethertype == 0x0800` for IPv4; respond to `0x0806` ARP if needed) and deliver the raw IPv4 packet to either:
    - **Userspace TCP/IP stack** (`gvisor` netstack) for rootless TCP/SMB/HTTP port forwarding, OR
    - **Kernel TUN interface** (`utun` on macOS, `/dev/net/tun` on Linux) for full system-wide VPN access.

---

## 6. Live-Verified NAS Services Over MemeNet VPN

Probed against the live NAS over the MemeNet tunnel (Gateway relay, `dlt=false`):

| Port | Protocol / Service | Live Verification Result | Forwarding Notes |
| --- | --- | --- | --- |
| `445` | **SMB / Samba** | **Verified**: SMB 3.0 (`dialect=0x0300`, `status=0x00000000`, 8 MB max read/write) works both directly and through local TCP port forwarding (`127.0.0.1:<port> → <nas-vip>:445`) | Primary file-access target (`smb://127.0.0.1:<port>`) |
| `548` | **AFP (Netatalk 3.1.8)** | **Verified**: `DSIGetStatus` responds (`AFP 2.2`–`3.4`, `DHX2`) | Optional macOS AFP / Time Machine forwarding |
| `80` | **HTTP (nginx)** | **Verified**: serves `/oneapi/...` (JSON NAS API), `/qbt/api/v2/...` (qBittorrent `v4.1.5` Web API), and `/jsonrpc` (Aria2 RPC proxy) | Forwardable as a single local HTTP port |
| `8200` | **MiniDLNA 1.2.1** | **Verified**: serves status page `/` and UPnP XML `/rootDesc.xml` (NAS kernel: `4.15.0-52-generic`) | HTTP media index / streams over TCP `:8200` (SSDP discovery requires LAN/TUN multicast) |
| `139` | NetBIOS-SSN | Open TCP | Legacy SMB fallback; not needed for SMB 3.0 |
| `53` | DNS | Open TCP | Internal NAS/SDVN DNS |

---

## 7. Lenovo Cloud OAuth & Token Refresh (Credential Provisioning)

MemeNet credentials (`MEMENET_ACCOUNT` / `MEMENET_PASSWORD`) are **not** the user's Lenovo ID
phone/email/password. They are provisioned by Lenovo's cloud center (`https://siot-nas.lenovo.com.cn/oneserver`)
after a Lenovo Passport OAuth login:

1. **Browser login (Lenovo Passport):**
   ```text
   https://passport.lenovo.com/wauthen5/gateway?lenovoid.action=uilogin&lenovoid.realm=com.lenovo.smartpan&lenovoid.cb=https://lestore.lenovo.com/favicon.ico
   ```
   Passport's WAF requires a trusted `*.lenovo.com` callback origin (rejecting `127.0.0.1` /
   arbitrary URLs). Using `https://lestore.lenovo.com/favicon.ico` (a static `image/x-icon` on
   the same origin as `smartfamily`'s `/callback/smartpan`) avoids the SPA's JS redirect to
   `/404`, leaving `?lenovoid.wust=<WUST>` intact in the browser address bar to paste into
   `olc-vpn -mode login`.

2. **Code exchange (returns tokens + MemeNet credentials):**
   - `GET https://siot-nas.lenovo.com.cn/oneserver/api/v2/oauth/lenovo`
   - Query parameters:
     - `code`: `<WUST>`
     - `appid`: `140CP9LHLEYDHMFH`
     - `nonce`: random 6-digit integer (`100000`–`109999`)
     - `uuid`: client device UUID
     - `sign`: lowercase hex `SHA256(nonce + "#onespace@" + appid + "." + appkey)`, where `appkey = 7333AF78E8DB675F`
   - Response JSON (`result: true`):
     - `data.access_token`, `data.refresh_token`, `data.at_expired`
     - `data.memenet.nickname` → `MEMENET_ACCOUNT`
     - `data.memenet.password` → `MEMENET_PASSWORD`
     - `data.devices` → bound NAS device list

3. **Token refresh (auto-rotation):**
   - `POST https://siot-nas.lenovo.com.cn/oneserver/api/v1/user/refresh/token`
   - `Content-Type: application/x-www-form-urlencoded`, body: `token=<refresh_token>`
   - Rotates `access_token` and `refresh_token`. Note that MemeNet credentials are only returned
     by `/api/v2/oauth/lenovo` (not by token refresh) and remain valid across normal VPN sessions.

4. **Bound device list:**
   - `GET https://siot-nas.lenovo.com.cn/oneserver/api/v1/user/devices?token=<access_token>`


## Data plane notes (live-verified)

- **Report local info or the peer stays silent.** After the gateway tunnel is up, `sdvnd` sends AS `cmd=9` with JSON `{"lanip": "<local IPv4>", "lanport": <local UDP port>}`. Until this is sent, the gateway forwards our packets but the NAS never answers. After it, the AS pushes `cmd=7` (peer online) and TCP flows.
- **Frames.** Each `cmd=1` frame carries an Ethernet II frame. The destination MAC is the gateway MAC learned with an ARP request (it looks like `00:ff:<gateway vip bytes>`). The 9-byte GW header `dstVIP` is `255.255.255.255` for routed traffic.
- **ICMP redirects.** The gateway may answer with ICMP type 5 pointing at a peer gateway. Traffic still flows through our own gateway; the redirect can be ignored.
- **Finding the NAS.** Its virtual IP arrives only in the AS `cmd=7` push: `{"status":"online","vip":...,"device":{"id","domain","name"}}`.
- **Device limit.** Each new `machineId` registers a device. After several, `cmd=3` returned `ret=203`; reusing an earlier `machineId` worked at once.
- **Gateway list.** `SwitchNetwork` returns `gateways[]` with `vnet`/`vmask` (a /14 per gateway); a client is assigned a VIP inside its gateway's range.
