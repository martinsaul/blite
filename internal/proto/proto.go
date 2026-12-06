// Package proto defines Blite's signaling wire protocol (v0): JSON objects over a
// WebSocket, discriminated by the "t" field. Shared by blite-signal and the client.
package proto

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Version is sent in Welcome so clients can refuse a server they don't understand.
const Version = 0

// RelayMaxPeers is the largest room relay mode serves: a relay connection
// carries one fixed origin slot per other member (RelayMaxPeers-1). In a
// bigger room relay mode pauses (Topology.Paused) and everyone meshes.
// Rooms themselves have no size cap unless the server operator sets one.
const RelayMaxPeers = 5

// MultiRelayBuild is the first client build that understands Plan (several
// relays, slots for active origins only). While any member is older, the
// server keeps the room on one relay and RelayMaxPeers (legacy Topology).
const MultiRelayBuild = 56

// E2EEBuild is the first client build that encrypts media end to end
// . Encrypted rooms refuse older builds (update_required).
const E2EEBuild = 72

// MaxRelays is the most relays a Plan uses (they all trunk to each other).
const MaxRelays = 4

// MeshComfortPeers is the room size above which a full mesh usually strains
// home uplinks (every sharer uploads once per viewer); clients warn there.
const MeshComfortPeers = 5

// Client -> server message types.
const (
	TCreate = "create"
	TJoin   = "join"
	TResume = "resume"
	TSignal = "signal"
	TLeave  = "leave"
	// TRelayVolunteer joins (On) or leaves (!On) the room's relay queue.
	TRelayVolunteer = "relay-volunteer"
	// TTransfer (owner only) makes another member the owner.
	TTransfer = "transfer"
	// TKick (owner only) removes a member; Ban also bars its identity key
	// and its network address from rejoining while the room lives.
	TKick = "kick"
	// TRename changes our display name in the room.
	TRename = "rename"
	// TCaps reports what we could do as a relay (planner input).
	TCaps = "caps"
	// TRelayAvoid asks not to be homed on a relay whose video didn't match
	// its source's fingerprints.
	TRelayAvoid = "relay-avoid"
	// TSpeedTest asks for an upload speed test (a volunteer); the server
	// answers with a SpeedTest carrying a one-time token for
	// SpeedTestPath.
	TSpeedTest = "speedtest"
	// TProbe checks whether a room exists, authenticated by its password.
	TProbe = "probe"
	// TSharing reports whether we are sharing video right now (Discord banner).
	TSharing = "sharing"
	// THeartbeat is an app-level liveness ping (no payload) sent while the
	// server advertises Welcome.Heartbeat, so proxies that answer WebSocket
	// pings on their own cannot keep dead seats alive.
	THeartbeat = "hb"
	// TEncrypt (owner only) turns on end-to-end encryption for the room.
	// Nothing turns it off again.
	TEncrypt = "encrypt"
)

// Server -> client message types.
const (
	TWelcome    = "welcome"
	TPeerJoined = "peer-joined"
	TPeerLeft   = "peer-left"
	TError      = "error"
	// TProbeResult answers TProbe.
	TProbeResult = "probe-result"
	// TTopology announces the relay queue whenever it changes (builds
	// below MultiRelayBuild).
	TTopology = "topology"
	// TPlan announces the relay plan whenever it changes (builds from
	// MultiRelayBuild on, instead of TTopology).
	TPlan = "plan"
	// TOwner announces the room's owner whenever it changes.
	TOwner = "owner"
	// TKicked tells a member it was removed; the server then closes it.
	TKicked = "kicked"
	// TPeerRenamed announces a member's new display name.
	TPeerRenamed = "peer-renamed"
	// TEncrypted announces that the room's media is now encrypted end to
	// end (after TEncrypt).
	TEncrypted = "encrypted"
	// TSignal is also used server -> client, with From set instead of To.
)

