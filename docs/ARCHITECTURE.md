# Architecture

One engine, one interface, a thin shell per platform.

```
            ui/index.html  (shared interface)
                  │  tState / tSend / tReceive ... (JS functions)
   ┌──────────────┼───────────────────────────┐
 Windows        Linux / macOS               Android
 WebView2       browser app window          WebView
 binds Go       HTTP API (internal/httpui)  HTTP API + JS interface
   └──────────────┴──────────────┬────────────┘
                              core/  (engine)
```

| Layer | Where | Role |
|---|---|---|
| Engine | [`core/`](../core/) | Everything about transfers; no UI or OS code besides storage |
| HTTP bridge | [`internal/httpui/`](../internal/httpui/) | `POST /api/<name>` with a random token and cookie, only on `127.0.0.1`; serves `ui/` |
| Windows shell | [`cmd/pibu/main_windows.go`](../cmd/pibu/main_windows.go) | WebView2 window, native dialogs, tray, drag-and-drop paths, clipboard, taskbar flash |
| Linux/macOS shell | [`cmd/pibu/main_other.go`](../cmd/pibu/main_other.go) | Starts the HTTP bridge, opens a Chromium "app" window (or the default browser), native pickers via zenity/kdialog/osascript, exits when idle |
| Android shell | [`android/`](../android/), [`bridge/`](../bridge/) | Kotlin activity + WebView, SAF/MediaStore storage, foreground service, local Wi-Fi network |

## Connecting

1. **Same network**: the receiver broadcasts `TOBU?` on UDP 47790 (plus a unicast sweep of its /24); the sender answers with its TCP port (47800–47809). Manual `ip:port` is also accepted.
2. **Internet** (if the first step finds nothing, see [`core/p2p.go`](../core/p2p.go)):
   - each side collects the addresses it can be reached on, **best first**: a port the router opened for us (UPnP, [`core/portmap.go`](../core/portmap.go)), the public address STUN sees, global IPv6, the address the system really uses to reach the internet, then the rest. The list is capped at 14 and the order matters: PCs with many virtual adapters (VPNs, Hyper-V, WSL, docker) used to push the public address out of the list, which made the connection fail (reproduced in the NAT lab, see below);
   - the code is stretched with PBKDF2-HMAC-SHA256 (300k iterations) into a mailbox topic and an AES-GCM key; encrypted address lists are exchanged through a public ntfy topic. Both sides keep one **streaming** request open (`/topic/json`), so the other side's addresses arrive the moment they are published and the server's rate limit is not used up; where streaming does not work they poll instead;
   - the sender sends small UDP packets to the guest's addresses (hole punching) as soon as the guest announces itself, the guest dials QUIC in rounds for up to 30 s (a round that is dropped by a NAT that has not opened yet is simply repeated); the QUIC stream is then used like a TCP connection;
   - when it fails the error says why: *mailbox unreachable*, *sender not found*, or *found but no direct path* (with a hint when our own NAT is symmetric).

Settings → Transfers → **Check connection** ([`core/netcheck.go`](../core/netcheck.go)) shows the same picture to the user: mailbox reachable, UDP out, NAT type (open / cone / symmetric, from comparing what two STUN servers see), provider-level NAT (CGNAT), IPv6, UPnP, and a verdict in plain words.

## Security

- Code: 8 characters from a 31-letter alphabet (~39.6 bits). After 5 wrong handshakes the sender stops accepting new connections.
- Handshake ([`core/core.go`](../core/core.go) `handshake`): PAKE on the code (`schollz/pake`, SIEC curve) in both directions, then HMAC key confirmation; the receiver proves first, so a wrong guess reveals nothing.
- Session keys: HKDF-SHA256 from the PAKE key, one key per direction, AES-256-GCM with counter nonces. Frames cannot be reordered, replayed or truncated unnoticed.
- QUIC's TLS uses an unauthenticated self-signed certificate on purpose: authenticity comes from the code-based handshake inside the stream.
- The mailbox and STUN servers see IP addresses and timing, never code, keys or files.
- Received paths are sanitised (no `..`, drive letters, reserved names); files are written as `name.part` and renamed when complete.

## Wire protocol

Stream of frames: `uint32 length` + AES-GCM ciphertext of `type byte || payload`.

