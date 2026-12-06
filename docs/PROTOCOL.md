# Bellion Share signaling protocol v0

JSON text messages over a WebSocket at `wss://<host>/ws`. Every message has a
`"t"` field. Max message size 64 KB; more than 50 messages/s (burst 100) closes the
connection. The server pings every 30 s. Message types and fields are defined in
`internal/proto`; unknown fields are ignored, so newer fields are optional and
older clients and servers keep working.

## Entering a room (first message on a connection)

| Client sends | Fields |
|---|---|
| `create` | `password` (empty for an open room, else 4-128 chars), `name` (1-64 chars, no `#`), `idKey` (base64 Ed25519 public key, <=128 chars), `idProof`, `idTime`, `client`, `e2ee`, `channel` |
| `join` | `room` (code, any case, dashes/spaces ignored), `password`, `name`, `idKey`, `idProof`, `idTime`, `client` |
| `resume` | `room`, `peerId`, `resume` (token from `welcome`) |

- `idProof` and `idTime` (optional): proof of possession of `idKey`. `idTime`
  is the client's unix time in seconds (accepted within ±5 minutes), and
  `idProof` is a base64 Ed25519 signature (`identity.Key.Sign` with purpose
  `blite-seat-v1`) over `host\0type\0room\0idTime\0idKey` (`host` is the
  lowercased server `host[:port]` with default ports `:80`/`:443` omitted;
  `room` is the normalized room code, or `""` for a plain `create`). Seats
  without a valid proof still join normally, but cannot reclaim ownership in
  the return window or match a hosted room's `owners` list.

- `client` (optional) describes the build: `{platform, appVersion, build,
  buildDate, osVersion}`. The server compares `build` against its minimum
  builds, and peers see it as a label like `0.1.0 (84) windows`.
- `e2ee`: the room's media is encrypted end to end (see below).
- `channel`: ties the new room to a Discord voice channel ID, so others in
  that channel can find it (`GET /v1/channel/{id}`). Refused with
  `channel_busy` while another room holds the channel, and with
  `not_in_channel` unless the create carries a valid identity proof for an
  install linked to Discord whose user the server's bot sees in that
  channel.