// Error codes carried in Error.Code.
const (
	ErrBadPassword = "bad_password"
	ErrNoRoom      = "no_room"
	ErrRoomFull    = "room_full"
	ErrRateLimited = "rate_limited"
	ErrBadRequest  = "bad_request"
	ErrNoPeer      = "no_peer"
	ErrResumeFail  = "resume_failed"
	// ErrUpdateRequired: the client's build is below the server's minimum
	// compatible build.
	ErrUpdateRequired = "update_required"
	// ErrRelayUnsupported: a member's build can't do relay mode, so nobody
	// may volunteer.
	ErrRelayUnsupported = "relay_unsupported"
	// ErrNotOwner: only the owner may transfer or kick.
	ErrNotOwner = "not_owner"
	// ErrChannelBusy: another room is already tied to that Discord channel.
	ErrChannelBusy = "channel_busy"
	// ErrNotInChannel: tying a room to a Discord voice channel needs a
	// linked install whose user the bot sees in that channel.
	ErrNotInChannel = "not_in_channel"
	// ErrBanned: the owner banned this identity or address from the room.
	ErrBanned = "banned"
	// ErrE2EEUnsupported: members whose builds can't encrypt end to end
	// (Error.Peers) keep the room from being encrypted.
	ErrE2EEUnsupported = "e2ee_unsupported"
)

// Envelope is the minimal shape used to read "t" before decoding the full message.
type Envelope struct {
	T string `json:"t"`
}

// IDProofPurpose is the identity.Key.Sign purpose for Create/Join idProof.
const IDProofPurpose = "blite-seat-v1"

// IDProofMessage builds the bytes signed for Create/Join idProof. host is the
// lowercased server host[:port] (default ports :80/:443 omitted), typ is
// TCreate or TJoin, room is the normalized room code ("" for a plain create),
// idTime is unix seconds, and idKey is the base64 public identity key.
func IDProofMessage(host, typ, room string, idTime int64, idKey string) []byte {
	return []byte(strings.ToLower(host) + "\x00" + typ + "\x00" + room + "\x00" + strconv.FormatInt(idTime, 10) + "\x00" + idKey)
}

// ProofHost returns the lowercased host[:port] from a WebSocket (or HTTP)
// URL, omitting default ports (:443 for wss/https, :80 for ws/http).
func ProofHost(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	h := strings.ToLower(u.Host)
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		return h
	}
	scheme := strings.ToLower(u.Scheme)
	if (port == "443" && (scheme == "wss" || scheme == "https")) ||
		(port == "80" && (scheme == "ws" || scheme == "http")) {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return host
	}
	return h
}

// Create asks the server for a new room. The creator becomes its first peer.
type Create struct {
	T        string      `json:"t"`
	Password string      `json:"password"`
	Name     string      `json:"name"`
	IDKey    string      `json:"idKey"`             // base64 Ed25519 public key
	IDProof  string      `json:"idProof,omitempty"` // base64 Ed25519 signature proving IDKey
	IDTime   int64       `json:"idTime,omitempty"`  // unix seconds when IDProof was signed
	Client   *ClientMeta `json:"client,omitempty"`
	// Room and HostKey: a hosted relay (Phase 2) asks for a fixed room code,
	// so its share link survives restarts. Needs the server's host key. If
	// the room exists, this joins it (same password) instead.
	Room    string `json:"room,omitempty"`
	HostKey string `json:"hostKey,omitempty"`
	// Owners (hosted relay only): identity keys of the members who take
	// ownership from the relay while any of them is in the room.
	Owners []string `json:"owners,omitempty"`
	// E2EE: the room's media is encrypted end to end. Ignored
	// when joining an existing fixed room.
	E2EE bool `json:"e2ee,omitempty"`
	// Channel ties the new room to a Discord voice channel (its ID), so
	// people in that channel find it (GET /v1/channel/{id}). Refused with
	// ErrChannelBusy while another room holds the channel, and with
	// ErrNotInChannel unless the creator proves an identity key that is
	// linked to a Discord user the server's bot sees in that channel.
	Channel string `json:"channel,omitempty"`
}