| Type | Name | Payload |
|---|---|---|
| 1 | manifest | JSON: sender name, avatar, files `[{p, s}]`, total |
| 2 | reply | JSON: `ok`, receiver name, avatar |
| 3 | data | file bytes (≤ 1 MiB), files in manifest order |
| 4 / 5 | done / ack | – |
| 6 | control | `P` pause, `R` resume, `C` cancel, `T` speed test |
| 7 / 8 | ping / pong | 8-byte timestamp |
| 9 | error | text |
| 10 / 11 | test data / end | speed test stream |
| 12 | progress | 8-byte count received (sender shows this, not bytes it wrote) |
| 13 | hello | friend pairing: JSON device id, name, avatar |
| 14 | friend | friend pairing: `Y` accepted / `N` declined |
| 15 | copied | a text that came with a code was copied by the receiver |

Flow: handshake → manifest → reply (accept/decline) → data… → done → ack. Pause is a shared flag: either side may set it, both display it. On cancel the receiver chooses to keep or delete what it already has.

## Friends and messages

Everything below is built on the code mechanism; there is still no account and no server of our own.

**Friendship = a 32 byte secret.** Adding a friend is a normal code session (one side shows a code, the other types it). After the PAKE handshake both sides send `hello` (frame 13: device id, name, avatar), the host decides (`ask` / `auto` / `off` in settings) and answers with frame 14 (`Y`/`N`). The shared secret is `HKDF(PAKE session key, "pibu friend secret")`, so it never crosses the wire. It is stored in `pibu.friends.json` (mode 0600) next to the settings.

**Connecting to a friend** uses the same PAKE handshake with a password derived from the secret, so each side proves it knows it:

- *Same network:* the friend listens on TCP `47810-47819`. The first message is a selector `nonce || HMAC(secret, nonce)[:8]` (random every time, so connections cannot be linked); the listener tries each friend's secret.
- *Internet:* the initiator hosts a QUIC rendezvous exactly like a code session (code = `HMAC(secret, "link" || id)`), and "knocks" on the friendship mailbox. The friend sees the knock and joins.

**Presence ("online").**

- *Network:* a UDP beacon (port `47791`, every 6 s, plus a subnet sweep every 30 s) carries `nonce, port` and one 8-byte HMAC tag per friend. Only that friend can recognise it; strangers see random bytes. Friends marked "hide" get no tag.
- *Internet:* each friendship has a private ntfy topic derived from the secret, with AES-GCM encrypted notes (`q` ask, `a` answer, `k` knock). One poll covers all friends (`/topic1,topic2,.../json`). Friends are asked only while the friend list or a chat is on screen, and only if not already seen on the network, to stay within the public ntfy rate limit. A different server can be set in Settings → Friends.
- *Leaving.* Friends are told at once when we stop being visible: closing the app, switching "show that I am online" off, hiding from one friend, or a phone going to the background without "stay online". The network gets a `PBX1` packet (same layout as a beacon), the internet an `x` note. Presence notes are ordered by the time written in them (`T`), so a late goodbye cannot undo a newer "here I am".
- *The public mailbox has a small budget* (ntfy.sh allows a few hundred messages a day per address), so presence is built to use almost none: an `a` when we come online, an `x` when we leave, and `q`/`a` only while somebody looks at the friend list (a friend that does not answer within 10 s is shown offline). There is no periodic heartbeat; a presence from a note counts for five minutes. A friend who has just appeared is answered once, so both sides see each other. When the server refuses a message (HTTP 429) the friends screen says so and points to Settings → Friends, where an own ntfy server can be entered.
- *Invisible mode* (`showOnline=false`): no beacons, no answers, no questions. You see friends who are visible on your network, nothing more.

**Messages.**
**Connections are kept.** Opening a connection over the internet costs a few mailbox messages and about three seconds, so a connection that has just carried a message stays open for three minutes and the next messages (and edits, deletions) use it (about 30 ms through two NATs in the lab). The receiving side keeps reading manifests on it; files always get a connection of their own.

**Removing a friend** tells the friend: a `u` note in the mailbox (instant if they listen) and an `op: unfriend` message, repeated whenever the friend shows up, until one gets through (the friend answers `v`). The entry stays in the file, hidden and marked `gone`, until then (at most 30 days). A removed friend who tries to talk to us is told too and removes us in return.