- A hosted relay (`blite -host`) also sends `room` (a fixed code, so its link
  survives restarts), `hostKey` (the server's `BLITE_HOST_KEY`) and `owners`
  (identity keys that take ownership from the relay while one of them is in the
  room). If that room exists, `create` joins it instead.

Reply: `welcome` or `error {code}`. `welcome` carries:

| Field | Meaning |
|---|---|
| `v` | protocol version (0) |
| `room`, `peerId`, `resume` | the room code, our peer ID, our resume token |
| `iceServers[]` | STUN/TURN servers (`{urls, username, credential}`) |
| `peers[]` | the OTHER members `{peerId, name, idKey, client, build}` in join order |
| `owner` | the owner's peer ID (`""` = none online) |
| `e2ee` | members encrypt media end to end |
| `plan` | the current relay plan (see Relays), if any |
| `relayQueue`, `relayPaused`, `relayWaiting` | the relay queue for builds that only know one relay |
| `updateRecommended` | our build is below the server's recommended build: we are in, but should tell the user to update |

A dropped connection keeps its slot for 60 s; `resume` reattaches it. After that
the peer is removed and others get `peer-left`. A room that has become empty
survives 5 minutes, so people who all dropped out can come back on the same
link; then it is deleted. There is no way to list rooms. A server run with
`BLITE_STATE_FILE` keeps its rooms across a restart: members who were
connected then have 60 s from the restart to `resume`.

### Checking whether a room exists

Before entering a room, a client may send `probe {room, password}` to check
whether a recent room still lives without joining it. Reply: `probe-result
{exists}` (or `error {code: "rate_limited"}`).

- Authenticated by the room password: a wrong password and a missing room both
  answer `probe-result {exists: false}` and count toward the same per-IP and
  per-room failure limits as a failed `join` (no enumeration oracle).
- Probes never create rooms, seat a peer, or touch room state (such as the
  5-minute empty-room grace timer).
- Servers from before `probe` reply `error {code: "bad_request"}`.

## In a room

| Direction | Message |
|---|---|
| client -> server | `signal {to, data}`: `data` is routed only within the room (see Peer messages) |
| server -> client | `signal {from, data}` |
| server -> client | `peer-joined {peerId, name, idKey, client, build}` |
| server -> client | `peer-left {peerId}` |
| client -> server | `rename {name}`: change our display name |
| server -> client | `peer-renamed {peerId, name}` |
| client -> server | `sharing {on}`: whether we are sharing video now (reported to linked users in the room's Discord channel) |
| client -> server | `relay-volunteer {on}`: join (`true`) or leave the relay queue |
| client -> server | `caps {upKbps, upSource, cpuFree, reach, uptime, direct}`: what we could do as a relay (`upSource`: `passive`, measured, or `declared`, our upload limit, sent only when below what was measured); `direct`: we understand `plan.direct` |
| client -> server | `relay-avoid {relay}`: don't home us on that relay while another is there (its video didn't match the source's fingerprints) |
| client -> server | `speedtest {}`: a volunteer asks for an upload speed test |
| server -> client | `speedtest {token}`: the test is granted: upload to `POST /v1/speedtest` with the token within a minute (refused with `bad_request` if we don't volunteer, `rate_limited` within 10 minutes of the last one) |
| server -> client | `plan {epoch, relays, home, queue, paused, direct}`: the relay plan, whenever it changes |
| server -> client | `topology {queue, paused, waiting}`: the relay queue, for builds below 56 instead of `plan` |
| server -> client | `owner {peerId}`: the owner changed (`""` = none online) |
| client -> server | `transfer {peerId}` (owner only): make another member the owner |
| client -> server | `kick {peerId, ban}` (owner only): remove a member; `ban` also bars its identity key and its network address (IPv4 address, or IPv6 /64) while the room lives; the owner and the host are never barred |
| server -> client | `kicked {by, ban}`: we were removed (by the owner's name); the server then closes the connection |
| client -> server | `encrypt` (owner only): turn on end-to-end encryption for the room; nothing turns it off |
| server -> client | `encrypted`: the room is encrypted end to end from now on |
| client -> server | `leave {reason}`: removes the peer immediately |

Negotiation: the newcomer sends offers to every peer it connects to (perfect
negotiation, newcomer impolite).

### Ownership

The creator owns the room. An owner who leaves hands over at once, to the
earliest-joined online member. An owner whose connection drops, or who sends
`leave {reason: "update"}` to restart into a new build (in-call update), keeps
the room for 2 minutes: resuming, or rejoining with the same identity key,
takes it back. In a hosted relay's room, ownership goes to the earliest-joined
member listed in `owners`, else to the relay.

### Relays

Members volunteer with `relay-volunteer`; nobody may volunteer while a member
runs a build below 31 (`relay_unsupported`), and while a relay is active such
builds can't join (`update_required`). The server turns the queue and the
members' `caps` into a `plan`: `relays` (up to 4, all connected to each other),
`home` (every member's relay; a relay maps to itself) and `queue` (every
volunteer, in order). Everyone else connects only to its home relay. No relays
means full mesh. Only a measured upload can make a relay serve more than the
default: the server's speed test or a `passive` one, whichever is higher; a
`declared` one can only make it serve fewer, and the server caps both at
1 Gbit/s. A member that sent `relay-avoid` is homed on another relay, and a
volunteer is added if every relay is one it avoids; it is never homed on an
avoided relay again while another is there. When every relay is one it
avoids, `direct` maps it to the sharers (members who sent `sharing {on:
true}`) it also connects to directly and takes their video from: each sharer
with upload to spare by its measured upload (70% of it, 4.5 Mbit/s per
stream it already sends), between members whose `caps` say `direct`. Sharers
without spare upload stay on the relay (the viewer keeps its warning).
`epoch` grows with every change. While a member runs a build
below 56, the room uses one relay (the queue's head) and pauses relay mode
above 5 people (`paused`: everyone meshes).

## Peer messages

`signal.data` is opaque to the server. Clients send a JSON object with any of:

| Field | Meaning |
|---|---|
| `sdp`, `sig` | a session description, and the sender's identity-key signature over its DTLS fingerprints (peers refuse a connection whose signature doesn't verify) |
| `ice` | an ICE candidate |
| `maxLayer`, `origin` | the best layer the receiver wants (0 high, 1 low, 2 none); with `origin`, sent to a relay, for that member's relayed video |
| `slots` | from a relay: which origin's video each media slot carries (`""` = free) |
| `bye` | the sender closes this connection, which the plan no longer wants |
| `resize {origin, maxHeight, cap}` | viewer to provider: ask for a rendition no taller than `maxHeight` (`0` lifts a cap) |
| `resizeReply {origin, ok, height}` | provider to viewer: the answer, or (`ok: false`) a granted rendition was dropped |
| `sending {origin, height, top, congested}` | provider to viewer: what it sends now; `top` is the origin's full height, `0` when the origin stopped sharing |
| `kx {pub, sig}` | end-to-end encryption: the sender's exchange key, signed by its identity key |
| `key {sealed}` | end-to-end encryption: the sender's media key, sealed to the recipient's exchange key |
| `prints {batch, sig}` or `prints {sealed}` | the sender's video fingerprints, every 2 s, to the members that get its video through a relay: `batch` is `{room, from, to, samples: [{ts, h}]}` (capture time in ms, 64-bit difference hash of a 9x8 grayscale downscale), `sig` the sender's identity-key signature over `"bshare-prints\0"` + `batch`; in encrypted rooms both sealed to the recipient's exchange key. Members ignore batches that don't verify, aren't for them, or (in encrypted rooms) aren't sealed |

With `e2ee` on, each member encrypts what it sends with its own sender key and
hands that key to every other member in `key`, sealed to the exchange key they
announced in `kx`. When a member leaves, everyone makes a new sender key. Relays
forward encrypted media unchanged. Encrypted rooms refuse builds below 72
(`update_required`).

A room is encrypted or not for its whole life, with one exception: the owner
may turn a plain room's encryption on (`encrypt`), never off. The server
refuses while a member's build is below 72 (`e2ee_unsupported`, with their
peer IDs in `peers`), otherwise it sets the room's `e2ee` for good and sends
`encrypted` to everyone. Members then exchange keys as on joining, and each
encrypts what it sends once it holds every member's exchange key (plus a
second for the keys to arrive). Meanwhile a sender's plain media still plays,
until its first encrypted frame arrives or 30 s have passed. A client that has
seen a room encrypted refuses a later `welcome` (resume or rejoin) that says
it isn't, and leaves.

## Error codes

| Code | Meaning |
|---|---|
| `bad_password` | wrong password |
| `no_room` | no such room |
| `room_full` | only if the operator set `BLITE_MAX_PEERS` |
| `rate_limited` | 5 failed joins or probes per IP, or 20 per room, in 10 min; 10 creates per IP in 10 min |
| `bad_request` | malformed or unknown message |
| `no_peer` | signal/transfer/kick target not in the room or disconnected |
| `resume_failed` | the slot or token is gone |
| `update_required` | the client's build is below the server's minimum, or too old for this room (relay mode, end-to-end encryption) |
| `relay_unsupported` | a member's build can't do relay mode, so nobody may volunteer |
| `not_owner` | only the owner may transfer, kick or encrypt |
| `e2ee_unsupported` | members' builds can't encrypt end to end, so the room can't be encrypted; `peers` lists them |
| `channel_busy` | another room is already tied to that Discord channel |
| `not_in_channel` | `channel` given, but the creator's install isn't linked to Discord, or the bot doesn't see that user in the channel |
| `banned` | the owner banned this identity, or this network address, from the room |

## HTTP endpoints

- `GET /j/{code}`: the share-link landing page.
- `GET /v1/channel/{id}`: the room tied to a Discord voice channel, as
  `{room, open}` (`open`: no password needed); 404 if none. Rate limited
  per IP. Who is in the room goes only to linked users in that channel, on
  the follow socket.
- `GET /v1/discord/follow`: the app's Discord follow socket (WebSocket,
  authenticated by a signature from its identity key). The server sends
  `state` with the linked Discord name, the voice channel and, as `room`
  (`{room, open, people, sharers, members}`), the session tied to it; the
  app may send `refresh`, `link`, `linkCode` and `unlink`.
- Linking Discord: the app sends `link {codeChallenge, port}`
  (`codeChallenge` = base64url SHA-256 of a secret verifier, `port` = its
  local UI port) and opens the Discord URL it gets back. Discord sends the
  browser to `GET /v1/discord/linked`, which sends it on to
  `http://127.0.0.1:<port>/discord-done?state=...&code=...`. The app sends
  `linkCode {state, code, verifier}`; only then does the server exchange the
  code and link the install. A state works once. Apps that send `link`
  without a challenge get `update_required`.
- `POST /v1/discord/token`: exchanges a Discord authorization code
  (`{"code": ...}`) or refresh token (`{"refresh": ...}`) with the server's
  Discord app secret, so the secret never ships in the app. Only older apps,
  which read the voice channel from the Discord app on the same computer,
  use it; current apps use the follow socket. Only when the operator
  configured a Discord app.
- `POST /v1/report`: client log reports, only when the operator set
  `BLITE_REPORT_DIR`.
- `POST /v1/speedtest`: a relay volunteer's upload speed test, with
  `Authorization: Bearer <token>` from `speedtest {token}` (one use). The
  client streams random bytes for 4 s; the server times what arrives after
  the first 0.5 s, reads at most 64 MB or 6 s, records the rate on the member
  for the planner and answers `{"kbps": N}`. A body that arrives in under
  1.5 s (buffered by a proxy) isn't a measurement (400). One test per member
  and per address (IPv6: per /64) every 10 minutes (429), 4 at once (503,
  `Retry-After`); its own limits, apart from the others. Proxies in front
  must pass the body through as it arrives.
- `GET /healthz`.

## Share links

`https://<host>/j/<CODE>#<password>` (no `#` part for an open room). The landing
page hands the link to the app as `blite://join/<CODE>#<password>`; the app
also handles `bshare://join/<CODE>#<password>`. The password stays in the URL
fragment, so the join page and HTTP logs never see it; the page doesn't check
whether the room exists. The app itself does send the password to the server
in `create`/`join` (over WSS), where it's checked against an in-memory Argon2id
hash. The password isn't part of E2EE key derivation, so a compromised server
could admit a member without it; members detect that through the People list
and the safety code.