// Leave ends our membership. Reason LeaveUpdate: we restart into a new
// build and rejoin in a moment, so an owner gets the room back
// (OwnerReturnWindow). Servers from before it ignore Reason.
type Leave struct {
	T      string `json:"t"`
	Reason string `json:"reason,omitempty"`
}

// LeaveUpdate is Leave.Reason for an in-call update.
const LeaveUpdate = "update"

// ReplaceSeat names a previous seat in the same room to remove before
// seating a fresh Join, proved by its resume token.
type ReplaceSeat struct {
	PeerID string `json:"peerId"`
	Token  string `json:"token"`
}

// Join enters an existing room.
type Join struct {
	T        string       `json:"t"`
	Room     string       `json:"room"`
	Password string       `json:"password"`
	Name     string       `json:"name"`
	IDKey    string       `json:"idKey"`
	IDProof  string       `json:"idProof,omitempty"` // base64 Ed25519 signature proving IDKey
	IDTime   int64        `json:"idTime,omitempty"`  // unix seconds when IDProof was signed
	Client   *ClientMeta  `json:"client,omitempty"`
	Replaces *ReplaceSeat `json:"replaces,omitempty"`
}

// ClientMeta describes the client build. All fields are
// optional so clients from before version reporting still parse.
type ClientMeta struct {
	Platform   string `json:"platform,omitempty"`   // linux | windows
	AppVersion string `json:"appVersion,omitempty"` // e.g. 0.1.0
	Build      int    `json:"build,omitempty"`      // monotonic build number; what the server compares
	BuildDate  string `json:"buildDate,omitempty"`  // UTC, e.g. 2026-10-24 14:30
	OSVersion  string `json:"osVersion,omitempty"`  // e.g. Linux Mint 22, Windows 11 26100
}

// Label is how peers see a client: "0.1.0 (57) windows".
func (c *ClientMeta) Label() string {
	if c == nil || c.AppVersion == "" {
		return ""
	}
	s := c.AppVersion
	if c.Build > 0 {
		s += " (" + strconv.Itoa(c.Build) + ")"
	}
	if c.Platform != "" {
		s += " " + c.Platform
	}
	return s
}

// Resume reattaches a dropped WebSocket to a peer slot that is still held.
type Resume struct {
	T      string `json:"t"`
	Room   string `json:"room"`
	PeerID string `json:"peerId"`
	Token  string `json:"resume"`
}

// Signal carries opaque SDP/ICE data between two peers in the same room.
// Client -> server sets To; server -> client sets From.
type Signal struct {
	T    string          `json:"t"`
	To   string          `json:"to,omitempty"`
	From string          `json:"from,omitempty"`
	Data json.RawMessage `json:"data"`
}

// Peer describes a room member as other members see it.
type Peer struct {
	PeerID string `json:"peerId"`
	Name   string `json:"name"`
	IDKey  string `json:"idKey"`
	Client string `json:"client,omitempty"` // ClientMeta.Label of their build
	Build  int    `json:"build,omitempty"`  // their build number (0 = unknown)
}