**A text that came with a code** reports back: the receiver sends frame 15 (`copied`) when the Copy button is pressed or the text is copied, and the sender's row goes from "connected" to "delivered" to "copied". A text is a manifest with `kind: "text"`, `text` and an `id`; the receiver stores it, answers with a normal `reply`, and the sender marks it sent. The id removes duplicates after a lost reply. If the friend is not reachable the message stays `queued` and is delivered when the friend comes online (or with Retry). Files to a friend reuse the whole transfer flow: the friend gets the usual offer (or none if "auto-accept" is on for that friend). A text sent with a plain code (no friend) is shown as a block on the receiving device and goes nowhere else: no history, no entry in the friends list, no name of the sender. A code can carry files and a text together (`manifest.text` next to `files`); the receiver sees and can copy the text while the files are still being offered.

**History** lives in `pibu.chats.json` (0600), only while "Keep message history" is on, trimmed to 1000 entries / 8 MB and by age.

**Code map.** [`core/friends.go`](../core/friends.go) hub, presence, connect, delivery; [`core/pair.go`](../core/pair.go) adding friends; [`core/chat.go`](../core/chat.go) history; [`core/api.go`](../core/api.go) the single `tApi(name, jsonArgs)` entry point the interface uses for all of it.

**Android.** `AndroidManifest.xml` registers `SEND` / `SEND_MULTIPLE`. `MainActivity.handleShare` puts shared files into the send list and keeps shared text for the page, which collects it with `PibuAndroid.takeShare()`. With "Stay online in background" the foreground service keeps running so friends see the phone online.

## Storage abstraction

[`core/fs.go`](../core/fs.go) defines `FS` (list, open, create sink, unique names). The desktop uses plain paths; Android implements it in Kotlin ([`StorageImpl.kt`](../android/app/src/main/java/dev/pcdomdev/pibu/StorageImpl.kt)) over SAF (picked files, optional download folder) and MediaStore (`Download/PIBU`) and hands file descriptors to Go through [`bridge/`](../bridge/).

## Interface bridge

The interface calls functions named `tState`, `tSend`, `tReceive`, `tPause` … and `tApi(name, jsonArgs)` for friends and messages. On Windows they are bound directly; elsewhere [`ui/index.html`](../ui/index.html) turns them into `fetch('/api/<name>')`. Android adds a `PibuAndroid` JavaScript object for pickers, clipboard and the Wi-Fi network. The interface polls `tState` (200 ms during a transfer, slower when idle) and renders only when the state changed.

## NAT test lab

`scripts/natlab.sh` builds two "homes" behind NAT routers (network namespaces + iptables, drops unsolicited input like a real router) with a fake internet in between (a STUN server and a mailbox look-alike). Needs root, `iproute2`, `iptables`, the test binary (`go test -c -o /tmp/lab/core.test ./core`) and the small STUN + mailbox server in [`scripts/natlab-server`](../scripts/natlab-server) (`cd scripts/natlab-server && go build -o /tmp/lab/labsrv .`). `natlab.sh cone cone 10` runs a transfer with normal NATs and ten virtual adapters on the sender; `RA=fhost RB=fguest TST='TestLabFriends$' natlab.sh cone cone` runs friends (pairing, online status, message) across two NATs. Results of the last run: normal NAT on both sides connects in about 3 s with 10 virtual adapters present, friends pair in about 3 s, see each other at once and a message takes about 3 s; with a symmetric NAT on one side the direct connection is refused, as expected without UPnP.

## Known limits

- Friends over the internet need the same kind of NAT as code sessions, and the public ntfy server limits how often it can be asked (about 12 requests a minute per address): plan for a handful of friends, or run your own ntfy and enter its address in Settings.
- A friend can only be reached while their app runs (Windows: also from the tray; Android: with "Stay online in background"; Linux/macOS: while the window is open).
- Removing a friend deletes your copy of the secret; the other device keeps its entry (it simply shows you offline).
- No resume after an interrupted transfer.
- No native window on Linux/macOS (Chromium app window); no tray there.
- iOS is not supported.