// ICEServer mirrors the WebRTC RTCIceServer dictionary.
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// Welcome confirms create/join/resume.
type Welcome struct {
	T          string      `json:"t"`
	V          int         `json:"v"`
	Room       string      `json:"room"`
	PeerID     string      `json:"peerId"`
	Resume     string      `json:"resume"`
	ICEServers []ICEServer `json:"iceServers"`
	Peers      []Peer      `json:"peers"`
	// UpdateRecommended: our build is below the server's recommended minimum.
	// We are let in, but should tell the user to update.
	UpdateRecommended bool `json:"updateRecommended,omitempty"`
	// RelayQueue is the relay queue at the time of joining (see Topology).
	RelayQueue []string `json:"relayQueue,omitempty"`
	// RelayPaused / RelayWaiting: see Topology.Paused and Waiting.
	RelayPaused  bool     `json:"relayPaused,omitempty"`
	RelayWaiting []string `json:"relayWaiting,omitempty"`
	// Owner is the room owner's peer ID ("" = none online).
	Owner string `json:"owner,omitempty"`
	// Plan is the relay plan at the time of joining (MultiRelayBuild on).
	Plan *Plan `json:"plan,omitempty"`
	// E2EE: members encrypt media end to end.
	E2EE bool `json:"e2ee,omitempty"`
	// Heartbeat: the server accepts THeartbeat ("hb") messages for app-level
	// liveness. Older servers omit this (false).
	Heartbeat bool `json:"heartbeat,omitempty"`
}

// PeerJoined announces a new member to existing members.
type PeerJoined struct {
	T string `json:"t"`
	Peer
}

// PeerLeft announces that a member is gone (left, or its resume window expired).
type PeerLeft struct {
	T      string `json:"t"`
	PeerID string `json:"peerId"`
}

// Error reports a failed request. The connection stays open unless the server says otherwise.
type Error struct {
	T    string `json:"t"`
	Code string `json:"code"`
	// Peers: the members the error is about (ErrE2EEUnsupported).
	Peers []string `json:"peers,omitempty"`
}

// RelayVolunteer asks to join the relay queue (On) or to leave it. Leaving is
// how a member cancels: the next volunteer takes over, or the room goes back
// to full mesh.
type RelayVolunteer struct {
	T  string `json:"t"`
	On bool   `json:"on"`
}

// Topology is the room's relay queue, in volunteer order. Its head is the
// active relay; empty means full mesh. Sent to every member whenever it
// changes.
type Topology struct {
	T     string   `json:"t"`
	Queue []string `json:"queue"`
	// Paused: the room is bigger than RelayMaxPeers, so Queue is sent empty
	// (full mesh) and Waiting holds the volunteers until it shrinks.
	Paused  bool     `json:"paused,omitempty"`
	Waiting []string `json:"waiting,omitempty"`
}

// Relay is the active relay's peer ID, or "" for full mesh.
func (t Topology) Relay() string {
	if len(t.Queue) == 0 {
		return ""
	}
	return t.Queue[0]
}

// Plan is the room's relay plan, computed by the server from the volunteer
// queue and the members' Caps. No relays means full mesh. Every relay
// connects to every other relay (trunks) and to the members homed on it;
// everyone else connects only to its home relay. Sent to every member
// whenever it changes; Epoch grows with each change.
type Plan struct {
	T      string   `json:"t"`
	Epoch  int      `json:"epoch"`
	Relays []string `json:"relays,omitempty"`
	// Home maps every member to its relay (a relay to itself).
	Home map[string]string `json:"home,omitempty"`
	// Queue is every volunteer in volunteer order, relays or not.
	Queue []string `json:"queue,omitempty"`
	// Paused: an older member keeps the room on one relay, and the room
	// is bigger than RelayMaxPeers, so everyone meshes.
	Paused bool `json:"paused,omitempty"`
	// Direct maps a member that avoids every relay (RelayAvoid) to the
	// sharers it also connects to directly and takes their video from.
	// Only between members whose Caps say Direct.
	Direct map[string][]string `json:"direct,omitempty"`
}

// Caps is what a member reports about itself for relay planning. Sent on
// change, rate-limited by the client.
type Caps struct {
	T string `json:"t"`
	// UpKbps is its usable upload estimate (0 = unknown), UpSource how it
	// was found: declared (the user's upload limit, sent only when below
	// what was measured) or passive (highest sustained send rate seen).
	// Only a measured upload can make a member a bigger relay; the server
	// caps it at 1 Gbit/s.
	UpKbps   int    `json:"upKbps,omitempty"`
	UpSource string `json:"upSource,omitempty"`
	// CPUFree is the idle CPU share in percent (-1 unknown).
	CPUFree int `json:"cpuFree"`
	// Reach is how peers reach it: public, nat, or turn (only via TURN:
	// useless as a relay). "" = not known yet.
	Reach string `json:"reach,omitempty"`
	// Uptime is how long it has been in the room, in seconds.
	Uptime int `json:"uptime,omitempty"`
	// Direct: we understand Plan.Direct.
	Direct bool `json:"direct,omitempty"`
}

// RelayAvoid asks the planner to home us on another relay than Relay, if
// there is one.
type RelayAvoid struct {
	T     string `json:"t"`
	Relay string `json:"relay"`
}

// SpeedTestPath is where a volunteer uploads for its speed test (POST,
// "Authorization: Bearer " + SpeedTest.Token). The server times the body
// and answers with a SpeedTestResult.
const SpeedTestPath = "/v1/speedtest"

// SpeedTest (client to server) asks for an upload speed test; (server to
// client) grants one: Token is good for one upload, for a short while.
type SpeedTest struct {
	T     string `json:"t"`
	Token string `json:"token,omitempty"`
}

// SpeedTestResult is the upload the server measured, in kbit/s.
type SpeedTestResult struct {
	Kbps int `json:"kbps"`
}

// Transfer (owner) makes PeerID the owner.
type Transfer struct {
	T      string `json:"t"`
	PeerID string `json:"peerId"`
}

// Kick (owner) removes PeerID; Ban also bars its identity key.
type Kick struct {
	T      string `json:"t"`
	PeerID string `json:"peerId"`
	Ban    bool   `json:"ban,omitempty"`
}

// Owner announces the room owner ("" = none online).
type Owner struct {
	T      string `json:"t"`
	PeerID string `json:"peerId"`
}

// Encrypt (owner) turns on end-to-end encryption for the room.
type Encrypt struct {
	T string `json:"t"`
}

// Encrypted announces that the room's media is encrypted end to end from
// now on.
type Encrypted struct {
	T string `json:"t"`
}

// Kicked tells a removed member who removed it and whether it is banned.
type Kicked struct {
	T   string `json:"t"`
	By  string `json:"by"` // the owner's name
	Ban bool   `json:"ban,omitempty"`
}

// Rename sets our display name. Names can't contain '#': clients show
// every name as name#tag, the tag derived from the identity key.
type Rename struct {
	T    string `json:"t"`
	Name string `json:"name"`
}

// PeerRenamed announces a member's new display name.
type PeerRenamed struct {
	T      string `json:"t"`
	PeerID string `json:"peerId"`
	Name   string `json:"name"`
}

// Probe asks whether a room exists, authenticated by its password. Wrong
// passwords and missing rooms both reply Exists: false and count toward the
// join failure limits.
type Probe struct {
	T        string `json:"t"`
	Room     string `json:"room"`
	Password string `json:"password"`
}

// ProbeResult answers Probe.
type ProbeResult struct {
	T      string `json:"t"`
	Exists bool   `json:"exists"`
}

// Sharing tells the server whether we are sharing video right now, so a
// Discord voice channel tied to the room can report who is sharing.
type Sharing struct {
	T  string `json:"t"`
	On bool   `json:"on"`
}

// ChannelRoom is the room tied to a Discord voice channel. GET
// /v1/channel/{id} returns only Room and Open (what joining needs); the
// follow socket adds who is in it for a linked user in that channel.
type ChannelRoom struct {
	Room    string   `json:"room"`
	Open    bool     `json:"open"` // no password needed
	People  int      `json:"people,omitempty"`
	Sharers []string `json:"sharers,omitempty"`
	Members []string `json:"members,omitempty"`
}

// Discord follow: the app keeps a WebSocket on GET /v1/discord/follow while
// it runs, and the server tells it which Discord voice channel its linked
// user is in, as Discord's Gateway reports it. The server sends
// DiscordHello; the app answers DiscordAuth (its identity key signs the
// challenge, purpose DiscordFollowPurpose); then DiscordState comes on
// every change. The app may send DiscordLink (the answer is a DiscordState
// with LinkURL, to open in a browser), DiscordLinkCode, DiscordRefresh and
// DiscordUnlink.
//
// Linking is bound to the app, PKCE-style: DiscordLink carries
// CodeChallenge (base64url SHA-256 of a secret verifier) and Port, the
// app's local UI port. After the browser consents, the server sends it on
// to http://127.0.0.1:<Port>/discord-done with the state and code; only
// the app that asked knows the verifier, and sends DiscordLinkCode
// (State, Code, Verifier) to finish.
const DiscordFollowPurpose = "discord-follow"

const (
	TDiscordHello  = "hello"
	TDiscordAuth   = "auth"
	TDiscordState  = "state"
	TDiscordLink   = "link"
	TDiscordUnlink = "unlink"
	// TDiscordLinkCode finishes a link (State, Code, Verifier).
	TDiscordLinkCode = "linkCode"
	// TDiscordRefresh asks for a fresh DiscordState (who is in the room).
	TDiscordRefresh = "refresh"
)

// DiscordMsg is any message on the follow socket.
type DiscordMsg struct {
	T string `json:"t"`
	// Hello: what to sign (base64).
	Challenge string `json:"challenge,omitempty"`
	// Auth: the identity key (base64) and its signature (base64).
	Key string `json:"key,omitempty"`
	Sig string `json:"sig,omitempty"`
	// State: whether this install is linked to a Discord account, whose,
	// and the voice channel they're in (nil: none). LinkURL answers Link.
	Linked  bool          `json:"linked,omitempty"`
	User    string        `json:"user,omitempty"`
	Voice   *DiscordVoice `json:"voice,omitempty"`
	LinkURL string        `json:"linkUrl,omitempty"`
	Error   string        `json:"error,omitempty"`
	// State: the room tied to Voice's channel, if any.
	Room *ChannelRoom `json:"room,omitempty"`
	// Link: the PKCE-style challenge and the app's local UI port.
	CodeChallenge string `json:"codeChallenge,omitempty"`
	Port          int    `json:"port,omitempty"`
	// LinkCode: the OAuth state and code the browser brought back, and the
	// verifier behind CodeChallenge.
	State    string `json:"state,omitempty"`
	Code     string `json:"code,omitempty"`
	Verifier string `json:"verifier,omitempty"`
}

// DiscordChallenge is the CodeChallenge for verifier.
func DiscordChallenge(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// DiscordVoice is a voice channel and its guild.
type DiscordVoice struct {
	GuildID   string `json:"guildId"`
	Guild     string `json:"guild,omitempty"`
	ChannelID string `json:"channelId"`
	Channel   string `json:"channel,omitempty"`
}

// Report is a client's log report (POST /v1/report on the signal server):
// a crash found at the next start, or logs the user chose to send.
type Report struct {
	Platform  string `json:"platform"`
	Version   string `json:"version"` // e.g. "0.1.0 (43) windows"
	Build     int    `json:"build"`
	OSVersion string `json:"osVersion,omitempty"`
	Name      string `json:"name,omitempty"`     // the user's display name#tag
	Kind      string `json:"kind"`               // crash | unclean-exit | user
	Note      string `json:"note,omitempty"`     // e.g. why the guard isn't running
	File      string `json:"file,omitempty"`     // the log file's name
	Log       string `json:"log"`                // the log tail
	Received  string `json:"received,omitempty"` // set by the server
	// Zip holds whole log files and a system summary (Send logs). The
	// server stores it next to the report as ZipFile. Servers from before
	// it reject such a large report; clients then send without.
	Zip     []byte `json:"zip,omitempty"`
	ZipFile string `json:"zipFile,omitempty"`
}
