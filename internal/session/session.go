// Package session is one Blite call: signaling, the mesh, the local video source
// and the remote players. The CLI and the local UI both drive it.
package session

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"blite/internal/audio"
	"blite/internal/camera"
	"blite/internal/capture"
	"blite/internal/feeds"
	"blite/internal/gst"
	"blite/internal/i18n"
	"blite/internal/identity"
	"blite/internal/load"
	"blite/internal/media"
	"blite/internal/metrics"
	"blite/internal/proto"
	"blite/internal/redact"
	"blite/internal/rtc"
	"blite/internal/sigclient"
)

// Config for a session.
type Config struct {
	Server   string // wss://.../ws
	Name     string
	View     media.ViewKind // window | grid | count | none
	Encoder  string         // force an encoder factory
	Relay    bool
	Identity identity.Key      // zero = ephemeral key (headless test peers)
	Known    *identity.Known   // trust-on-first-use store; nil = none
	Client   *proto.ClientMeta // our build, reported to the server and peers
	// HostRoom and HostKey (hosted relay): Create asks for this fixed room
	// code, or joins the room if it exists.
	HostRoom, HostKey string
	// HostOwners (hosted relay): identity keys of the members who take
	// ownership of the room from us while any of them is in it.
	HostOwners []string
	// NoPlayback skips all remote audio and video playback (hosted relay).
	NoPlayback bool
	// AutoWatch controls whether new remote shares open automatically
	// (nil defaults to true).
	AutoWatch *bool
	// OriginalOnly: never ask relays for re-encoded copies of a stream.
	OriginalOnly bool
	// PlaySounds controls whether quiet call notification chimes play on the
	// call's output device (nil defaults to true).
	PlaySounds *bool
	// SelfView is how our own preview shows when we start sharing: one of
	// the SelfView* values ("" = SelfViewCorner).
	SelfView string
	// OnSelfView gets the new SelfView when the user changes how our
	// preview shows (to keep it); nil: nothing.
	OnSelfView func(view string)
	// CanEncode overrides the encoder-headroom check (tests).
	CanEncode func() bool
	// UploadKbps (relay) caps what transcoded renditions may add to our
	// upload; 0 = no cap.
	UploadKbps int
	// SpeedTest: while we volunteer as relay, have the server measure our
	// upload so the planner can give us more members (the app; tests that
	// don't need it leave it off).
	SpeedTest bool
	// E2EE: Create asks for a room whose media is encrypted end to end
	// (builds below proto.E2EEBuild, dev builds included, create plain rooms);
	// Join requires the room to be encrypted.
	E2EE bool
	// Channel ties a created room to this Discord voice channel ID.
	Channel string
	// Port is our UDP port for peers, shared by all sessions (nil = a
	// random port per connection).
	Port *rtc.Port
	// Metrics gets a reading every second while we share or watch; nil:
	// none.
	Metrics *metrics.Recorder
	// Replaces, if set on Join, asks the server to remove our previous seat
	// in the same room (proved by its resume token) before seating us.
	Replaces *proto.ReplaceSeat
	Log      *slog.Logger
}

// Member is a remote peer as the UI sees it.
type Member struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Tag    string `json:"tag,omitempty"`    // from their identity key: shown as name#tag
	Client string `json:"client,omitempty"` // their build, e.g. "0.1.0 (57) windows"
	State  string `json:"state"`            // connecting | connected
	Frames int    `json:"frames,omitempty"` // decoded frames (count view)
	Pair   string `json:"pair,omitempty"`   // ICE pair type, e.g. host/srflx
	Layer  string `json:"layer,omitempty"`  // what we send them: high | 1080p | 720p | low | off
	// Relay: they relay video in the room, for RelayFor members.
	Relay    bool `json:"relay,omitempty"`
	RelayFor int  `json:"relayFor,omitempty"`
	// Via names the relay their video comes to us through ("" = straight
	// from them); ViaReencoded: it re-encodes it (a smaller copy);
	// ViaCheck: ok, unverified or altering, from the fingerprints their
	// client sends of its video.
	Via          string `json:"via,omitempty"`
	ViaReencoded bool   `json:"viaReencoded,omitempty"`
	ViaCheck     string `json:"viaCheck,omitempty"`
	// Recv is the height their provider (they, or the relay) says it sends
	// us; 0 = nothing or unknown.
	Recv int `json:"recv,omitempty"`
	// Notice: we can't see their stream, even LOW doesn't fit our link.
	Notice string  `json:"notice,omitempty"`
	Audio  int     `json:"audio,omitempty"` // audio buffers decoded from them
	RTTms  int     `json:"rttMs,omitempty"` // round trip on the selected ICE pair
	Tx     uint64  `json:"tx,omitempty"`    // bytes sent to them
	Rx     uint64  `json:"rx,omitempty"`    // bytes received from them
	Loss   float64 `json:"loss,omitempty"`  // fraction of our video they last reported lost
	// Rates over the last few seconds, why they get less than our
	// best (viewer | bandwidth | cpu), and a hint when the link looks bad.
	TxKbps int    `json:"txKbps,omitempty"`
	RxKbps int    `json:"rxKbps,omitempty"`
	FPSIn  int    `json:"fpsIn,omitempty"` // their video, decoded
	Limit  string `json:"limit,omitempty"`
	Hint   string `json:"hint,omitempty"`
	// Our viewer settings for them.
	Quality string `json:"quality"` // auto | low (best quality we ask them to send)
	// Auto is what we ask instead while nobody looks: low for a
	// small grid tile, off while every video window is minimized; "" none.
	Auto      string      `json:"auto,omitempty"`
	Sharing   bool        `json:"sharing,omitempty"`
	Watching  bool        `json:"watching,omitempty"`
	Eye       feeds.Eye   `json:"eye,omitempty"`
	FeedState feeds.State `json:"feedState,omitempty"`
	asked     int         // the qualityLayer we last asked them for
	top       int         // their HIGH height as last heard; 0 = not sharing
	Volume    float64     `json:"volume"` // playback gain, 0..2
	Muted     bool        `json:"muted,omitempty"`
	// Heard: their audio reaches us; Loud: it is sound, not silence.
	Heard bool `json:"heard,omitempty"`
	Loud  bool `json:"loud,omitempty"`
	// Owner: they own the room.
	Owner bool `json:"owner,omitempty"`
	// KeyChanged: this name was seen before with a different identity key.
	KeyChanged bool `json:"keyChanged,omitempty"`
}

// State is a snapshot for the UI.
type State struct {
	Room    string `json:"room"`    // XXXX-XXXX
	Link    string `json:"link"`    // share link with password
	Source  string `json:"source"`  // what we share
	Encoder string `json:"encoder"` // encoder in use
	LowKbps int    `json:"lowKbps"`
	// UpdateRecommended: the server would like us on a newer build.
	UpdateRecommended bool            `json:"updateRecommended,omitempty"` // LOW layer bitrate (follows the worst-off LOW viewer)
	Audio             audio.Selection `json:"audio"`                       // shared audio
	Output            string          `json:"output"`                      // playback device ("" = default)
	Members           []Member        `json:"members"`
	Safety            string          `json:"safety"` // compare aloud: same for everyone = nobody in the middle
	Started           string          `json:"started"`
	Password          string          `json:"-"`
	// AudioLevel is our shared audio's level over the last 30 s (nil
	// when we share none, or before the first 30 s).
	AudioLevel *media.AudioLevel `json:"audioLevel,omitempty"`
	// Relay is the active relays (the server's plan); empty = full mesh.
	Relay []RelayEntry `json:"relay,omitempty"`
	// RelayWaiting are the volunteers who don't relay now. RelayPaused:
	// an older member keeps the room on one relay and the room is bigger
	// than that serves (proto.RelayMaxPeers), so everyone meshes.
	RelayPaused  bool         `json:"relayPaused,omitempty"`
	RelayWaiting []RelayEntry `json:"relayWaiting,omitempty"`
	// RelayMaxPeers and MeshComfortPeers: see proto.
	RelayMaxPeers    int `json:"relayMaxPeers"`
	MeshComfortPeers int `json:"meshComfortPeers"`
	// Resolution is what we share at: 720p, 1080p or 2160p.
	Resolution string `json:"resolution"`
	// Mode is what the share is tuned for: desktop or game; HighFPS the
	// frame rate HIGH runs at now (lowered for a slow encoder or link).
	Mode            string       `json:"mode"`
	ShareOptions    ShareOptions `json:"shareOptions"`
	EffectiveSlow   string       `json:"effectiveSlow"`
	UploadLimitKbps int          `json:"uploadLimitKbps,omitempty"`
	AutoUploadKbps  int          `json:"autoUploadKbps,omitempty"`
	PeakUploadKbps  int          `json:"peakUploadKbps,omitempty"`
	TxKbps          int          `json:"txKbps,omitempty"`
	HighFPS         int          `json:"highFps,omitempty"`
	// UploadTestKbps is our upload as the server measured it when we
	// volunteered as relay (0 = not tested).
	UploadTestKbps int `json:"uploadTestKbps,omitempty"`
	// SourceNote: sharing stopped on its own (the shared window closed, or
	// the capture failed).
	SourceNote string `json:"sourceNote,omitempty"`
	// ResolutionNote: we stepped the resolution down because our encoder
	// couldn't keep up.
	ResolutionNote string `json:"resolutionNote,omitempty"`
	// RelayRefused: the server refused our volunteering because a member's
	// build can't do relay mode.
	RelayRefused bool `json:"relayRefused,omitempty"`
	// Encrypted: the room's media is encrypted end to end.
	Encrypted bool `json:"encrypted,omitempty"`
	// Reconnecting: our signaling connection dropped and we are resuming
	// (media keeps flowing meanwhile). GiveUpAt is when resuming stops.
	Reconnecting bool   `json:"reconnecting,omitempty"`
	GiveUpAt     string `json:"giveUpAt,omitempty"`
	// IsOwner: we own the room and may transfer ownership and kick.
	IsOwner bool `json:"isOwner,omitempty"`
	// IDKey is our identity key (a hosted relay's owners list names these).
	IDKey string `json:"idKey"`
	// Name and Tag are ours: we show as Name#Tag.
	Name string `json:"name"`
	Tag  string `json:"tag"`
	// SelfEye and SelfState track our own preview feed ("self").
	SelfEye   feeds.Eye   `json:"selfEye,omitempty"`
	SelfState feeds.State `json:"selfState,omitempty"`
	// AutoWatch: start watching new remote streams automatically.
	AutoWatch bool `json:"autoWatch"`
	// ShareNotice: short note ("NAME started sharing") when auto-watch is off.
	ShareNotice string `json:"shareNotice,omitempty"`
}

// Slow-viewer degradation policy ("When a viewer's connection is slow").
const (
	SlowAuto       = ""           // follows FPS: >= 45 -> SlowResolution, else SlowFPS
	SlowResolution = "resolution" // lower resolution first (keeps frame rate)
	SlowFPS        = "fps"        // lower frame rate first (keeps sharpness)
)

// ShareOptions controls outgoing video frame rate, slow-viewer degradation,
// lowest resolution floor, smaller copy, mesh/relay upload budget, and
// whether a slow encoder may lower the resolution.
type ShareOptions struct {
	FPS         int    `json:"fps"`                  // 10..60 in steps of 5 (default 30)
	SlowViewer  string `json:"slowViewer,omitempty"` // "" (auto), "resolution", or "fps"
	MinHeight   int    `json:"minHeight"`            // 360, 540, or 720 (default 360)
	SmallerCopy bool   `json:"smallerCopy"`          // send LOW / renditions to slow viewers (default true)
	UploadKbps  int    `json:"uploadKbps,omitempty"` // 0 = Automatic, >0 = total upload limit in kbit/s
	// KeepQuality: a slow encoder never lowers the resolution (default off).
	KeepQuality bool `json:"keepQuality,omitempty"`
}

// DefaultShareOptions returns the default outgoing share options.
func DefaultShareOptions() ShareOptions {
	return ShareOptions{
		FPS:         30,
		SlowViewer:  SlowAuto,
		MinHeight:   360,
		SmallerCopy: true,
		UploadKbps:  0,
	}
}

// NormalizeShareOptions clamps and cleans o to valid values.
func NormalizeShareOptions(o ShareOptions) ShareOptions {
	if o.FPS <= 0 {
		o.FPS = 30
	} else {
		o.FPS = min(max(((o.FPS+2)/5)*5, 10), 60)
	}
	switch o.SlowViewer {
	case SlowResolution, SlowFPS:
	default:
		o.SlowViewer = SlowAuto
	}
	switch o.MinHeight {
	case 540, 720:
	default:
		o.MinHeight = 360
	}
	if o.UploadKbps < 0 {
		o.UploadKbps = 0
	}
	return o
}

// EffectiveSlowViewer returns SlowResolution or SlowFPS, resolving SlowAuto
// from FPS (>= 45 -> SlowResolution, else SlowFPS).
func (o ShareOptions) EffectiveSlowViewer() string {
	if o.SlowViewer == SlowResolution || o.SlowViewer == SlowFPS {
		return o.SlowViewer
	}
	if o.FPS >= 45 {
		return SlowResolution
	}
	return SlowFPS
}

// EffectiveSlowViewerFor is EffectiveSlowViewer for sharing kind: with
// SlowAuto a camera keeps its frame rate and lowers the resolution, like
// game mode (faces at 15 fps look worse than faces at 540p).
func (o ShareOptions) EffectiveSlowViewerFor(kind media.SourceKind) string {
	if o.SlowViewer == SlowAuto && isCamera(kind) {
		return SlowResolution
	}
	return o.EffectiveSlowViewer()
}

// isCamera reports whether kind is a "camera:<id>" source.
func isCamera(kind media.SourceKind) bool {
	return strings.HasPrefix(string(kind), camera.SourcePrefix)
}

func modeForOptions(o ShareOptions, kind media.SourceKind) media.ContentMode {
	if o.EffectiveSlowViewerFor(kind) == SlowResolution {
		return media.ModeGame
	}
	return media.ModeDesktop
}

func orRes(r media.Resolution) media.Resolution {
	if r == "" {
		return media.Res720
	}
	return r
}

// RelayEntry is one member in the relay queue.
type RelayEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Me   bool   `json:"me,omitempty"`
	// Mine: our relay. Children: members homed on it (active relays).
	Mine     bool `json:"mine,omitempty"`
	Children int  `json:"children,omitempty"`
}

// Session is a live call.
type Session struct {
	cfg  Config
	sig  *sigclient.Client
	mesh *rtc.Mesh
	pw   string

	mu       sync.Mutex
	idleMu   sync.Mutex // serializes updateCaptureIdle
	src      *media.VideoSource
	srcGen   uint64
	srcKind  media.SourceKind
	encoder  string
	members  map[string]*Member
	players  map[string]*media.Player
	aplayers map[string]*media.AudioPlayer
	hear     map[string]hearing // what the People list shows of each peer's audio
	sharer   *audio.Sharer
	feeds    *feeds.Machine

	shareNotice     string
	shareNoticePeer string

	relayRefused bool
	reconnAt     time.Time          // our signaling resume started; zero = connected
	endReason    string             // why the session ended, for the user ("" = we left)
	encMu        sync.Mutex         // one Encrypt at a time
	encRes       chan error         // the waiting Encrypt's answer (nil = none waits)
	slotLost     bool               // ended because the server no longer had our slot (SlotLost)
	resumeLost   bool               // ended because signaling dropped and resume failed for a non-server reason
	lostSeat     *proto.ReplaceSeat // seat to replace on the next join after any resume failure
	res          media.Resolution   // what we share at ("" = 720p)
	mode         media.ContentMode  // what the share is tuned for ("" = desktop)
	shareOpts    ShareOptions       // outgoing FPS, slow-viewer policy, floor, upload limit
	cpuFPS       int                // HIGH frame rate the encoder keeps up with (0: full)
	bwFPS        int                // HIGH frame rate congested viewers take (0: full)
	rends        []int              // rendition heights viewers were granted
	resNote      string             // why we share below the chosen size
	// resWant is the size chosen before a slow encoder stepped us down
	// ("" = not stepped down); we try it again after resRetryWait, which
	// doubles on each failed try.
	resWant    media.Resolution
	resRetries int
	srcNote    string            // why sharing stopped on its own
	keyAt      map[int]time.Time // last forced keyframe per layer
	keys       keyStats
	gridFast   atomic.Bool // video windows run at media.GridFastFPS
	// resTrial is the last step down until checkEncodeRate knows whether
	// the lower size encodes faster. If not (resNoStep), we go back and
	// keep the size for this share; resHelped allows going below 1080p.
	resTrial  *resTrial
	resNoStep bool
	resHelped bool
	resOKNote string // resNote of the step down that helped
	// headroom is canEncode's last software encoder answer, logged when
	// it changes or headroomLogEvery passed.
	headroom headroomLog
	fitNote  string           // the source's own limit, as last put in resNote ("" = none)
	srcRes   media.Resolution // what the running source shares at: res, or less for a camera ("" = not sharing)
	srcFPS   int              // HIGH's frame rate the running source shares at: shareOpts.FPS, or less for a camera

	// Tests: how often watchSource looks (0: 2 s), how long a camera may
	// send nothing (0: cameraStall) or take for its first frame (0:
	// cameraFirstFrame), and its frame counter (nil: the source's).
	watchEvery, stallAfter, firstFrame time.Duration
	offeredHook                        func(*media.VideoSource) int
	noEncodeCheck                      bool // no checkEncodeRate: tests step down by hand
	neverIdle                          bool // the capture never pauses for nobody watching (tests)

	// srcMu serializes starting and stopping the capture. Two overlapping
	// starts (a double-clicked source; a start takes ~8 s on Windows)
	// each began a capture and the first was never stopped: two encoders
	// fed one track, so viewers saw the picture flip between sources and
	// break up. Not held around mesh calls (setRenditions runs under the
	// mesh's rendition lock).
	srcMu            sync.Mutex
	topMu            sync.Mutex // serializes mesh top/share-config updates against srcGen; never held under mu, srcMu or rend.mu
	shareMu          sync.Mutex // serializes sig.Sharing so last sent matches s.src != nil
	rendRollbackHook func(run func())
	// audioMu serializes SetAudio the same way: two overlapping
	// selections (the app list sends one per click) each started a
	// capture and the first was never stopped, so two captures fed one
	// track and listeners heard it cut in and out and race ahead.
	audioMu  sync.Mutex
	asrc     *media.AudioSource
	asrcDesc string
	alevel   *media.AudioLevel // asrc's level over the last 30 s
	asel     audio.Selection
	// audioBack is the audio that stopped with our video (Mode "": none):
	// it comes back when we go live again, unless another was chosen.
	audioBack audio.Selection
	// noWinAudio: sharing a window keeps the audio chosen instead of
	// sharing its app's (sound turned off, or other audio picked).
	noWinAudio bool
	output     string
	started    time.Time
	closed     bool
	done       chan struct{}
	onChange   func()

	gridMu sync.Mutex // serializes regrid; held before mu
	viaKey string     // what the tiles last said about relays (refreshVia; mu)
	// grids are the video windows: key "" is the main streaming window and
	// key feedID is a pop-out window. gridKeys is what each shows, so
	// regrid skips no-op rebuilds.
	grids    map[string]*media.Grid
	gridKeys map[string]string
	nGrids   atomic.Int32 // len(grids), for the share stats without gridMu
	meter    atomic.Pointer[shareMeter]
	// wins are our native video windows by the same key: they stay open
	// across rebuilds. openWindow opens one (tests replace it); nil: no
	// own windows.
	wins       map[string]media.Window
	winStop    map[media.Window]chan struct{}
	winMeta    map[media.Window]winMeta
	openWindow func(title string, w, h int) (media.Window, error)
	gridView   media.ViewKind // how grids show (tests: ViewCount)

	autoQMu     sync.Mutex   // serializes applyAutoQuality (held above gridMu and mu)
	autoQState  atomic.Int32 // 0: idle, 1: running, 2: running + rerun queued
	regridState atomic.Int32 // 0: idle, 1: running, 2: running + rerun queued
	// selfCh is the channel our capture feeds the self-preview on;
	// previewOn opens its valve (mu).
	selfCh    string
	previewOn bool
	// selfTile: in the main window our preview is a tile, not the corner
	// picture; selfView is how it showed last (a SelfView* value) (mu).
	selfTile bool
	selfView string
	// previewBig: regrid wants the big preview (see SetPreviewBig), for a
	// restarted source to start the same (mu).
	previewBig bool
	rates      rates // (mu)
	// Grid tiles are small (tests); every video window is minimized.
	smallTiles, hiddenWins atomic.Bool
	// stopped are the peers who stopped sharing (mu): their tile says so
	// for stoppedShow, fades out and goes. stopGen tells a stop's timers
	// from a later one's.
	stopped map[string]stopInfo
	stopGen int

	soundMu    sync.Mutex         // serializes splayer lifecycle; never locked under mu
	splayer    *media.SoundPlayer // chime player on audioSink()
	soundPend  []media.SoundKind
	soundBusy  bool
	soundBufs  int
	playSounds atomic.Bool
	soundGate  media.SoundGate
}

type winMeta struct {
	title string
	set   bool
}

// stopInfo is a peer's share that ended: when, and which stop.
type stopInfo struct {
	at  time.Time
	gen int
}

// A stopped share's tile shows for stoppedShow, then fades out over
// stoppedFade. Video from a stopped peer is dropped for stoppedGrace (in
// flight when they stopped); after that it means they share again and we
// missed the message saying so.
const (
	stoppedShow  = 5 * time.Second
	stoppedFade  = time.Second
	stoppedGrace = 1500 * time.Millisecond
)

// ErrE2EEDowngrade: we asked for or expected an encrypted room and the server
// answered with a plain one. Only a broken or hostile server does that, so we
// leave rather than send media in the clear.
var ErrE2EEDowngrade = errors.New("the server did not make the room end-to-end encrypted")

// EncryptBlocked: members whose builds can't encrypt end to end (Names)
// keep the session from being encrypted.
type EncryptBlocked struct {
	Names []string
}

func (e *EncryptBlocked) Error() string {
	return "Encryption can't be turned on: " + strings.Join(e.Names, ", ") + " must update Bellion Share first."
}

// encryptWait bounds how long Encrypt waits for the server's answer.
var encryptWait = 10 * time.Second

var (
	errEncryptNotOwner = errors.New("only the room's owner can do that")
	errEncryptNoAnswer = errors.New("The server didn't turn on encryption. It may need an update.")
)

// Create makes a new room. An empty password gets a random one.
func Create(ctx context.Context, cfg Config, password string) (*Session, error) {
	s := newSession(cfg, password)
	e2ee := cfg.E2EE && buildOf(cfg.Client) >= proto.E2EEBuild
	if cfg.E2EE && !e2ee {
		s.cfg.Log.Info("dev build: creating an unencrypted room", "build", buildOf(cfg.Client))
	}
	sig, err := sigclient.Create(ctx, cfg.Server, proto.Create{Password: password, Name: cfg.Name, IDKey: s.idKey(), Client: cfg.Client, Room: cfg.HostRoom, HostKey: cfg.HostKey, Owners: cfg.HostOwners, E2EE: e2ee, Channel: cfg.Channel}, sigclient.Options{Identity: s.cfg.Identity, OnState: s.sigState, OnDrop: s.sigDrop})
	if err != nil {
		return nil, err
	}
	if e2ee && !sig.Welcome.E2EE {
		// A fixed room that already exists keeps the setting it was made
		// with, so a hosted relay rejoining an older plain room only warns.
		if cfg.HostRoom == "" {
			sig.Leave()
			return nil, ErrE2EEDowngrade
		}
		cfg.Log.Warn("hosted room is not end-to-end encrypted", "room", sig.Welcome.Room)
	}
	return s.start(sig)
}

// Join enters an existing room.
func Join(ctx context.Context, cfg Config, code, password string) (*Session, error) {
	s := newSession(cfg, password)
	sig, err := sigclient.Join(ctx, cfg.Server, proto.Join{Room: code, Password: password, Name: cfg.Name, IDKey: s.idKey(), Client: cfg.Client, Replaces: cfg.Replaces}, sigclient.Options{Identity: s.cfg.Identity, OnState: s.sigState, OnDrop: s.sigDrop})
	if err != nil {
		return nil, err
	}
	if cfg.E2EE && !sig.Welcome.E2EE {
		sig.Leave()
		return nil, ErrE2EEDowngrade
	}
	return s.start(sig)
}

func newSession(cfg Config, pw string) *Session {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Identity.Private == nil {
		cfg.Identity = identity.Ephemeral()
	}
	autoWatch := cfg.AutoWatch == nil || *cfg.AutoWatch
	playSounds := cfg.PlaySounds == nil || *cfg.PlaySounds
	switch cfg.SelfView {
	case SelfViewCorner, SelfViewTile, SelfViewWindow, SelfViewHidden:
	default:
		cfg.SelfView = SelfViewCorner
	}
	opts := DefaultShareOptions()
	opts.UploadKbps = max(0, cfg.UploadKbps)
	s := &Session{cfg: cfg, pw: pw, members: map[string]*Member{}, players: map[string]*media.Player{},
		aplayers: map[string]*media.AudioPlayer{}, feeds: feeds.New(autoWatch),
		shareOpts: opts, mode: modeForOptions(opts, ""),
		asel: audio.Selection{Mode: "none"}, stopped: map[string]stopInfo{},
		done: make(chan struct{}), started: time.Now(), selfCh: media.NewPreviewChannel(),
		selfTile: cfg.SelfView == SelfViewTile, selfView: cfg.SelfView}
	if cfg.View == media.ViewWindow {
		s.openWindow = media.OpenVideoWindow
	}
	s.playSounds.Store(playSounds)
	return s
}

func (s *Session) idKey() string { return s.cfg.Identity.Public() }

// sigDrop logs why the signaling socket dropped.
func (s *Session) sigDrop(err error) {
	s.cfg.Log.Info("signaling dropped", "err", redact.Text(err.Error()))
}

// sigState follows our signaling connection: "reconnecting" while resuming.
func (s *Session) sigState(state string) {
	s.mu.Lock()
	if state == "reconnecting" {
		s.reconnAt = time.Now()
	} else {
		s.reconnAt = time.Time{}
	}
	s.mu.Unlock()
	if state == "connected" {
		s.reportSharing()
		s.mu.Lock()
		for _, m := range s.members {
			m.asked = -1
		}
		hasMesh := s.mesh != nil
		s.mu.Unlock()
		if hasMesh {
			s.triggerAutoQuality()
		}
	}
	s.cfg.Log.Info("signaling", "state", state)
	s.changed()
}

func (s *Session) reportSharing() {
	s.shareMu.Lock()
	defer s.shareMu.Unlock()
	s.mu.Lock()
	on, sig := s.src != nil, s.sig
	s.mu.Unlock()
	if sig != nil {
		sig.Sharing(on)
	}
}

func (s *Session) start(sig *sigclient.Client) (*Session, error) {
	s.mu.Lock()
	s.sig = sig
	s.mu.Unlock()
	for _, p := range sig.Welcome.Peers {
		if p.PeerID == sig.Welcome.PeerID {
			continue // never ourselves
		}
		s.members[p.PeerID] = &Member{ID: p.PeerID, Name: p.Name, State: "connecting", Quality: "auto", asked: -1, Volume: 1, KeyChanged: s.keyChanged(p.Name, p.IDKey)}
	}
	mesh, err := rtc.New(sig, rtc.Options{
		OnVideo: s.pushVideo,
		OnAudio: s.pushAudio,
		OnPeer:  s.peerEvent,
		OnJoined: func(id, name string) {
			s.playSound(media.SoundPeerJoined)
		},
		OnViewerWatching: func(id string) {
			s.playSound(media.SoundViewerWatching)
		},
		DefaultOff: !s.feeds.AutoWatch(),
		OnKeyframe: s.forceKeyframe,
		OnTopology: s.changed,
		OnOwner:    func(string) { s.changed() },
		OnRenamed: func(id, name string) {
			s.mu.Lock()
			if m := s.members[id]; m != nil {
				m.Name = name
				if s.mesh != nil {
					m.KeyChanged = m.KeyChanged || s.keyChanged(name, s.mesh.IDKey(id))
				}
			}
			s.mu.Unlock()
			s.changed()
		},
		OnKeyChanged: s.keyChangedEvent,
		OnKicked: func(by string, ban bool) {
			s.mu.Lock()
			s.endReason = kickedReason(by, ban)
			s.mu.Unlock()
		},
		OnEncrypted:      s.encrypted,
		OnEncryptRefused: s.encryptRefused,
		OnE2EEDowngrade:  s.e2eeDowngrade,
		OnRelayRefused: func() {
			s.mu.Lock()
			s.relayRefused = true
			s.mu.Unlock()
			s.changed()
		},
		OnRenditions:  s.setRenditions,
		CanEncode:     s.canEncode,
		NewTranscoder: s.newTranscoder,
		UploadKbps:    s.cfg.UploadKbps,
		SpeedTest:     s.cfg.SpeedTest,
		OnSending:     s.gotSending,
		OnVerify:      func(string) { go s.refreshVia() },
		OnHighFPS: func(fps int) {
			s.mu.Lock()
			s.bwFPS = fps
			s.mu.Unlock()
			s.applyHighFPS()
		},
		OnLowBitrate: func(kbps int) {
			s.mu.Lock()
			src := s.src
			s.mu.Unlock()
			if src != nil {
				src.SetBitrate(media.Low, kbps)
			}
		},
		OnBitrate: func(layer, kbps int) {
			s.mu.Lock()
			src := s.src
			s.mu.Unlock()
			if src != nil {
				src.SetBitrate(layer, kbps)
			}
		},
		Identity:   s.cfg.Identity,
		ForceRelay: s.cfg.Relay,
		Build:      buildOf(s.cfg.Client),
		CPUFree: func() int {
			cpuMeterOnce.Do(func() { cpuMeter = load.NewMeter(10 * time.Second) })
			return int(100 - 100*cpuMeter.Busy())
		},
		Headless: s.cfg.NoPlayback,
		Port:     s.cfg.Port,
		Log:      s.cfg.Log,
	})
	if err != nil {
		sig.Leave()
		return nil, err
	}
	mesh.SetOriginalOnly(s.cfg.OriginalOnly)
	s.mu.Lock()
	s.mesh = mesh
	s.mu.Unlock()
	s.syncMeshShareConfig()
	go func() {
		<-mesh.Done()
		sigErr := mesh.SignalingErr()
		if sigclient.ResumeFailed(sigErr) {
			s.mu.Lock()
			s.lostSeat = &proto.ReplaceSeat{
				PeerID: s.sig.Welcome.PeerID,
				Token:  s.sig.Welcome.Resume,
			}
			if sigclient.SlotLost(sigErr) {
				s.slotLost = true
				if s.endReason == "" {
					s.endReason = "The server lost your place in the room (it restarted). Join again with the link."
				}
			} else if !sigclient.IsAnyServerError(sigErr) {
				s.resumeLost = true
			}
			s.mu.Unlock()
		}
		s.Close()
	}()
	go s.watchDecoders()
	go s.watchVisibility()
	go s.watchWaiting()
	go s.watchHearing()
	go s.watchAudioCapture()
	cpuMeterOnce.Do(func() { cpuMeter = load.NewMeter(10 * time.Second) })
	if s.cfg.Metrics != nil {
		go s.recordMetrics()
	}
	return s, nil
}

// cpuMeter measures our CPU use for rendition admission.
var (
	cpuMeterOnce sync.Once
	cpuMeter     *load.Meter
)

// canEncode reports whether one more encoder fits: a hardware encoder, or
// under half of all cores busy over the last 10 s.
func (s *Session) canEncode() bool {
	if s.cfg.CanEncode != nil {
		return s.cfg.CanEncode()
	}
	s.mu.Lock()
	enc := s.encoder
	s.mu.Unlock()
	if enc == "" {
		if e, err := media.PickEncoder(s.cfg.Encoder); err == nil {
			enc = e.Factory()
		}
	}
	if media.IsHardware(enc) {
		return true
	}
	cpuMeterOnce.Do(func() { cpuMeter = load.NewMeter(10 * time.Second) })
	busy := cpuMeter.Busy()
	ok := busy < 0.5
	if s.headroom.changed(ok, time.Now()) {
		s.cfg.Log.Info("encoder headroom", "encoder", enc, "busy", busy, "ok", ok)
	}
	return ok
}

const headroomLogEvery = time.Minute

// headroomLog decides when canEncode logs: it asks every second with a
// software encoder.
type headroomLog struct {
	mu     sync.Mutex
	logged bool
	ok     bool
	at     time.Time
}

// changed reports whether to log answer ok at now: the first, one that
// differs from the last logged, or headroomLogEvery after it.
func (h *headroomLog) changed(ok bool, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.logged && h.ok == ok && now.Sub(h.at) < headroomLogEvery {
		return false
	}
	h.logged, h.ok, h.at = true, ok, now
	return true
}

// setRenditions (mesh, as a provider of our own video) restarts our source
// with these renditions besides HIGH and LOW.
func (s *Session) setRenditions(heights []int) error {
	s.mu.Lock()
	s.rends = slices.Clone(heights)
	kind := s.srcKind
	s.mu.Unlock()
	if kind == "" {
		return errors.New("not sharing")
	}
	s.cfg.Log.Info("renditions", "heights", heights)
	gen, err := s.startSource(kind)
	if err != nil {
		s.mu.Lock()
		rollback := s.src == nil && s.srcGen == gen && !s.closed
		hook := s.rendRollbackHook
		s.mu.Unlock()
		if rollback {
			// setRenditions runs under mesh's rendition lock, so update mesh/server
			// and rebuild the grid asynchronously if startSource left us with no active source.
			run := func() {
				if s.clearMeshTop(gen) {
					s.reportSharing()
					s.regrid()
					s.windowAudio("")
					s.changed()
				}
			}
			go func() {
				if hook != nil {
					hook(run)
					return
				}
				run()
			}()
		}
	}
	return err
}

// newTranscoder (mesh, as relay) transcodes an origin's top to heights.
func (s *Session) newTranscoder(heights []int, out func(layer int, au []byte, d time.Duration)) (rtc.Transcoder, error) {
	t, err := media.StartTranscoder(heights, s.cfg.Encoder, func(layer int, au media.AccessUnit) {
		out(layer, au.Data, au.Duration)
	})
	if err != nil {
		return nil, err
	}
	go func() {
		if err := <-t.Err; err != nil {
			s.cfg.Log.Error("transcoder stopped", "err", err)
		}
	}()
	return t, nil
}

// gotSending records what a provider sends us of a member, and whether we
// can't see them at all. A top of 0 says they stopped sharing: if we were
// watching them, their tile says so and fades out instead of freezing on
// the last frame.
func (s *Session) gotSending(origin string, height, top int, congested bool) {
	s.mu.Lock()
	m := s.members[origin]
	if m == nil && s.mesh != nil && s.mesh.HasMember(origin) {
		if name := s.mesh.Name(origin); name != "" {
			m = &Member{ID: origin, Name: name, State: "connecting", Quality: "auto", asked: -1, Volume: 1, KeyChanged: s.keyChanged(name, s.mesh.IDKey(origin))}
			s.members[origin] = m
		}
	}
	if m == nil {
		s.mu.Unlock()
		return
	}
	m.Recv, m.Notice = height, ""
	if height == 0 && top > 0 && congested {
		m.Notice = fmt.Sprintf("You can't see %s's stream: its quality is too high for your connection or computer right now.", m.Name)
	}
	m.top = top
	var regrid, autoQ, peerStarted bool
	if top > 0 {
		tr := s.feeds.Apply(origin, feeds.ShareStart)
		peerStarted = tr.StartedSharing
		if tr.NotifyUnwatched {
			s.shareNotice, s.shareNoticePeer = m.Name+" started sharing", origin
		}
		if _, ok := s.stopped[origin]; ok {
			delete(s.stopped, origin)
			regrid = true
		}
		if tr.Prev != tr.Next {
			regrid, autoQ = true, true
		}
		if tr.Next.Watched() {
			if s.players[origin] == nil && !s.closed && s.cfg.View != "none" && !s.cfg.NoPlayback {
				if pl, err := s.newPlayer(origin); err == nil {
					s.players[origin] = pl
					regrid = regrid || pl.Channel != ""
				} else {
					s.cfg.Log.Error("player", "err", err)
				}
			}
			if height == 0 && !congested && m.asked != layerOff {
				m.asked = -1
				autoQ = true
			}
		} else {
			s.stopRemoteVideoLocked(origin)
			if m.asked != layerOff {
				autoQ = true
			}
		}
	} else {
		if s.shareNoticePeer == origin {
			s.shareNotice, s.shareNoticePeer = "", ""
		}
		tr := s.feeds.Apply(origin, feeds.ShareStop)
		if s.stopRemoteVideoLocked(origin) {
			regrid = true
		}
		if tr.Next == feeds.StoppedFading && tr.Prev != feeds.StoppedFading && !s.closed {
			s.stopGen++
			gen := s.stopGen
			s.stopped[origin] = stopInfo{time.Now(), gen}
			time.AfterFunc(stoppedShow, func() { s.fadeStopped(origin, gen) })
			time.AfterFunc(stoppedShow+stoppedFade+100*time.Millisecond, func() { s.dropStopped(origin, gen) })
			s.cfg.Log.Info("peer stopped sharing", "peer", origin)
			regrid = true
		} else if tr.Prev.Sharing() && tr.Next == feeds.Gone && !s.closed {
			s.stopGen++
			gen := s.stopGen
			s.stopped[origin] = stopInfo{time.Now(), gen}
			time.AfterFunc(stoppedGrace+20*time.Millisecond, func() { s.dropStopped(origin, gen) })
		}
		if tr.Prev != tr.Next {
			regrid = true
		}
	}
	s.mu.Unlock()
	if peerStarted {
		s.playSound(media.SoundPeerSharing)
	}
	if regrid {
		s.triggerRegrid()
	}
	if autoQ {
		s.triggerAutoQuality()
	}
	s.changed()
}

func (s *Session) stopRemoteVideoLocked(id string) bool {
	pl := s.players[id]
	if pl == nil {
		return false
	}
	go pl.Stop()
	delete(s.players, id)
	return true
}

func (s *Session) stopRemoteMediaLocked(id string) {
	s.stopRemoteVideoLocked(id)
	if ap := s.aplayers[id]; ap != nil {
		go ap.Stop()
		delete(s.aplayers, id)
	}
}

// fadeStopped fades out the tile of peer id's ended share, unless they
// shared again since.
func (s *Session) fadeStopped(id string, gen int) {
	s.mu.Lock()
	cur := s.stopped[id].gen == gen && s.feeds.State(id) == feeds.StoppedFading && !s.closed
	s.mu.Unlock()
	if !cur {
		return
	}
	s.gridMu.Lock()
	for _, g := range s.grids {
		g.Fade(id, stoppedFade)
	}
	s.gridMu.Unlock()
}

// dropStopped removes the faded tile (or expired grace entry) of peer id's ended share.
func (s *Session) dropStopped(id string, gen int) {
	s.mu.Lock()
	info, ok := s.stopped[id]
	st := s.feeds.State(id)
	fading := ok && info.gen == gen && st == feeds.StoppedFading
	if fading {
		delete(s.stopped, id)
		s.feeds.Apply(id, feeds.FadeDone)
	} else if ok && info.gen == gen && st == feeds.Gone {
		if rem := stoppedGrace - time.Since(info.at); rem > 0 && !s.closed {
			time.AfterFunc(rem, func() { s.dropStopped(id, gen) })
		} else {
			delete(s.stopped, id)
		}
	}
	s.mu.Unlock()
	if fading {
		s.regrid()
		s.applyAutoQuality()
		s.changed()
	}
}

// Decode lag: a decoder that turns less than this share of the access units
// we push into frames, over decodeWindow, can't keep up.
const (
	decodeWindow  = 10 * time.Second
	decodeMinRate = 0.6
)

// watchDecoders asks for a smaller rendition of a member whose video our
// decoder can't keep up with.
func (s *Session) watchDecoders() {
	type mark struct{ pushed, decoded int }
	last := map[string]mark{}
	t := time.NewTicker(decodeWindow)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		s.mu.Lock()
		players := make(map[string]*media.Player, len(s.players))
		for id, pl := range s.players {
			players[id] = pl
		}
		s.mu.Unlock()
		now := map[string]mark{}
		for id, pl := range players {
			p, d := pl.Progress()
			if d < 0 {
				continue
			}
			now[id] = mark{p, d}
			prev, ok := last[id]
			dp, dd := p-prev.pushed, d-prev.decoded
			if ok && dp >= 50 && float64(dd) < decodeMinRate*float64(dp) {
				s.cfg.Log.Warn("decoder falling behind", "peer", id, "pushed", dp, "decoded", dd)
				s.mesh.DecodeLag(id)
			}
		}
		last = now
	}
}

// OnChange registers a callback for membership/source changes (UI push).
func (s *Session) OnChange(f func()) {
	s.mu.Lock()
	s.onChange = f
	s.mu.Unlock()
}

// triggerRegrid schedules regrid in the background, coalescing concurrent
// triggers so at most one background worker runs at a time with one trailing
// pass if another trigger arrived mid-run.
func (s *Session) triggerRegrid() {
	for {
		switch s.regridState.Load() {
		case 2:
			return
		case 1:
			if s.regridState.CompareAndSwap(1, 2) {
				return
			}
		case 0:
			if s.regridState.CompareAndSwap(0, 1) {
				go func() {
					for {
						s.regrid()
						if s.regridState.CompareAndSwap(1, 0) {
							return
						}
						s.regridState.Store(1)
					}
				}()
				return
			}
		}
	}
}

func (s *Session) changed() {
	s.mu.Lock()
	f, windows := s.onChange, s.cfg.View == media.ViewWindow || s.cfg.View == media.ViewGrid
	s.mu.Unlock()
	if windows { // someone left or was renamed: their tile goes or relabels
		s.triggerRegrid()
	}
	if f != nil {
		f()
	}
}

func (s *Session) peerEvent(id, name, state string) {
	s.mu.Lock()
	if state != "gone" && s.mesh != nil && !s.mesh.HasMember(id) {
		s.mu.Unlock()
		return
	}
	reapply := false
	switch state {
	case "connected":
		m := s.members[id]
		if m == nil {
			var key string
			if s.mesh != nil {
				key = s.mesh.IDKey(id)
			}
			m = &Member{ID: id, Name: name, Quality: "auto", asked: -1, Volume: 1, KeyChanged: s.keyChanged(name, key)}
			s.members[id] = m
		}
		m.State = "connected"
		m.asked = -1 // send our explicit cap (high, low or off) on every new connection
		reapply = true
	case "reconnecting":
		if m := s.members[id]; m != nil {
			m.State = "reconnecting"
		}
	case "unreachable": // still in the room; we try again
		m := s.members[id]
		if m == nil {
			m = &Member{ID: id, Name: name, Quality: "auto", asked: -1, Volume: 1}
			s.members[id] = m
		}
		m.State = "unreachable"
	case "untrusted":
		m := s.members[id]
		if m == nil {
			m = &Member{ID: id, Name: name, Quality: "auto", asked: -1, Volume: 1}
			s.members[id] = m
		}
		m.State = "untrusted"
	case "gone":
		delete(s.members, id)
		delete(s.stopped, id) // their tile goes at once
		s.feeds.Apply(id, feeds.Leave)
		if s.shareNoticePeer == id {
			s.shareNotice, s.shareNoticePeer = "", ""
		}
		s.stopRemoteMediaLocked(id)
	}
	s.mu.Unlock()
	if reapply {
		s.triggerAutoQuality()
	}
	s.changed()
}

func (s *Session) keyChanged(name, key string) bool {
	if s.cfg.Known == nil {
		return false
	}
	return s.cfg.Known.Check(name, key)
}

func (s *Session) pushVideo(peer string, au []byte) bool {
	if s.cfg.View == "none" || s.cfg.NoPlayback {
		return true
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return true
	}
	st := s.feeds.State(peer)
	if st == feeds.NotWatched {
		s.mu.Unlock()
		return true
	}
	pl := s.players[peer]
	var regrid, autoQ, notify, peerStarted bool
	if !st.Sharing() {
		if info, ok := s.stopped[peer]; ok && pl == nil && time.Since(info.at) < stoppedGrace {
			s.mu.Unlock()
			return true // in flight when they stopped
		}
		delete(s.stopped, peer)
		tr := s.feeds.Apply(peer, feeds.ShareStart)
		peerStarted = tr.StartedSharing
		if tr.NotifyUnwatched {
			name := peer
			if m := s.members[peer]; m != nil && m.Name != "" {
				name = m.Name
			}
			s.shareNotice, s.shareNoticePeer = name+" started sharing", peer
			notify = true
		}
		if !tr.Next.Watched() {
			s.stopRemoteVideoLocked(peer)
			s.mu.Unlock()
			if peerStarted {
				s.playSound(media.SoundPeerSharing)
			}
			s.triggerAutoQuality()
			if notify {
				s.changed()
			}
			return true
		}
		regrid, autoQ = true, true
	}
	if pl == nil {
		var err error
		if pl, err = s.newPlayer(peer); err != nil {
			s.mu.Unlock()
			s.cfg.Log.Error("player", "err", err)
			return true
		}
		s.players[peer] = pl
		regrid = regrid || pl.Channel != ""
	}
	s.mu.Unlock()
	if peerStarted {
		s.playSound(media.SoundPeerSharing)
	}
	if regrid {
		s.triggerRegrid()
	}
	if autoQ {
		s.triggerAutoQuality()
	}
	if notify {
		s.changed()
	}
	return pl.Push(au)
}

// viewLocked is how a new player shows its stream (mu held): video windows
// (main or pop-out) show it through a Grid, which draws the tile controls.
func (s *Session) viewLocked() media.ViewKind {
	if s.cfg.View == media.ViewWindow {
		return media.ViewGrid
	}
	return s.cfg.View
}

// Video windows start at this size; our own preview's pop-out is smaller.
const (
	windowW, windowH         = 1280, 720
	selfWindowW, selfWindowH = 480, 270
)

// How our own preview shows (Config.SelfView).
const (
	// SelfViewCorner: a small picture in the main window's top right
	// corner, over the others' streams (it fills the window alone).
	SelfViewCorner = "corner"
	// SelfViewTile: a tile like the others', at PreviewBigW x PreviewBigH.
	SelfViewTile = "tile"
	// SelfViewWindow: popped out into a small window of its own.
	SelfViewWindow = "window"
	// SelfViewHidden: not shown (the eye is closed).
	SelfViewHidden = "hidden"
)

// regrid syncs the main streaming window (key "") and any pop-out windows
// (key feedID) with the per-feed state machine, and opens or closes our
// capture's preview valve. It rebuilds a window only when its tile set or
// pinned layout changed.
func (s *Session) regrid() {
	s.gridMu.Lock()
	defer s.gridMu.Unlock()
	defer func() { s.nGrids.Store(int32(len(s.grids))) }()

	s.mu.Lock()
	src := s.src
	preview := src != nil && !s.closed && s.feeds.Watched(feeds.Self) && s.cfg.View != "none" && !s.cfg.NoPlayback
	s.previewOn = preview
	selfSt := s.feeds.State(feeds.Self)
	pip := selfSt == feeds.InMain && !s.selfTile
	bigPreview := !pip
	compose := s.cfg.View == media.ViewWindow || s.cfg.View == media.ViewGrid || s.gridView != ""

	var mainTiles []media.Tile
	popTiles := map[string]media.Tile{}
	if !s.closed && compose {
		makeTile := func(id string, st feeds.State) (media.Tile, bool) {
			if id == feeds.Self {
				if !preview {
					return media.Tile{}, false
				}
				return media.Tile{
					Channel:   s.selfCh, // the big one: see below
					Label:     i18n.L("You"),
					ID:        feeds.Self,
					Self:      true,
					Pinned:    st == feeds.Pinned,
					PoppedOut: st == feeds.PoppedOut,
					PiP:       pip,
				}, true
			}
			m := s.members[id]
			if st == feeds.StoppedFading {
				if m == nil {
					return media.Tile{}, false
				}
				lbl := m.Name
				if tag := identity.Tag(s.mesh.IDKey(id)); tag != "" {
					lbl += "#" + tag
				}
				return media.Tile{Label: lbl, ID: id, Stopped: true}, true
			}
			pl := s.players[id]
			if pl == nil || pl.Channel == "" {
				return media.Tile{}, false
			}
			t := media.Tile{
				Channel:   pl.Channel,
				Label:     id,
				ID:        id,
				Pinned:    st == feeds.Pinned,
				PoppedOut: st == feeds.PoppedOut,
			}
			if m != nil {
				t.Label, t.Muted, t.Volume = m.Name, m.Muted, m.Volume
			}
			if tag := identity.Tag(s.mesh.IDKey(id)); tag != "" {
				t.Label += "#" + tag
			}
			t.Via, t.ViaReencoded, t.ViaCheck = s.viaOf(id)
			return t, true
		}
		for _, id := range s.feeds.MainFeeds() {
			if t, ok := makeTile(id, s.feeds.State(id)); ok {
				mainTiles = append(mainTiles, t)
			}
		}
		for _, id := range s.feeds.PopOuts() {
			if t, ok := makeTile(id, feeds.PoppedOut); ok {
				popTiles[id] = t
			}
		}
		// The corner picture is small, unless alone (then it fills the
		// window); as a tile or in its own window our preview is big.
		if pip && len(mainTiles) == 1 {
			bigPreview = true
		}
		for i := range mainTiles {
			if mainTiles[i].Self && bigPreview {
				mainTiles[i].Channel = media.PreviewBigChannel(s.selfCh)
			}
		}
		if t, ok := popTiles[feeds.Self]; ok {
			t.Channel = media.PreviewBigChannel(s.selfCh)
			popTiles[feeds.Self] = t
		}
	}
	s.previewBig = bigPreview
	s.mu.Unlock()

	if src != nil {
		src.SetPreviewBig(bigPreview)
		src.SetPreview(preview)
		s.updateCaptureIdle()
	}
	if !compose {
		return
	}

	sort.Slice(mainTiles, func(i, j int) bool {
		if mainTiles[i].Self != mainTiles[j].Self {
			return !mainTiles[i].Self
		}
		if a, b := strings.ToLower(mainTiles[i].Label), strings.ToLower(mainTiles[j].Label); a != b {
			return a < b
		}
		return mainTiles[i].ID < mainTiles[j].ID
	})

	want := map[string]media.GridConfig{}
	if len(mainTiles) > 0 {
		want[""] = media.GridConfig{Tiles: mainTiles}
	}
	popIDs := make([]string, 0, len(popTiles))
	for id, t := range popTiles {
		want[id] = media.GridConfig{Tiles: []media.Tile{t}, Width: windowW, Height: windowH}
		popIDs = append(popIDs, id)
	}
	slices.Sort(popIDs)

	if s.grids == nil {
		s.grids, s.gridKeys = map[string]*media.Grid{}, map[string]string{}
		s.wins, s.winStop = map[string]media.Window{}, map[media.Window]chan struct{}{}
		s.winMeta = map[media.Window]winMeta{}
	}
	changed := false
	for k, g := range s.grids {
		if _, ok := want[k]; !ok {
			g.Stop()
			delete(s.grids, k)
			delete(s.gridKeys, k)
			changed = true
		}
	}
	// Windows no key wants any more go to keys that lack one; only left-over
	// ones close (popping in or out reuses an open window when possible).
	// Our preview's small window closes rather than become another's.
	var free, small []media.Window
	for k, w := range s.wins {
		if _, ok := want[k]; !ok {
			if k == feeds.Self {
				small = append(small, w)
			} else {
				free = append(free, w)
			}
			delete(s.wins, k)
			changed = true
		}
	}
	order := append([]string{""}, popIDs...)
	for _, k := range order {
		cfg, ok := want[k]
		if !ok {
			continue
		}
		title := windowTitle(k, cfg)
		ww, wh := windowW, windowH
		if k == feeds.Self {
			ww, wh = selfWindowW, selfWindowH
		}
		if s.wins[k] == nil && s.openWindow != nil {
			if len(free) > 0 && k != feeds.Self { // ours opens small, so new
				s.wins[k], free = free[0], free[1:]
			} else if w, err := s.openWindow(title, ww, wh); err == nil {
				s.wins[k] = w
				stop := make(chan struct{})
				s.winStop[w] = stop
				go s.watchWindow(w, stop)
			} else {
				s.cfg.Log.Warn("own video window", "err", err)
			}
			changed = true
		}
		if w := s.wins[k]; w != nil {
			meta := s.winMeta[w]
			if !meta.set || meta.title != title {
				w.SetTitle(title)
				meta.title = title
			}
			meta.set = true
			s.winMeta[w] = meta
		}
		cfg.Window = s.wins[k]
		if s.regridLocked(k, cfg) {
			changed = true
		}
	}
	for _, w := range append(free, small...) {
		s.destroyWindowLocked(w)
	}
	if changed {
		s.triggerAutoQuality()
	}
}

func (s *Session) destroyWindowLocked(w media.Window) {
	if stop := s.winStop[w]; stop != nil {
		close(stop)
		delete(s.winStop, w)
	}
	delete(s.winMeta, w)
	w.Destroy()
}

// windowTitle names the main streaming window or a pop-out window.
func windowTitle(k string, cfg media.GridConfig) string {
	if k != "" && len(cfg.Tiles) == 1 {
		return "Bellion Share: " + cfg.Tiles[0].Label
	}
	return "Bellion Share"
}

// watchWindow handles the user closing w: closing the main streaming window
// stops watching the streams it shows (the eye watches them again); closing
// a pop-out window returns its stream to the main window.
func (s *Session) watchWindow(w media.Window, stop <-chan struct{}) {
	for {
		select {
		case <-w.Closed():
			var closedKey string
			var wasOpen bool
			s.gridMu.Lock()
			delete(s.winStop, w)
			delete(s.winMeta, w)
			for k, v := range s.wins {
				if v != w {
					continue
				}
				closedKey = k
				wasOpen = true
				if g := s.grids[k]; g != nil {
					g.Stop()
				}
				delete(s.grids, k)
				delete(s.gridKeys, k)
				delete(s.wins, k)
				s.nGrids.Store(int32(len(s.grids)))
				s.cfg.Log.Info("video window closed", "window", k)
			}
			if wasOpen {
				s.mu.Lock()
				s.closeWindowFeedsLocked(closedKey)
				s.mu.Unlock()
			}
			s.gridMu.Unlock()
			w.Destroy()
			if !wasOpen {
				return
			}
			if closedKey == feeds.Self {
				s.selfViewChanged()
			}
			s.regrid()
			s.applyAutoQuality()
			s.changed()
			return
		case <-stop:
			return
		case <-s.done:
			return
		}
	}
}

// regridLocked (re)starts video window k (gridMu held). Returns true if rebuilt.
func (s *Session) regridLocked(k string, cfg media.GridConfig) bool {
	type shown struct { // mute/volume/poppedOut update in place via SetState
		channel, label, id         string
		self, pinned, stopped, pip bool
		selfOut                    bool // our preview's buttons depend on it
	}
	var what []shown
	for _, t := range cfg.Tiles {
		what = append(what, shown{t.Channel, t.Label, t.ID, t.Self, t.Pinned, t.Stopped, t.PiP, t.Self && t.PoppedOut})
	}
	// The frame rate changes in place (SetFPS), so it isn't in the key.
	cfg.FPS = windowRate(s.gridFast.Load())
	key := fmt.Sprint(cfg.Rows, cfg.Cols, what, fmt.Sprintf("%p", cfg.Window))
	if g := s.grids[k]; g != nil {
		if key == s.gridKeys[k] {
			for _, t := range cfg.Tiles {
				g.SetState(t.ID, t.Muted, t.Volume, t.Pinned, t.PoppedOut)
				g.SetVia(t.ID, t.Via, t.ViaReencoded, t.ViaCheck)
			}
			g.SetFPS(cfg.FPS)
			return false
		}
		g.Stop()
		delete(s.grids, k)
	}
	s.gridKeys[k] = key
	cfg.View, cfg.OnControl = media.ViewWindow, s.control
	if s.gridView != "" {
		cfg.View = s.gridView
	}
	g, err := media.StartGrid(cfg)
	if err != nil {
		s.cfg.Log.Error("video window", "err", err)
		return false
	}
	s.grids[k] = g
	if cfg.Window != nil && !g.InWindow() {
		// No sink draws into our windows here: let sinks open their own
		// from now on, and drop ours (it would stay empty).
		s.cfg.Log.Warn("own video windows unusable", "sink", g.Sink)
		s.openWindow = nil
		for wk, w := range s.wins {
			s.destroyWindowLocked(w)
			delete(s.wins, wk)
		}
	}
	if !g.InWindow() {
		go s.watchGridWindow(k, g)
	}
	if k == "" {
		r, c := media.GridSize(len(cfg.Tiles), cfg.Rows, cfg.Cols)
		s.cfg.Log.Info("grid window", "streams", len(cfg.Tiles), "rows", r, "cols", c, "pinned", s.pinnedID(), "sink", g.Sink)
	}
	return true
}

// closeWindowFeedsLocked applies the user closing video window k: a pop-out
// returns its feed to the main window; closing the main streaming window ("")
// stops watching the streams it shows (EyeToggle: NotWatched, or Gone for
// StoppedFading), sound included. Runs with gridMu and mu held, so no
// concurrent regrid() can reopen the window before feeds reflect the close.
func (s *Session) closeWindowFeedsLocked(k string) {
	if s.closed {
		return
	}
	if k != "" {
		s.feeds.Apply(k, feeds.PopOutClosed)
		return
	}
	ids := s.feeds.MainFeeds()
	for _, id := range ids {
		tr := s.feeds.Apply(id, feeds.EyeToggle)
		if id != feeds.Self && !tr.Next.Watched() {
			if tr.Prev != feeds.StoppedFading {
				delete(s.stopped, id)
			}
			s.stopRemoteMediaLocked(id)
		}
	}
	if len(ids) > 0 {
		s.cfg.Log.Info("main video window closed by the user: stopped watching", "streams", len(ids))
	}
}

func (s *Session) watchGridWindow(k string, g *media.Grid) {
	select {
	case err := <-g.Err:
		if err == nil {
			return
		}
	case <-g.Done():
		return
	case <-s.done:
		return
	}
	s.gridMu.Lock()
	if s.grids[k] != g {
		s.gridMu.Unlock()
		return
	}
	g.Stop()
	delete(s.grids, k)
	delete(s.gridKeys, k)
	s.nGrids.Store(int32(len(s.grids)))
	s.mu.Lock()
	s.closeWindowFeedsLocked(k)
	s.mu.Unlock()
	s.gridMu.Unlock()
	if k == feeds.Self {
		s.selfViewChanged()
	}
	s.regrid()
	s.applyAutoQuality()
	s.changed()
}

func (s *Session) pinnedID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.feeds.PinnedFeed()
}

// ToggleWatch toggles the eye on feed id ("self" for our own preview, or a
// remote peer ID). Not watching a remote peer stops their video; turning
// watching back on puts the stream in the main window.
func (s *Session) ToggleWatch(id string) error {
	if id == feeds.Self {
		s.mu.Lock()
		tr := s.feeds.Apply(feeds.Self, feeds.EyeToggle)
		s.mu.Unlock()
		if tr.Prev == tr.Next {
			return nil
		}
		s.selfViewChanged()
		s.regrid()
		s.changed()
		return nil
	}
	s.mu.Lock()
	if s.members[id] == nil {
		s.mu.Unlock()
		return fmt.Errorf("no peer %s", id)
	}
	tr := s.feeds.Apply(id, feeds.EyeToggle)
	if tr.Prev == tr.Next {
		s.mu.Unlock()
		return nil
	}
	dismissedStopped := tr.Prev == feeds.StoppedFading && tr.Next == feeds.Gone
	if !tr.Next.Watched() {
		if dismissedStopped {
			s.stopped[id] = stopInfo{at: time.Now(), gen: s.stopped[id].gen}
		} else {
			delete(s.stopped, id)
		}
		s.stopRemoteMediaLocked(id)
	} else {
		if s.shareNoticePeer == id {
			s.shareNotice, s.shareNoticePeer = "", ""
		}
		if s.players[id] == nil && !s.closed && s.cfg.View != "none" && !s.cfg.NoPlayback {
			if pl, err := s.newPlayer(id); err == nil {
				s.players[id] = pl
			} else {
				s.cfg.Log.Error("player", "err", err)
			}
		}
	}
	s.mu.Unlock()
	s.regrid()
	if dismissedStopped {
		// Refresh stoppedGrace after regrid tears down the GStreamer pipeline
		// (which can take >1s under -race) if the peer hasn't started sharing again,
		// and schedule cleanup once stoppedGrace expires.
		s.mu.Lock()
		if s.feeds.State(id) == feeds.Gone {
			if info, ok := s.stopped[id]; ok {
				info.at = time.Now()
				s.stopped[id] = info
				if !s.closed {
					gen := info.gen
					time.AfterFunc(stoppedGrace+20*time.Millisecond, func() { s.dropStopped(id, gen) })
				}
			}
		}
		s.mu.Unlock()
	}
	s.applyAutoQuality()
	s.changed()
	return nil
}

// PopOut pops feed id ("self" or a peer ID) out into its own window, or back
// into the main streaming window if already popped out.
func (s *Session) PopOut(id string) error {
	s.mu.Lock()
	if id != feeds.Self && s.members[id] == nil {
		s.mu.Unlock()
		return fmt.Errorf("no peer %s", id)
	}
	tr := s.feeds.Apply(id, feeds.PopOut)
	s.mu.Unlock()
	if tr.Prev == tr.Next {
		return nil
	}
	if id == feeds.Self {
		s.selfViewChanged()
	}
	s.regrid()
	s.applyAutoQuality()
	s.changed()
	return nil
}

// Pin pins or unpins feed id ("self" or a peer ID) in the main window.
func (s *Session) Pin(id string) error {
	s.mu.Lock()
	if id != feeds.Self && s.members[id] == nil {
		s.mu.Unlock()
		return fmt.Errorf("no peer %s", id)
	}
	tr := s.feeds.Apply(id, feeds.Pin)
	if id == feeds.Self && tr.Next == feeds.Pinned {
		s.selfTile = true // pinned, it is a tile; unpinned it stays one
	}
	s.mu.Unlock()
	if tr.Prev == tr.Next {
		return nil
	}
	if id == feeds.Self {
		s.selfViewChanged()
	}
	s.regrid()
	s.applyAutoQuality()
	s.changed()
	return nil
}

// ToggleSelfTile turns our preview in the main window from the corner
// picture into a tile like the others' (at PreviewBigW x PreviewBigH), or
// back (unpinning it).
func (s *Session) ToggleSelfTile() {
	s.mu.Lock()
	st := s.feeds.State(feeds.Self)
	if st != feeds.InMain && st != feeds.Pinned {
		s.mu.Unlock()
		return
	}
	if st == feeds.Pinned {
		s.feeds.Apply(feeds.Self, feeds.Pin)
		s.selfTile = false
	} else {
		s.selfTile = !s.selfTile
	}
	s.mu.Unlock()
	s.selfViewChanged()
	s.regrid()
	s.applyAutoQuality()
	s.changed()
}

// SelfView is how our own preview shows now (a SelfView* value).
func (s *Session) SelfView() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selfViewLocked()
}

func (s *Session) selfViewLocked() string {
	switch st := s.feeds.State(feeds.Self); {
	case st == feeds.NotWatched:
		return SelfViewHidden
	case st == feeds.PoppedOut:
		return SelfViewWindow
	case st == feeds.Gone: // not sharing: as it was set
		return s.selfView
	case s.selfTile:
		return SelfViewTile
	}
	return SelfViewCorner
}

// selfViewChanged keeps how our preview shows after the user changed it.
func (s *Session) selfViewChanged() {
	s.mu.Lock()
	v := s.selfViewLocked()
	changed := v != s.selfView
	s.selfView = v
	f := s.cfg.OnSelfView
	s.mu.Unlock()
	if changed && f != nil {
		f(v)
	}
}

// SetOriginalOnly updates "Only accept original video (no re-encoded
// copies from relays)".
func (s *Session) SetOriginalOnly(on bool) {
	s.mu.Lock()
	s.cfg.OriginalOnly = on
	s.mu.Unlock()
	s.mesh.SetOriginalOnly(on)
}

// newPlayer starts a player for origin's video whose decoded frames are
// checked against origin's fingerprints when they come through a relay.
func (s *Session) newPlayer(origin string) (*media.Player, error) {
	pl, err := media.StartPlayer(s.viewLocked())
	if err == nil {
		mesh := s.mesh
		pl.SetOnPrint(func(h uint64) { mesh.ViewPrint(origin, h) })
	}
	return pl, err
}

// viaOf is the relay origin's video comes to us through ("" = none),
// whether it re-encodes it, and how it checks out: ok, unverified or
// altering.
func (s *Session) viaOf(origin string) (relay string, reencoded bool, check string) {
	v := s.mesh.RelayView(origin)
	if v.Relay == "" {
		return "", false, ""
	}
	switch v.Verify {
	case rtc.VerifyOK:
		check = "ok"
	case rtc.VerifyAltering:
		check = "altering"
	default:
		check = "unverified"
	}
	return s.mesh.Name(v.Relay), v.Reencoded, check
}

// refreshVia redraws the tiles when what they say about relays changed.
func (s *Session) refreshVia() {
	s.mu.Lock()
	var ids []string
	for id := range s.players {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	slices.Sort(ids)
	var key strings.Builder
	for _, id := range ids {
		r, re, c := s.viaOf(id)
		fmt.Fprintf(&key, "%s %s %t %s;", id, r, re, c)
	}
	s.mu.Lock()
	same := s.viaKey == key.String()
	s.viaKey = key.String()
	s.mu.Unlock()
	if !same {
		s.regrid()
		s.changed()
	}
}

// SetAutoWatch updates "Start watching new streams automatically" for
// subsequent remote shares in this session.
func (s *Session) SetAutoWatch(on bool) {
	s.mu.Lock()
	s.feeds.SetAutoWatch(on)
	if on {
		s.shareNotice, s.shareNoticePeer = "", ""
	}
	s.mu.Unlock()
	s.mesh.SetDefaultOff(!on)
	s.applyAutoQuality()
	s.changed()
}

// SetPlaySounds turns call notification chimes on or off for this session.
func (s *Session) SetPlaySounds(on bool) {
	s.playSounds.Store(on)
	if !on {
		s.stopSoundPlayer(true)
	}
	s.changed()
}

// PlaySounds reports whether call notification chimes are enabled.
func (s *Session) PlaySounds() bool {
	return s.playSounds.Load()
}

// PlayedSounds returns the sound chimes triggered during this session in
// chronological order (tests).
func (s *Session) PlayedSounds() []media.SoundKind {
	return s.soundGate.Played()
}

// SoundBuffers returns how many raw PCM buffers our GStreamer SoundPlayer has
// delivered to its sink (tests, ViewCount / ViewGrid).
func (s *Session) SoundBuffers() int {
	s.soundMu.Lock()
	base, sp := s.soundBufs, s.splayer
	s.soundMu.Unlock()
	if sp != nil {
		base += sp.Buffers()
	}
	return base
}

func (s *Session) playSound(kind media.SoundKind) {
	if s.cfg.NoPlayback || !s.playSounds.Load() {
		return
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed || !s.soundGate.Allow(kind) {
		return
	}
	s.soundMu.Lock()
	s.soundPend = append(s.soundPend, kind)
	if !s.soundBusy {
		s.soundBusy = true
		go s.drainSounds()
	}
	s.soundMu.Unlock()
}

func (s *Session) drainSounds() {
	for {
		s.soundMu.Lock()
		if len(s.soundPend) == 0 {
			s.soundBusy = false
			s.soundMu.Unlock()
			return
		}
		kind := s.soundPend[0]
		s.soundPend = s.soundPend[1:]
		sp := s.splayer
		s.soundMu.Unlock()

		if !s.playSounds.Load() {
			continue
		}
		if sp == nil {
			s.mu.Lock()
			closed := s.closed
			sink := s.audioSink()
			s.mu.Unlock()
			if closed || sink == "fakesink sync=false" {
				continue
			}
			created, err := media.StartSoundPlayer(sink)
			if err != nil {
				s.cfg.Log.Warn("sound player", "err", err)
				continue
			}
			s.soundMu.Lock()
			s.mu.Lock()
			nowClosed := s.closed
			curSink := s.audioSink()
			s.mu.Unlock()
			if nowClosed || !s.playSounds.Load() || curSink != sink {
				s.soundMu.Unlock()
				created.Stop()
				continue
			}
			if s.splayer == nil {
				s.splayer = created
			} else {
				created.Stop()
			}
			sp = s.splayer
			s.soundMu.Unlock()
		}
		if sp != nil {
			sp.Play(kind)
		}
	}
}

func (s *Session) stopSoundPlayer(dropPending bool) {
	s.soundMu.Lock()
	sp := s.splayer
	s.splayer = nil
	if dropPending {
		s.soundPend = nil
	}
	s.soundMu.Unlock()
	if sp != nil {
		sp.Stop()
		n := sp.Buffers()
		s.soundMu.Lock()
		s.soundBufs += n
		s.soundMu.Unlock()
	}
}

// control handles a button clicked on tile id's overlay bar.
func (s *Session) control(id string, c media.Control, v float64) {
	switch c {
	case media.ControlEye:
		if err := s.ToggleWatch(id); err != nil {
			s.cfg.Log.Warn("video window button", "peer", id, "button", c, "err", err)
		}
		return
	case media.ControlPopOut:
		if err := s.PopOut(id); err != nil {
			s.cfg.Log.Warn("video window button", "peer", id, "button", c, "err", err)
		}
		return
	case media.ControlPin:
		if err := s.Pin(id); err != nil {
			s.cfg.Log.Warn("video window button", "peer", id, "button", c, "err", err)
		}
		return
	case media.ControlExpand:
		if id == feeds.Self {
			s.ToggleSelfTile()
		}
		return
	}
	s.mu.Lock()
	m := s.members[id]
	if m == nil {
		s.mu.Unlock()
		return
	}
	quality, volume, muted := m.Quality, m.Volume, m.Muted
	s.mu.Unlock()
	switch c {
	case media.ControlMute:
		muted = !muted
	case media.ControlVolume:
		volume = v
		if v > 0 {
			muted = false
		}
	default:
		return
	}
	if quality == "" {
		quality = "auto"
	}
	if err := s.SetPeer(id, quality, volume, muted); err != nil {
		s.cfg.Log.Warn("video window button", "peer", id, "button", c, "err", err)
		return
	}
	s.cfg.Log.Info("video window button", "peer", id, "button", c, "muted", muted, "quality", quality)
}

// PreviewFrames is how many frames our capture has sent to the self-preview
// tile while preview is watched (tests; -1 if not sharing or preview hidden).
func (s *Session) PreviewFrames() int {
	s.mu.Lock()
	src, on := s.src, s.previewOn
	s.mu.Unlock()
	if src == nil || !on {
		return -1
	}
	return src.PreviewFrames()
}

func (s *Session) audioSink() string {
	if s.cfg.View == media.ViewCount || s.cfg.View == media.ViewGrid {
		return "count"
	}
	if s.cfg.View == "none" {
		return "fakesink sync=false"
	}
	return audio.PlaybackSink(s.output)
}

// watchingLocked reports whether we watch peer id's stream (mu held).
func (s *Session) watchingLocked(id string) bool {
	st := s.feeds.State(id)
	return st != feeds.NotWatched && (st.Watched() || s.feeds.AutoWatch())
}

func (s *Session) pushAudio(peer string, frame []byte) {
	if s.cfg.NoPlayback {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.feeds.State(peer) == feeds.NotWatched { // not watching their share: not hearing it either
		s.mu.Unlock()
		return
	}
	ap := s.aplayers[peer]
	if ap == nil {
		var err error
		if ap, err = media.StartAudioPlayer(s.audioSink()); err != nil {
			s.mu.Unlock()
			s.cfg.Log.Error("audio player", "err", err)
			return
		}
		s.aplayers[peer] = ap
		if m := s.members[peer]; m != nil {
			ap.SetVolume(m.gain())
		}
	}
	s.mu.Unlock()
	ap.Push(frame)
}

// SetAudio chooses what audio we share. Mode "test" sends beeps
// (media.TestAudio); "system", "apps" and "window" capture apps' audio.
// Audio can go out without video.
func (s *Session) SetAudio(sel audio.Selection) error {
	s.mu.Lock()
	s.audioBack = audio.Selection{}
	s.mu.Unlock()
	return s.setAudio(sel)
}

// setAudio is SetAudio for our own changes: it keeps audioBack.
func (s *Session) setAudio(sel audio.Selection) error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	var desc string // capture to run; "" = none
	switch sel.Mode {
	case "none":
	case "test":
		desc = media.TestAudio
	case "system", "apps", "window":
		sharer, err := s.ensureSharer()
		if err != nil {
			return err
		}
		if err := sharer.Select(sel); err != nil {
			s.cfg.Log.Warn("audio links", "err", err)
		}
		desc = string(sharer.Capture())
	default:
		return errors.New("unknown audio mode")
	}
	if sel.Mode != "system" && sel.Mode != "apps" && sel.Mode != "window" {
		s.mu.Lock()
		sharer := s.sharer
		s.mu.Unlock()
		if sharer != nil {
			sharer.Select(audio.Selection{Mode: "none"})
		}
	}

	s.mu.Lock()
	old, oldDesc := s.asrc, s.asrcDesc
	if oldDesc != desc {
		s.asrc, s.asrcDesc, s.alevel = nil, "", nil
	}
	s.mu.Unlock()
	if oldDesc != desc {
		if old != nil {
			old.Stop()
		}
		if desc != "" {
			if err := s.startAudio(desc); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	prev := s.asel
	s.asel = sel
	s.mu.Unlock()
	if prev.Mode != sel.Mode || sel.Mode == "apps" && !slices.Equal(prev.Apps, sel.Apps) || prev.PID != sel.PID {
		if sel.Mode == "test" {
			s.cfg.Log.Info("shared audio", "mode", sel.Mode, "source", "test tone")
		} else {
			s.cfg.Log.Info("shared audio", "mode", sel.Mode, "apps", sel.Apps, "pid", sel.PID)
		}
	}
	s.mesh.SetSharingAudio(sel.Mode != "" && sel.Mode != "none")
	s.changed()
	return nil
}

// audioCaptureEvery is how often whole-system audio looks at which apps
// play: on Windows, while a voice chat app is left out, the capture is a mix
// of the others, so one that starts playing joins it within this time.
const audioCaptureEvery = 3 * time.Second

func (s *Session) watchAudioCapture() {
	t := time.NewTicker(audioCaptureEvery)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		s.RefreshAudio(false)
	}
}

// RefreshAudio rebuilds whole-system audio sharing when what it captures
// changed (or always, with force: e.g. the voice chat setting changed).
func (s *Session) RefreshAudio(force bool) {
	s.mu.Lock()
	sel, sharer, cur := s.asel, s.sharer, s.asrcDesc
	s.mu.Unlock()
	if sharer == nil || sel.Mode != "system" {
		return
	}
	if force || string(sharer.Capture()) != cur {
		if err := s.setAudio(sel); err != nil {
			s.cfg.Log.Warn("shared audio", "err", err)
		}
	}
}

func (s *Session) ensureSharer() (*audio.Sharer, error) {
	s.mu.Lock()
	sharer := s.sharer
	s.mu.Unlock()
	if sharer != nil {
		return sharer, nil
	}
	sharer, err := audio.NewSharer(s.cfg.Log)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		go sharer.Close()
		return nil, errors.New("session closed")
	}
	s.sharer = sharer
	return sharer, nil
}

func (s *Session) startAudio(desc string) error {
	var first sync.Once
	flowing := make(chan struct{})
	src, err := media.StartAudioSource(desc, func(frame []byte, d time.Duration) {
		first.Do(func() { close(flowing) })
		s.mesh.WriteAudio(frame, d)
	})
	if err != nil {
		s.cfg.Log.Error("audio source", "err", err)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		go src.Stop()
		return errors.New("session closed")
	}
	s.asrc, s.asrcDesc = src, desc
	// Capture can fail after the pipeline starts (e.g. wasapi2 loopback);
	// say so, since the peer just hears nothing.
	go func() {
		if err := <-src.Err; err != nil {
			s.cfg.Log.Error("audio source stopped", "err", err)
		}
	}()
	// Opus in-band FEC follows the loss peers report; the level shows in
	// the stats log (silence vs sound).
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for i := 1; ; i++ {
			<-t.C
			var l *media.AudioLevel
			if i%15 == 0 {
				if v, ok := src.Level(); ok {
					l = &v
				}
			}
			s.mu.Lock()
			current := s.asrc == src && !s.closed
			if current && i%15 == 0 {
				s.alevel = l
			}
			s.mu.Unlock()
			if !current {
				return
			}
			src.SetPacketLoss(s.mesh.AudioLossPct())
		}
	}()
	go func() {
		select {
		case <-flowing:
			s.cfg.Log.Info("audio flowing", "source", desc)
		case <-time.After(5 * time.Second):
			s.mu.Lock()
			current := s.asrc == src
			s.mu.Unlock()
			if current {
				s.cfg.Log.Warn("no audio frames after 5s", "source", desc)
			}
		}
	}()
	return nil
}

const (
	layerAuto = 0
	layerLow  = 1
	layerOff  = 2
)

var (
	peerQualityLayer = map[string]int{"auto": layerAuto, "low": layerLow}
	autoQualityLayer = map[string]int{"": layerAuto, "low": layerLow, "off": layerOff}
)

func (m *Member) gain() float64 {
	if m.Muted {
		return 0
	}
	return m.Volume
}

// SetPeer changes our viewer settings for one peer: the best quality we ask
// them to send (auto | low), and their playback volume and mute.
func (s *Session) SetPeer(id, quality string, volume float64, muted bool) error {
	layer, ok := peerQualityLayer[quality]
	if !ok || volume < 0 || volume > 2 {
		return fmt.Errorf("bad peer settings %q %v", quality, volume)
	}
	s.mu.Lock()
	m := s.members[id]
	if m == nil {
		s.mu.Unlock()
		return fmt.Errorf("no peer %s", id)
	}
	m.Quality, m.Volume, m.Muted = quality, volume, muted
	st := s.feeds.State(id)
	if !s.watchingLocked(id) {
		layer = layerOff
	} else {
		layer = max(layer, autoQualityLayer[m.Auto])
	}
	send := m.asked != layer
	m.asked = layer
	ap, gain := s.aplayers[id], m.gain()
	pinned, popped := st == feeds.Pinned, st == feeds.PoppedOut
	s.mu.Unlock()
	if ap != nil {
		ap.SetVolume(gain)
	}
	s.gridMu.Lock()
	for _, g := range s.grids {
		g.SetState(id, muted, volume, pinned, popped)
	}
	s.gridMu.Unlock()
	if send {
		if err := s.mesh.SetMaxLayer(id, layer); err != nil {
			return err
		}
	}
	s.changed()
	return nil
}

// While nobody looks at a stream, we ask its sender for less:
// LOW when grid tiles are smallTileH lines or less (LOW is 360p), nothing
// while every video window is minimized. The sender's switch back brings a
// keyframe.
const (
	smallTileH   = 360
	visibleEvery = 2 * time.Second
)

func (s *Session) watchVisibility() {
	t := time.NewTicker(visibleEvery)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		hidden := media.VideoWindowsMinimized()
		if s.hiddenWins.Swap(hidden) != hidden {
			s.cfg.Log.Info("video windows", "minimized", hidden)
		}
		s.applyAutoQuality() // also covers peers that joined since
		s.refreshVia()
	}
}

// watchWaiting shows a spinner on a tile until its first frame.
// A share of a still window sends no frames for a while, so only the
// first frame counts.
func (s *Session) watchWaiting() {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	var vr viewRates
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		waiting := map[string]bool{}
		decoded := map[string]int{}
		s.mu.Lock()
		for id, pl := range s.players {
			_, d := pl.Progress() // Frames counts the headless view only
			waiting[id] = d == 0 && s.feeds.Watched(id)
			if s.feeds.Watched(id) {
				decoded[id] = d
			}
		}
		s.mu.Unlock()
		s.gridMu.Lock()
		shown := map[string]int{}
		for k, g := range s.grids {
			shown[k] = g.Frames()
		}
		s.gridMu.Unlock()
		fast, ok := vr.update(s.cfg.Log, time.Now(), decoded, shown, s.gridFast.Load())
		if ok {
			s.gridFast.Store(fast)
			s.cfg.Log.Info("video windows frame rate", "fps", windowRate(fast))
		}
		s.gridMu.Lock()
		if ok { // in place: a rebuild flashes the windows black
			for _, g := range s.grids {
				g.SetFPS(windowRate(fast))
			}
		}
		for _, g := range s.grids {
			for id, w := range waiting {
				g.SetWaiting(id, w)
			}
		}
		s.gridMu.Unlock()
	}
}

// triggerAutoQuality schedules applyAutoQuality in the background, coalescing
// concurrent triggers so at most one background worker runs at a time with one
// trailing pass if another trigger arrived mid-run.
func (s *Session) triggerAutoQuality() {
	for {
		switch s.autoQState.Load() {
		case 2:
			return
		case 1:
			if s.autoQState.CompareAndSwap(1, 2) {
				return
			}
		case 0:
			if s.autoQState.CompareAndSwap(0, 1) {
				go func() {
					for {
						s.applyAutoQuality()
						if s.autoQState.CompareAndSwap(1, 0) {
							return
						}
						s.autoQState.Store(1)
					}
				}()
				return
			}
		}
	}
}

// applyAutoQuality asks each peer for the most their stream needs now.
func (s *Session) applyAutoQuality() {
	s.autoQMu.Lock()
	defer s.autoQMu.Unlock()

	hidden := s.hiddenWins.Load()
	small := s.smallTiles.Load()

	minWins := map[string]bool{}
	effH := map[string]int{}
	s.gridMu.Lock()
	for k, w := range s.wins {
		if w != nil && w.Minimized() {
			minWins[k] = true
		}
	}
	for _, g := range s.grids {
		for _, t := range g.Tiles() {
			if t.ID != "" && !t.Self {
				effH[t.ID] = g.EffectiveTileHeight(t.ID)
			}
		}
	}
	s.gridMu.Unlock()

	type ask struct {
		id    string
		layer int
	}
	var asks []ask
	s.mu.Lock()
	mesh := s.mesh
	if mesh == nil {
		s.mu.Unlock()
		return
	}
	for id, m := range s.members {
		st := s.feeds.State(id)
		if st == feeds.NotWatched || (!st.Watched() && !s.feeds.AutoWatch()) {
			m.Auto = ""
			if m.asked != layerOff {
				m.asked = layerOff
				asks = append(asks, ask{id, layerOff})
			}
			continue
		}
		winKey := ""
		if st == feeds.PoppedOut {
			winKey = id
		}
		auto := ""
		switch {
		case hidden || minWins[winKey]:
			auto = "off"
		case small || (effH[id] > 0 && effH[id] <= smallTileH):
			auto = "low"
		}
		m.Auto = auto
		if l := max(peerQualityLayer[m.Quality], autoQualityLayer[auto]); l != m.asked {
			m.asked = l
			asks = append(asks, ask{id, l})
		}
	}
	s.mu.Unlock()
	for _, a := range asks {
		if err := mesh.SetMaxLayer(a.id, a.layer); err != nil {
			s.cfg.Log.Warn("auto quality", "peer", a.id, "err", err)
			s.mu.Lock()
			if m := s.members[a.id]; m != nil {
				m.asked = -1 // try again next time
			}
			s.mu.Unlock()
		}
	}
	if len(asks) > 0 {
		s.changed()
	}
}

// SetOutput plays the call on device ("" = system default). Players restart on
// the new device; the next frame from each peer recreates them.
func (s *Session) SetOutput(device string) {
	s.mu.Lock()
	s.output = device
	old := s.aplayers
	s.aplayers = map[string]*media.AudioPlayer{}
	s.mu.Unlock()
	for _, ap := range old {
		ap.Stop()
	}
	s.stopSoundPlayer(false)
	s.changed()
}

// keyframeMin spaces the keyframes viewers ask for. Every viewer (and,
// since 46, every viewer that lost a packet) asks the one encoder per layer;
// unthrottled, a few lossy viewers kept it making keyframes, which starved
// the frames between them of bits: blocky video and stale patches for
// everyone. A viewer still waiting asks again.
const keyframeMin = time.Second

func (s *Session) forceKeyframe(layer int) {
	now := time.Now()
	s.mu.Lock()
	src := s.src
	if s.keyAt == nil {
		s.keyAt = map[int]time.Time{}
	}
	if now.Sub(s.keyAt[layer]) < keyframeMin {
		s.mu.Unlock()
		s.keys.asked(layer, false)
		return
	}
	s.keyAt[layer] = now
	s.mu.Unlock()
	s.keys.asked(layer, src != nil)
	if src != nil {
		src.ForceKeyframe(layer)
	}
}

// SetSource switches what we share; "" or "none" stops sharing. Peers keep their
// tracks; they just see the new picture from the next keyframe.
func (s *Session) SetSource(kind media.SourceKind) error {
	s.mu.Lock()
	s.srcNote = ""
	s.mu.Unlock()
	if kind == "" || kind == "none" {
		s.srcMu.Lock()
		s.mu.Lock()
		old := s.src
		s.src, s.srcKind, s.encoder, s.rends = nil, "", "", nil
		s.srcRes, s.srcFPS = "", 0
		s.mode = modeForOptions(s.shareOpts, "")
		s.clearFitNoteLocked()
		s.srcGen++
		gen := s.srcGen
		s.previewOn = false
		s.resetResTrials()
		wasSharing := s.feeds.Sharing(feeds.Self)
		s.feeds.Apply(feeds.Self, feeds.ShareStop)
		s.mu.Unlock()
		if old != nil {
			old.Stop()
			s.cfg.Log.Info("stopped sharing")
		}
		s.srcMu.Unlock()
		s.soundGate.ClearKind(media.SoundSelfLive)
		s.clearMeshTop(gen)
		s.reportSharing()
		s.regrid() // the preview goes
		s.windowAudio(kind)
		if wasSharing {
			s.stopAudioWithVideo()
		}
		s.changed()
		return nil
	}
	s.mu.Lock()
	wasSharing := s.feeds.Sharing(feeds.Self)
	s.feeds.Apply(feeds.Self, feeds.ShareStart)
	if !wasSharing { // our preview shows the way it did last
		switch s.selfView {
		case SelfViewWindow:
			s.feeds.Apply(feeds.Self, feeds.PopOut)
		case SelfViewHidden:
			s.feeds.Apply(feeds.Self, feeds.EyeToggle)
		}
	}
	newKind := s.srcKind != kind
	if newKind {
		s.rends = nil // a new source starts with HIGH and LOW only
	}
	s.mu.Unlock()
	if newKind {
		// Not SetTop(0): viewers would show we stopped sharing.
		s.mesh.ResetRenditions()
	}
	gen, err := s.startSource(kind)
	if err != nil {
		if s.clearMeshTop(gen) {
			s.reportSharing()
			s.regrid()
			s.windowAudio("")
			s.changed()
		}
		return err
	}
	if !wasSharing {
		s.playSound(media.SoundSelfLive)
	}
	s.syncMeshShareConfig()
	s.reportSharing()
	s.regrid() // the preview shows
	if !wasSharing {
		s.audioBackWithVideo()
	}
	s.windowAudio(kind)
	return nil
}

// stopAudioWithVideo stops the audio we share as our video stops, so nobody
// keeps sending sound without knowing; audioBackWithVideo brings it back.
// Audio shared on its own (no video) isn't touched.
func (s *Session) stopAudioWithVideo() {
	s.mu.Lock()
	cur := s.asel
	s.mu.Unlock()
	if cur.Mode == "" || cur.Mode == "none" {
		return
	}
	if err := s.setAudio(audio.Selection{Mode: "none"}); err != nil {
		s.cfg.Log.Warn("shared audio", "err", err)
		return
	}
	s.mu.Lock()
	if s.asel.Mode == "none" {
		s.audioBack = cur
	}
	s.mu.Unlock()
	s.cfg.Log.Info("shared audio stopped with the video", "mode", cur.Mode)
}

func (s *Session) audioBackWithVideo() {
	s.mu.Lock()
	back, cur := s.audioBack, s.asel
	s.audioBack = audio.Selection{}
	s.mu.Unlock()
	if back.Mode == "" || (cur.Mode != "" && cur.Mode != "none") {
		return
	}
	if err := s.setAudio(back); err != nil {
		s.cfg.Log.Warn("shared audio", "err", err)
	}
}

func (s *Session) clearMeshTop(gen uint64) bool {
	s.topMu.Lock()
	defer s.topMu.Unlock()
	s.mu.Lock()
	cur := s.src == nil && s.srcGen == gen && !s.closed
	s.mu.Unlock()
	if cur {
		s.mesh.SetTop(0)
	}
	return cur
}

// syncMeshShareConfig pushes our current top height, target FPS, HIGH bitrate,
// floor height, smaller-copy flag, slow-viewer policy, and upload limit to mesh.
// Must NOT be called under s.mu or from startSource (which runs under m.rend.mu
// during setRenditions).
func (s *Session) syncMeshShareConfig() {
	s.topMu.Lock()
	defer s.topMu.Unlock()
	s.mu.Lock()
	res, fps := s.effectiveLocked()
	opts := NormalizeShareOptions(s.shareOpts)
	sharing, kind := s.src != nil, s.srcKind
	s.mu.Unlock()

	top, highKbps := 0, 0
	if sharing {
		sc := opts.SmallerCopy
		layers := media.LayersForOpts(media.LayerOpts{
			Resolution:  res,
			FPS:         fps,
			MinHeight:   opts.MinHeight,
			SmallerCopy: &sc,
		})
		top = layers[media.High].Height
		highKbps = layers[media.High].BitrateKbs
	}
	s.mesh.SetUploadLimit(opts.UploadKbps)
	s.mesh.SetShareConfig(top, fps, highKbps, opts.MinHeight, opts.SmallerCopy, opts.EffectiveSlowViewerFor(kind) == SlowFPS)
}

// effectiveLocked is the resolution and HIGH frame rate we share at: the
// running source's (a camera may give less than asked), else what the
// user chose (s.mu held).
func (s *Session) effectiveLocked() (media.Resolution, int) {
	if s.src != nil && s.srcRes != "" && s.srcFPS > 0 {
		return s.srcRes, s.srcFPS
	}
	return orRes(s.res), NormalizeShareOptions(s.shareOpts).FPS
}

// sharingResLocked is the size the running source shares at, which a
// camera may hold below the choice; the choice when that isn't known
// (s.mu held).
func (s *Session) sharingResLocked() media.Resolution {
	if s.srcRes != "" {
		return s.srcRes
	}
	return orRes(s.res)
}

// clearFitNoteLocked drops the last source's own limit from resNote: a
// screen after a camera shares at the chosen size again (s.mu held).
func (s *Session) clearFitNoteLocked() {
	if s.fitNote != "" && s.resNote == s.fitNote {
		s.resNote = ""
	}
	s.fitNote = ""
}

// SetWindowAudio sets whether sharing a window shares its app's audio (the
// default). Turning it on while a window is shared switches to it now;
// turning it off changes nothing until the next SetSource (the caller sets
// the audio it wants instead).
func (s *Session) SetWindowAudio(on bool) {
	s.mu.Lock()
	s.noWinAudio = !on
	kind := s.srcKind
	s.mu.Unlock()
	if on {
		s.windowAudio(kind)
	}
}

// FollowsWindowAudio reports whether sharing a window shares its app's audio.
func (s *Session) FollowsWindowAudio() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.noWinAudio
}

// windowAudio makes the audio follow what we share: sharing a window shares
// that window's app (and its child processes) unless SetWindowAudio(false);
// when the audio followed a window and we share something else, it turns
// off (it never turns sound on for a screen).
func (s *Session) windowAudio(kind media.SourceKind) {
	pid := capture.WindowPID(string(kind))
	s.mu.Lock()
	cur, off := s.asel, s.noWinAudio
	s.mu.Unlock()
	var want audio.Selection
	switch {
	case pid > 0 && !off:
		want = audio.Selection{Mode: "window", PID: pid}
	case cur.Mode == "window": // not following a window any more
		want = audio.Selection{Mode: "none"}
	default:
		return
	}
	if want.Mode == cur.Mode && want.PID == cur.PID && slices.Equal(want.Apps, cur.Apps) {
		return
	}
	if err := s.setAudio(want); err != nil {
		s.cfg.Log.Warn("window audio", "err", err)
	}
}

// startSource (re)starts the capture of kind at our resolution, share options
// and renditions. It doesn't touch the mesh's top or run regrid synchronously
// (setRenditions runs under the mesh's rendition lock). If starting fails and
// leaves s.src nil, our own feed rolls back to not sharing and queues a
// background regrid + changed.
func (s *Session) startSource(kind media.SourceKind) (uint64, error) {
	gen, err := s.startSourceLocked(kind)
	if err != nil {
		s.mu.Lock()
		stopped := s.src == nil && s.srcGen == gen
		closed := s.closed
		if stopped {
			s.rends = nil
			s.clearFitNoteLocked()
			s.previewOn = false
			s.feeds.Apply(feeds.Self, feeds.ShareStop)
		}
		s.mu.Unlock()
		if stopped {
			s.soundGate.ClearKind(media.SoundSelfLive)
			if !closed {
				s.triggerRegrid()
				s.changed()
			}
		}
	}
	return gen, err
}

func (s *Session) startSourceLocked(kind media.SourceKind) (uint64, error) {
	s.srcMu.Lock()
	defer s.srcMu.Unlock()
	s.mu.Lock()
	old := s.src
	s.src, s.srcKind, s.encoder = nil, "", ""
	s.srcRes, s.srcFPS = "", 0
	s.mode = modeForOptions(s.shareOpts, "") // set again for kind once it runs
	s.srcGen++
	gen := s.srcGen
	res, opts, rends := s.res, NormalizeShareOptions(s.shareOpts), slices.Clone(s.rends)
	trial := s.resTrial != nil
	noEncodeCheck := s.noEncodeCheck
	s.cpuFPS = 0 // a restart (new size or options) gets a fresh check
	s.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	var highAUs, maxSend, maxSendSec atomic.Int64
	sc := opts.SmallerCopy
	// What the source can give: a camera may share below the chosen size
	// and rate; s.res stays the choice, for the next screen.
	fit := media.FitSource(kind, media.LayerOpts{
		Resolution:  orRes(res),
		FPS:         opts.FPS,
		MinHeight:   opts.MinHeight,
		SmallerCopy: &sc,
		Renditions:  rends,
	})
	src, enc, err := media.StartVideoSourceOpts(kind, fit.Opts, s.cfg.Encoder, s.selfCh, func(layer int, au media.AccessUnit) {
		// The encoders wait for this (the appsinks don't drop), so the
		// share stats keep the longest one.
		start := time.Now()
		if layer == media.High {
			highAUs.Add(1)
		}
		s.keys.sent(s.cfg.Log, layer, rtc.HasIDR(au.Data))
		s.mesh.WriteVideo(layer, au.Data, au.Duration)
		took := int64(time.Since(start))
		storeMax(&maxSend, took)
		storeMax(&maxSendSec, took)
	})
	if err != nil {
		return gen, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		src.Stop()
		return gen, errors.New("session closed")
	}
	s.src, s.srcKind, s.encoder = src, kind, enc
	src.SetOnPrint(s.mesh.OwnPrint)
	s.meter.Store(&shareMeter{src, &highAUs, &maxSendSec})
	effRes, effFPS := orRes(fit.Opts.Resolution), fit.Opts.FPS
	s.srcRes, s.srcFPS = effRes, effFPS
	s.mode = modeForOptions(opts, kind)
	// The source's own limit goes in resNote unless a note of ours (the
	// encoder stepped down) is there; the last source's limit goes.
	if s.resNote == "" || s.resNote == s.fitNote {
		s.resNote = fit.Note
	}
	s.fitNote = fit.Note
	s.srcGen++
	gen = s.srcGen
	preview := s.feeds.Watched(feeds.Self) && s.cfg.View != "none" && !s.cfg.NoPlayback
	s.previewOn = preview
	// As regrid last chose: a restart (setRenditions) has no regrid after
	// it, and the corner picture alone shows the big preview.
	big := s.previewBig
	if s.feeds.State(feeds.Self) == feeds.PoppedOut || s.selfTile {
		big = true
	}
	s.mu.Unlock()
	src.SetPreviewBig(big)
	src.SetPreview(preview) // a restart (new resolution) keeps the preview
	s.updateCaptureIdle()
	if effRes != orRes(res) || effFPS != opts.FPS {
		s.cfg.Log.Info("sharing", "source", kind, "resolution", effRes, "fps", effFPS, "chosen", fmt.Sprintf("%s at %d fps", orRes(res), opts.FPS), "note", fit.Note, "encoder", enc)
	} else {
		s.cfg.Log.Info("sharing", "source", kind, "resolution", effRes, "fps", effFPS, "encoder", enc)
	}
	src.SetBitrate(media.Low, s.mesh.LowKbps())
	if opts.UploadKbps > 0 {
		for layer := 0; layer < media.NumLayers; layer++ {
			if kbps := s.mesh.LayerBitrate(layer); kbps > 0 {
				src.SetBitrate(layer, kbps)
			}
		}
	}
	s.applyHighFPS()
	if (effRes != media.Res720 || effFPS > 30 || trial) && !noEncodeCheck {
		go s.checkEncodeRate(src, kind, effRes, &highAUs)
	}
	go s.watchSource(src, kind, effRes, enc, &highAUs, &maxSend)
	s.changed()
	return gen, nil
}

// watchSource stops sharing, with a note for the user, when src fails or the
// window it captures closes (X11 capture keeps running on a dead window).
// shareStatsEvery is how often the log records what we share and how the
// encoder keeps up.
const shareStatsEvery = 30 * time.Second

func (s *Session) watchSource(src *media.VideoSource, kind media.SourceKind, res media.Resolution, enc string, encoded, maxSend *atomic.Int64) {
	s.mu.Lock()
	every, stallAfter, firstFrame, offered := s.watchEvery, s.stallAfter, s.firstFrame, s.offeredHook
	s.mu.Unlock()
	if every <= 0 {
		every = 2 * time.Second
	}
	if stallAfter <= 0 {
		stallAfter = cameraStall
	}
	if firstFrame <= 0 {
		firstFrame = cameraFirstFrame
	}
	if offered == nil { // the camera's own frames: the pacer's repeats would hide a stall
		offered = (*media.VideoSource).CapturedFrames
	}
	t := time.NewTicker(every)
	defer t.Stop()
	idleT := time.NewTicker(idleCheckEvery)
	defer idleT.Stop()
	var note string
	lastAt, lastOut, last := time.Now(), encoded.Load(), src.Counts()
	maxSend.Store(0)
	cam := isCamera(kind)
	stall := newStallWatch(offered(src), time.Now(), every, firstFrame, stallAfter)
	resumes := src.Resumes()
	for note == "" {
		select {
		case err := <-src.Err:
			if err == nil {
				return
			}
			s.cfg.Log.Error("video source stopped", "source", kind, "err", err)
			if cam {
				note = cameraLostNote(kind, err)
			} else if windowClosed(kind) {
				note = "Sharing stopped: the window you shared was closed."
			} else {
				note = "Sharing stopped: Bellion Share lost what you were sharing. Pick it again, or something else. If it keeps happening, send your logs."
			}
		case <-idleT.C:
			s.updateCaptureIdle()
		case <-t.C:
			s.mu.Lock()
			current := s.src == src
			s.mu.Unlock()
			if !current { // replaced or stopped
				return
			}
			if capture.WindowGone(string(kind)) {
				s.cfg.Log.Warn("shared window closed", "source", kind)
				note = "Sharing stopped: the window you shared was closed."
			}
			// A camera always sends frames; one that stops (mfvideosrc may
			// stall on unplug instead of failing) is lost.
			// A resume since the last tick restarts the clock too, even if
			// no tick saw the pause.
			r := src.Resumes()
			if n := offered(src); cam && n >= 0 && (src.Idle() || r != resumes) {
				resumes = r
				stall.paused(time.Now(), n)
			} else if cam && n >= 0 {
				if d, stalled := stall.tick(time.Now(), n); stalled {
					s.cfg.Log.Warn("camera stalled", "source", kind, "noFramesFor", d.Round(100*time.Millisecond), "framesSoFar", n)
					note = cameraLostNote(kind, nil)
				}
			}
			if dt := time.Since(lastAt); dt >= shareStatsEvery {
				out, c := encoded.Load(), src.Counts()
				cpuMeterOnce.Do(func() { cpuMeter = load.NewMeter(10 * time.Second) })
				busy := 100 * cpuMeter.Busy()
				s.mu.Lock()
				preview := s.previewOn
				s.mu.Unlock()
				fps := func(a, b int) string { return perSec(countDiff(a, b), dt) }
				s.cfg.Log.Info("share stats", "source", kind, "res", res, "encoder", enc, "convert", src.Chain(),
					"capturedFPS", fps(last.Captured, c.Captured),
					"offeredFPS", fps(last.Offered, c.Offered),
					"queueInFPS", fps(last.HighIn, c.HighIn),
					"queueOutFPS", fps(last.HighOut, c.HighOut),
					"encodedFPS", fps(int(lastOut), int(out)),
					"maxSendMs", fmt.Sprintf("%.1f", float64(maxSend.Swap(0))/float64(time.Millisecond)),
					"cpuBusy", fmt.Sprintf("%.0f", busy), "lowKbps", s.mesh.LowKbps(), "highFPS", s.HighFPS(), "idle", src.Idle(),
					"preview", preview, "videoWindows", s.nGrids.Load(), "captureCaps", media.ShortCaps(c.CaptureCaps))
				lastAt, lastOut, last = time.Now(), out, c
			}
		case <-s.done:
			return
		}
	}
	s.mu.Lock()
	current := s.src == src
	s.mu.Unlock()
	if !current {
		return
	}
	s.cfg.Log.Warn("sharing stopped on its own", "source", kind, "note", note)
	s.SetSource("none")
	s.mu.Lock()
	s.srcNote = note
	s.mu.Unlock()
	s.changed()
}

// perSec is n frames in dt as a frame rate for a log ("?": n < 0, unknown).
func perSec(n int, dt time.Duration) string {
	if n < 0 {
		return "?"
	}
	return fmt.Sprintf("%.1f", float64(n)/dt.Seconds())
}

// countDiff is b-a for counter readings (-1 if either is unknown).
func countDiff(a, b int) int {
	if a < 0 || b < 0 {
		return -1
	}
	return b - a
}

// storeMax raises m to v if v is larger.
func storeMax(m *atomic.Int64, v int64) {
	for {
		old := m.Load()
		if v <= old || m.CompareAndSwap(old, v) {
			return
		}
	}
}

// idleCheckEvery is how often a share looks for viewers coming or going,
// so a viewer waits at most this long (plus a keyframe) for a paused capture.
const idleCheckEvery = 200 * time.Millisecond

// updateCaptureIdle pauses our capture while nobody can see it (no peer
// wants our video and our self-preview is hidden) and resumes it when
// someone can (a 5K screen grabbed and converted 30 times a
// second for nobody made the whole app sluggish).
func (s *Session) updateCaptureIdle() {
	s.idleMu.Lock() // a stale look must not undo a newer one
	defer s.idleMu.Unlock()
	s.mu.Lock()
	src, preview, closed := s.src, s.previewOn, s.closed
	never := s.neverIdle
	s.mu.Unlock()
	if src == nil || closed || never {
		return
	}
	src.SetIdle(!preview && !s.mesh.WantsVideo())
}

// cameraStall is how long a camera that sent frames may send none before
// watchSource counts it as lost; cameraFirstFrame is how long it may take
// for its first (Media Foundation can take 3-5 s and more to start).
const (
	cameraStall      = 3 * time.Second
	cameraFirstFrame = 10 * time.Second
)

// stallWatch is the camera stall watchdog's state: the frame count, when
// it last grew, and when it was last looked at.
type stallWatch struct {
	n                 int
	grewAt, lastTick  time.Time
	every             time.Duration
	first, stallAfter time.Duration
	warming           bool // paused or just resumed: it has first again
}

func newStallWatch(n int, now time.Time, every, first, stallAfter time.Duration) *stallWatch {
	return &stallWatch{n: n, grewAt: now, lastTick: now, every: every, first: first, stallAfter: stallAfter}
}

// tick takes the frame count n at now and reports whether the camera
// stalled, and for how long. Before the first frame it has first to
// start; after, stallAfter. A gap between ticks of several tick intervals
// (the computer slept) restarts the clock instead.
func (w *stallWatch) tick(now time.Time, n int) (time.Duration, bool) {
	gap := now.Sub(w.lastTick)
	w.lastTick = now
	if n != w.n || gap > 3*w.every {
		w.warming = w.warming && n == w.n
		w.n, w.grewAt = n, now
		return 0, false
	}
	limit := w.stallAfter
	if n <= 0 || w.warming {
		limit = w.first
	}
	d := now.Sub(w.grewAt)
	return d, d >= limit
}

// paused restarts the clock: a capture paused while nobody watches sends
// nothing, and a camera may take as long to resume as to start.
func (w *stallWatch) paused(now time.Time, n int) {
	w.n, w.grewAt, w.lastTick, w.warming = n, now, now, true
}

// Notes for a camera that stopped while shared.
const (
	noteCameraGone   = "Sharing stopped: your camera was disconnected."
	noteCameraBusy   = "Sharing stopped: another app is using your camera."
	noteCameraDenied = "Sharing stopped: access to your camera was blocked."
	noteCameraOther  = "Sharing stopped: your camera stopped working. Pick it again, or something else."
)

// cameraLostNote says why camera source kind stopped: err (nil: it
// stalled, like an unplugged camera) sorted by camera.Classify. Its stream
// ending means it went away; an error we can't sort looks the camera up
// again, once, in case it was unplugged.
func cameraLostNote(kind media.SourceKind, err error) string {
	r := camera.Gone
	if err != nil && !errors.Is(err, gst.ErrEOS) {
		r = camera.Classify(err)
		if r == camera.Other {
			camera.Invalidate()
			if id, ok := camera.ParseSource(string(kind)); ok {
				if _, lerr := camera.Lookup(id); errors.Is(lerr, camera.ErrNotFound) {
					r = camera.Gone
				}
			}
		}
	}
	switch r {
	case camera.Gone:
		return noteCameraGone
	case camera.Busy:
		return noteCameraBusy
	case camera.Denied:
		return noteCameraDenied
	}
	return noteCameraOther
}

// windowClosed reports whether kind is a window that no longer exists.
// Windows capture fails the moment its window closes, which can be before
// the window is fully gone, so look twice.
func windowClosed(kind media.SourceKind) bool {
	if !strings.HasPrefix(string(kind), "window:") {
		return false
	}
	if capture.WindowGone(string(kind)) {
		return true
	}
	time.Sleep(500 * time.Millisecond)
	return capture.WindowGone(string(kind))
}

// The encoder must keep up with HIGH. After encodeWarmup we compare, over
// windows of encodeWindow, the frames the encoder put out with the frames
// captured: a still screen captures few frames, and that is not the
// encoder's fault. Only encodeStrikes bad windows in a row (the capture at
// keepUpShare of the frame rate we run HIGH at or more, the encoder under
// keepUpShare of that and of what was offered, with HIGH's leaky queue
// dropping at least half of what's missing: encodeCheck) count as too
// slow (x264 on a 2012 Xeon does 4K at 9 fps). Then a desktop share first
// lowers the frame rate (cpuFPSSteps, text stays sharp), a game share the
// size; at 720p a game share drops to 30 fps. We watch for
// encodeChecks windows after each (re)start or step.
//
// A step down is a trial: the lower size must encode resHelpGain times the
// frames (or keep up), else we go back and keep the size for this share.
// In the field NVENC and AMF put out 2-16 of 60 fps at 2160p, 1080p and
// 720p alike: the size wasn't what held them back, and each step only
// made the picture worse. Below 1080p we only go once a step to 1080p
// helped.
const (
	encodeWarmup  = 5 * time.Second
	encodeWindow  = 10 * time.Second
	encodeStrikes = 3
	encodeChecks  = 6
	keepUpShare   = 0.8
	// A hardware encoder (NVENC, QSV, AMF, Media Foundation, VA) gets a
	// longer start: capture, a preview window or audio starting can stall
	// the first seconds (a 32-thread PC with NVENC was stepped down to 720p
	// after 23 s). With the CPU mostly idle a slow window is more likely
	// such a stall than the encoder: it takes encodeStrikesIdle in a row
	// then. It keeps up at keepUpShareHW.
	encodeWarmupHW    = 30 * time.Second
	encodeStrikesIdle = 6
	encodeIdleBusy    = 0.5
	keepUpShareHW     = 0.6
	resHelpGain       = 1.3
	// After a step down that helped we try the chosen size again after
	// resRetryWait, doubled after each try that stepped down again (up to
	// resRetryMax).
	resRetryWait = 2 * time.Minute
	resRetryMax  = 15 * time.Minute
)

// hardwareEncoder reports whether a GStreamer encoder runs on the GPU:
// all but the software ones (nvh264enc, nvd3d11h264enc, qsvh264enc,
// amfh264enc, mfh264enc, vah264enc, vah264lpenc, d3d12h264enc, ...).
func hardwareEncoder(name string) bool {
	return name != "" && name != "x264enc" && name != "openh264enc"
}

// keepUp is the share of the frames encoder must put out to keep up.
func keepUp(encoder string) float64 {
	if hardwareEncoder(encoder) {
		return keepUpShareHW
	}
	return keepUpShare
}

// strikesNeeded is how many slow windows in a row step down: more for a
// hardware encoder on a mostly idle CPU.
func strikesNeeded(encoder string, busy float64) int {
	if hardwareEncoder(encoder) && busy >= 0 && busy < encodeIdleBusy {
		return encodeStrikesIdle
	}
	return encodeStrikes
}

// resRetryAfter is how long to share at the lower size before trying the
// chosen one again, after tries earlier tries.
func resRetryAfter(tries int) time.Duration {
	d := resRetryWait
	for range tries {
		if d *= 2; d >= resRetryMax {
			return resRetryMax
		}
	}
	return d
}

// resTrial is a step down from a slow encoder, from from (which encoded
// fromFPS) to to. note tells the sharer why, once to proved faster.
type resTrial struct {
	from, to media.Resolution
	fromFPS  float64
	note     string
}

// stepHelped reports whether a step down from a size that encoded fromFPS
// helped: the lower size encodes toFPS, resHelpGain times as many, or
// isn't behind any more.
func stepHelped(fromFPS, toFPS float64, behind bool) bool {
	return !behind || toFPS >= resHelpGain*fromFPS
}

// stepDownBlock is why a slow encoder may not step down to lower ("": it
// may): the sharer keeps the chosen size, a step down didn't help this
// share, or lower is below 1080p and no step to 1080p helped.
func stepDownBlock(lower media.Resolution, keep, noStep, helped bool) string {
	switch {
	case keep:
		return "keep my chosen resolution"
	case noStep:
		return "a lower resolution didn't help"
	case lower == media.Res720 && !helped:
		return "not below 1080p unless 1080p helped"
	}
	return ""
}

var cpuFPSSteps = []int{30, 20, 15}

func fpsDropNote(res media.Resolution, target int, fps float64, next int) string {
	switch {
	case target == 60 && next == 30:
		return fmt.Sprintf("Your computer can't encode %s at 60 fps (%.0f fps); sharing at 30 fps.", media.ResolutionLabel(res), fps)
	case target == 30:
		return fmt.Sprintf("Your computer can't encode %s at 30 fps (%.0f fps); sharing at %d fps.", media.ResolutionLabel(res), fps, next)
	default:
		return fmt.Sprintf("Your computer can't encode %s at %d fps (%.0f fps); sharing at %d fps.", media.ResolutionLabel(res), target, fps, next)
	}
}

// encoderBehind reports whether out encoded frames in a window fall short,
// by more than share, of fps, our frame rate, and of the in frames offered
// (in < 0: unknown, judge by the rate alone), with HIGH's leaky queue
// dropping at least half the frames missing: it passed on queued of the in
// (queued < 0: unknown, don't ask). A slow encoder, or a send that holds
// it up, makes the queue drop. Frames the queue passed on and the encoder
// didn't put out went missing for another reason, which a lower size
// won't fix.
func encoderBehind(in, queued, out, fps int, window time.Duration, share float64) bool {
	if float64(out)/window.Seconds() >= share*float64(fps) {
		return false
	}
	if in < 0 {
		return true
	}
	if float64(out) >= share*float64(in) {
		return false
	}
	return queueDropped(in, queued, out)
}

// queueDropped reports whether HIGH's leaky queue dropped at least half
// the frames missing between in offered and out encoded (queued < 0:
// unknown, don't ask).
func queueDropped(in, queued, out int) bool {
	return queued < 0 || 2*(in-queued) >= in-out
}

// encodeVerdict is what one window of the encode check found.
type encodeVerdict int

const (
	encodeKeptUp encodeVerdict = iota
	// encodeStill: HIGH fell short of our frame rate, but so did the
	// capture: the screen was still or changed slowly.
	encodeStill
	encodeBehind
)

// encodeCheck judges a window in which the capture delivered captured
// frames (< 0: unknown, encoderBehind decides). The encoder is behind only
// when the screen changed at close to fps (captured at least share of it),
// it put out under share of the frames captured (up to fps) and HIGH's
// leaky queue dropped at least half of the missing frames. If the capture
// fell short, the content did, and a lower size won't help.
func encodeCheck(captured, in, queued, out, fps int, window time.Duration, share float64) encodeVerdict {
	if captured < 0 {
		if encoderBehind(in, queued, out, fps, window, share) {
			return encodeBehind
		}
		return encodeKeptUp
	}
	frames := float64(fps) * window.Seconds()
	if float64(captured) < share*frames {
		if float64(out) < share*frames {
			return encodeStill
		}
		return encodeKeptUp
	}
	if float64(out) >= share*min(float64(captured), frames) {
		return encodeKeptUp
	}
	if in >= 0 && (float64(out) >= share*float64(in) || !queueDropped(in, queued, out)) {
		return encodeKeptUp
	}
	return encodeBehind
}

// highFPSLocked is the frame rate HIGH runs at now (s.mu held).
func (s *Session) highFPSLocked() int {
	fps := s.shareOpts.FPS
	if fps <= 0 {
		fps = media.HighFPS(s.mode)
	}
	src := 0 // a camera slower than the setting
	if s.src != nil {
		src = s.srcFPS
	}
	for _, c := range []int{src, s.cpuFPS, s.bwFPS} {
		if c > 0 && c < fps {
			fps = c
		}
	}
	return fps
}

// HighFPS is the frame rate HIGH runs at now.
func (s *Session) HighFPS() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.highFPSLocked()
}

// applyHighFPS hands HIGH's frame rate to the encoder.
func (s *Session) applyHighFPS() {
	s.mu.Lock()
	src, fps := s.src, s.highFPSLocked()
	s.mu.Unlock()
	if src != nil {
		src.SetHighFPS(fps)
	}
}

// checkEncodeRate steps our resolution down if the encoder of src can't
// keep up with res, and tells the sharer why once the lower size proved
// to encode faster (judgeStep).
func (s *Session) checkEncodeRate(src *media.VideoSource, kind media.SourceKind, res media.Resolution, n *atomic.Int64) {
	enc := s.encoderName()
	if hardwareEncoder(enc) {
		time.Sleep(encodeWarmupHW)
	} else {
		time.Sleep(encodeWarmup)
	}
	share := keepUp(enc)
	if s.judgeStep(src, kind, res, n, share) {
		return
	}
	strikes, need := 0, encodeStrikes
	var fps float64
	slowOut := 0 // frames put out in the slow windows in a row
	for i := 0; i < encodeChecks; i++ {
		a, c0 := n.Load(), src.Counts()
		s.mu.Lock()
		target := s.highFPSLocked()
		s.mu.Unlock()
		time.Sleep(encodeWindow)
		out, c := int(n.Load()-a), src.Counts()
		s.mu.Lock()
		current := s.src == src && s.sharingResLocked() == res
		s.mu.Unlock()
		if !current {
			return
		}
		in, queued := countDiff(c0.HighIn, c.HighIn), countDiff(c0.HighOut, c.HighOut)
		captured := countDiff(c0.Captured, c.Captured)
		fps = float64(out) / encodeWindow.Seconds()
		dropped := -1
		if in >= 0 && queued >= 0 {
			dropped = in - queued
		}
		verdict := encodeCheck(captured, in, queued, out, target, encodeWindow, share)
		if verdict != encodeBehind {
			if verdict == encodeStill {
				s.cfg.Log.Debug("encoder behind, but so is the capture: a still or slow screen", "res", res, "fps", fps,
					"capturedFPS", perSec(captured, encodeWindow), "offeredFPS", perSec(in, encodeWindow),
					"queueDroppedFPS", perSec(dropped, encodeWindow), "targetFPS", target)
			}
			strikes, slowOut = 0, 0
			continue
		}
		strikes++
		slowOut += out
		busy := cpuMeter.Busy()
		need = strikesNeeded(enc, busy)
		s.cfg.Log.Info("encoder behind", "res", res, "fps", fps,
			"capturedFPS", perSec(captured, encodeWindow),
			"offeredFPS", perSec(in, encodeWindow), "queueDroppedFPS", perSec(dropped, encodeWindow),
			"targetFPS", target, "strike", strikes, "of", need, "cpuBusy", fmt.Sprintf("%.0f", 100*busy))
		if strikes < need {
			continue
		}
		if s.cpuStep(res, src, fps) {
			strikes, slowOut, i = 0, 0, -1 // a fresh set of checks at the lower rate
			continue
		}
		break
	}
	if strikes < need {
		s.retryWantedRes(src, kind, res)
		return
	}
	lower := s.slowEncoder(src, res, float64(slowOut)/(float64(strikes)*encodeWindow.Seconds()))
	if lower == "" {
		return
	}
	s.mesh.ResetRenditions()
	if err := s.SetSource(kind); err != nil {
		s.cfg.Log.Error("restart at lower resolution", "err", err)
	}
}

// slowEncoder acts on src's encoder falling behind at res, where it put
// out slowFPS: a game share at 720p drops to 30 fps; else it returns the
// lower size to try ("": we keep res).
func (s *Session) slowEncoder(src *media.VideoSource, res media.Resolution, slowFPS float64) media.Resolution {
	s.mu.Lock()
	current := s.src == src && s.sharingResLocked() == res
	lower := media.LowerResolution(res)
	opts := NormalizeShareOptions(s.shareOpts)
	_, targetFPS := s.effectiveLocked()
	if current && lower == "" && opts.EffectiveSlowViewerFor(s.srcKind) == SlowResolution && s.cpuFPS == 0 && targetFPS > 30 {
		s.cpuFPS = 30 // 720p60 is too much: 720p30
		s.resNote = fpsDropNote(res, targetFPS, slowFPS, 30)
		s.mu.Unlock()
		s.cfg.Log.Warn("encoder too slow, lowering the frame rate", "res", res, "fps", slowFPS, "to", 30)
		s.applyHighFPS()
		s.changed()
		return ""
	}
	if !current || lower == "" {
		s.mu.Unlock()
		return ""
	}
	if why := stepDownBlock(lower, opts.KeepQuality, s.resNoStep, s.resHelped); why != "" {
		s.mu.Unlock()
		s.cfg.Log.Info("encoder behind, keeping the resolution", "res", res, "fps", fmt.Sprintf("%.1f", slowFPS), "why", why)
		return ""
	}
	if s.resWant == "" {
		s.resWant = orRes(s.res) // the choice; a camera may have shared below it
	} else {
		s.resRetries++ // the chosen size failed again
	}
	s.res, s.rends = lower, nil
	s.resTrial = &resTrial{from: res, to: lower, fromFPS: slowFPS,
		note: fmt.Sprintf("Your computer can't encode %s fast enough (%.0f fps); sharing at %s.", media.ResolutionLabel(res), slowFPS, media.ResolutionLabel(lower))}
	s.resNote = "" // not until the lower size proves faster
	enc := s.encoder
	s.mu.Unlock()
	s.cfg.Log.Warn("encoder too slow, trying a lower resolution", "from", res, "to", lower, "fps", fmt.Sprintf("%.1f", slowFPS), "encoder", enc)
	return lower
}

// judgeStep measures res after a step down to it, over encodeStrikes
// windows. If it doesn't encode faster than the size before, we go back,
// keep that size for this share and tell the sharer nothing (true: done
// checking src).
func (s *Session) judgeStep(src *media.VideoSource, kind media.SourceKind, res media.Resolution, n *atomic.Int64, share float64) bool {
	s.mu.Lock()
	t := s.resTrial
	target := s.highFPSLocked()
	s.mu.Unlock()
	if t == nil || t.to != res {
		return false
	}
	window := encodeStrikes * encodeWindow
	a, c0 := n.Load(), src.Counts()
	time.Sleep(window)
	out, c := int(n.Load()-a), src.Counts()
	in := countDiff(c0.HighIn, c.HighIn)
	fps := float64(out) / window.Seconds()
	// A still screen during the trial proves nothing either way: then
	// only encoding resHelpGain times the frames counts.
	v := encodeCheck(countDiff(c0.Captured, c.Captured), in, countDiff(c0.HighOut, c.HighOut), out, target, window, share)
	helped := stepHelped(t.fromFPS, fps, v != encodeKeptUp)
	back, ok := s.endTrial(src, res, t, helped)
	if !ok {
		return true
	}
	if back == "" {
		s.cfg.Log.Info("lower resolution helped", "from", t.from, "fromFPS", fmt.Sprintf("%.1f", t.fromFPS), "to", res, "toFPS", fmt.Sprintf("%.1f", fps))
		return false
	}
	s.cfg.Log.Warn("lower resolution didn't help, keeping "+string(back), "from", t.from, "fromFPS", fmt.Sprintf("%.1f", t.fromFPS), "to", res, "toFPS", fmt.Sprintf("%.1f", fps), "offeredFPS", fmt.Sprintf("%.1f", float64(in)/window.Seconds()), "targetFPS", target)
	s.mesh.ResetRenditions()
	if err := s.SetSource(kind); err != nil {
		s.cfg.Log.Error("restart at the resolution before", "err", err)
	}
	return true
}

// endTrial ends trial t of res (ok false: src or the size changed since).
// If the step helped, the sharer learns why we share lower; if not, it
// returns the size to go back to, and we don't step down again.
func (s *Session) endTrial(src *media.VideoSource, res media.Resolution, t *resTrial, helped bool) (back media.Resolution, ok bool) {
	s.mu.Lock()
	if s.src != src || orRes(s.res) != res || s.resTrial != t {
		s.mu.Unlock()
		return "", false
	}
	s.resTrial = nil
	if helped {
		s.resHelped = true
		s.resNote, s.resOKNote = t.note, t.note
		s.mu.Unlock()
		s.changed()
		return "", true
	}
	s.resNoStep = true
	s.res, s.rends = t.from, nil
	if t.from == s.resWant {
		s.resWant, s.resRetries, s.resNote = "", 0, ""
	} else {
		s.resNote = s.resOKNote // an earlier step down did help
	}
	s.mu.Unlock()
	return t.from, true
}

// cpuStep lowers a framerate-first share's frame rate one step for a slow
// encoder (false: none left, or resolution-first).
func (s *Session) cpuStep(res media.Resolution, src *media.VideoSource, fps float64) bool {
	s.mu.Lock()
	opts := NormalizeShareOptions(s.shareOpts)
	if s.src != src || opts.EffectiveSlowViewerFor(s.srcKind) == SlowResolution {
		s.mu.Unlock()
		return false
	}
	_, target := s.effectiveLocked()
	cur := target
	if s.cpuFPS > 0 && s.cpuFPS < cur {
		cur = s.cpuFPS
	}
	next := 0
	for _, f := range cpuFPSSteps {
		if f < cur {
			next = f
			break
		}
	}
	if next == 0 {
		s.mu.Unlock()
		return false
	}
	s.cpuFPS = next
	s.resNote = fpsDropNote(res, target, fps, next)
	s.mu.Unlock()
	s.cfg.Log.Warn("encoder too slow, lowering the frame rate", "res", res, "fps", fps, "to", next)
	s.applyHighFPS()
	s.changed()
	return true
}

// resetResTrials forgets what step downs showed: a new share or a size the
// sharer picked starts afresh (s.mu held).
func (s *Session) resetResTrials() {
	s.resTrial, s.resNoStep, s.resHelped, s.resOKNote = nil, false, false, ""
}

func (s *Session) encoderName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.encoder
}

// SetResolution sets the size we share at: 720p, 1080p or 2160p (4K). If we
// are sharing, the source restarts at the new size; viewers see it from the
// next keyframe.
func (s *Session) SetResolution(res media.Resolution) error {
	if !media.ValidResolution(res) {
		return fmt.Errorf("unknown resolution %q", res)
	}
	s.mu.Lock()
	changed := s.res != res
	s.res, s.resNote = res, ""
	s.resWant, s.resRetries = "", 0
	s.resetResTrials()
	if !changed {
		s.resNote = s.fitNote // a camera's own limit stays until it restarts
	} else {
		s.fitNote = ""
	}
	kind := s.srcKind
	if changed {
		s.rends = nil // the ladder below the new top differs
	}
	s.mu.Unlock()
	if !changed {
		return nil
	}
	if kind != "" {
		s.mesh.ResetRenditions()
		return s.SetSource(kind)
	}
	s.changed()
	return nil
}

// ShareOptions returns our current outgoing share options.
func (s *Session) ShareOptions() ShareOptions {
	s.mu.Lock()
	defer s.mu.Unlock()
	return NormalizeShareOptions(s.shareOpts)
}

// SetShareOptions updates our outgoing FPS, slow-viewer policy, lowest
// resolution floor, smaller-copy toggle, upload limit, and whether a slow
// encoder may lower the resolution (KeepQuality: back to the chosen size).
func (s *Session) SetShareOptions(o ShareOptions) error {
	o = NormalizeShareOptions(o)
	s.mu.Lock()
	prev := NormalizeShareOptions(s.shareOpts)
	s.shareOpts = o
	s.mode = modeForOptions(o, s.srcKind)
	pipelineChanged := prev.FPS != o.FPS || prev.MinHeight != o.MinHeight || prev.SmallerCopy != o.SmallerCopy
	slowChanged := prev.EffectiveSlowViewerFor(s.srcKind) != o.EffectiveSlowViewerFor(s.srcKind)
	uploadChanged := prev.UploadKbps != o.UploadKbps
	floorChanged := prev.MinHeight != o.MinHeight || prev.SmallerCopy != o.SmallerCopy
	keepChanged := prev.KeepQuality != o.KeepQuality
	keepBack := o.KeepQuality && s.resWant != ""
	if keepBack {
		s.res, s.rends = s.resWant, nil
		s.resWant, s.resRetries, s.resTrial = "", 0, nil
	}
	if pipelineChanged || slowChanged || keepBack {
		s.resNote, s.fitNote = "", ""
	}
	if floorChanged {
		s.rends = nil
	}
	if slowChanged && !pipelineChanged && s.cpuFPS > 0 {
		s.cpuFPS = 0
	}
	kind := s.srcKind
	s.mu.Unlock()

	if !pipelineChanged && !slowChanged && !uploadChanged && !keepChanged {
		return nil
	}
	if (pipelineChanged || keepBack) && kind != "" {
		if floorChanged || keepBack {
			s.mesh.ResetRenditions()
		}
		return s.SetSource(kind)
	}
	s.syncMeshShareConfig()
	if slowChanged && kind != "" {
		s.applyHighFPS()
	}
	s.changed()
	return nil
}

// SetMode tunes the share for desktop (detail: 30 fps, lower the frame
// rate first when tight) or game (motion: 60 fps, lower the size first).
// If we are sharing, the source restarts.
func (s *Session) SetMode(mode media.ContentMode) error {
	if !media.ValidMode(mode) {
		return fmt.Errorf("unknown mode %q", mode)
	}
	o := s.ShareOptions()
	if mode == media.ModeGame {
		o.FPS = 60
		o.SlowViewer = SlowResolution
	} else {
		o.FPS = 30
		o.SlowViewer = SlowFPS
	}
	return s.SetShareOptions(o)
}

func orMode(m media.ContentMode) media.ContentMode {
	if m == "" {
		return media.ModeDesktop
	}
	return m
}

// Rename changes our display name in the room (the app keeps it for later
// sessions).
func (s *Session) Rename(name string) error {
	name = identity.CleanName(name)
	if name == "" {
		return errors.New("enter a name")
	}
	s.mu.Lock()
	s.cfg.Name = name
	s.mu.Unlock()
	if err := s.mesh.Rename(name); err != nil {
		return err
	}
	s.changed()
	return nil
}

// Transfer makes member id the room's owner (we must own it).
func (s *Session) Transfer(id string) error {
	if s.mesh.Owner() != s.mesh.Me() {
		return errors.New("only the room's owner can do that")
	}
	return s.mesh.Transfer(id)
}

// Kick removes member id from the room (we must own it); ban also keeps
// them from rejoining while the room lives.
func (s *Session) Kick(id string, ban bool) error {
	if s.mesh.Owner() != s.mesh.Me() {
		return errors.New("only the room's owner can do that")
	}
	return s.mesh.Kick(id, ban)
}

// Encrypt (owner) turns on end-to-end encryption for everyone. It can't be
// turned off again. It returns once the server agreed or refused
// (*EncryptBlocked names who keeps it from happening).
func (s *Session) Encrypt() error {
	s.encMu.Lock()
	defer s.encMu.Unlock()
	if s.mesh.Encrypted() {
		return nil
	}
	if s.mesh.Owner() != s.mesh.Me() {
		return errEncryptNotOwner
	}
	if names := s.mesh.CantEncrypt(); len(names) > 0 {
		return &EncryptBlocked{Names: names}
	}
	res := make(chan error, 1)
	s.mu.Lock()
	s.encRes = res
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.encRes = nil
		s.mu.Unlock()
	}()
	if err := s.mesh.Encrypt(); err != nil {
		return err
	}
	select {
	case err := <-res:
		return err
	case <-s.done:
		return errors.New("not in a session")
	case <-time.After(encryptWait):
		if s.mesh.Encrypted() {
			return nil
		}
		return errEncryptNoAnswer
	}
}

// encryptDone answers a waiting Encrypt, if any.
func (s *Session) encryptDone(err error) {
	s.mu.Lock()
	res := s.encRes
	s.mu.Unlock()
	if res != nil {
		select {
		case res <- err:
		default:
		}
	}
}

// encrypted: the owner turned encryption on (mesh.OnEncrypted).
func (s *Session) encrypted() {
	s.cfg.Log.Info("the session is now end-to-end encrypted")
	s.encryptDone(nil)
	s.changed()
}

// encryptRefused: the server kept the session unencrypted because of
// names' builds (mesh.OnEncryptRefused).
func (s *Session) encryptRefused(names []string) {
	s.encryptDone(&EncryptBlocked{Names: names})
}

// e2eeDowngrade: the server says our encrypted session isn't encrypted
// any more. Only a broken or hostile server does that: leave.
func (s *Session) e2eeDowngrade() {
	s.cfg.Log.Warn("leaving: the server tried to turn end-to-end encryption off")
	s.mu.Lock()
	if s.endReason == "" {
		s.endReason = ErrE2EEDowngrade.Error()
	}
	s.mu.Unlock()
	go s.Close()
}

// SlotLost reports whether the session ended because, after a signaling
// drop, the server no longer had our slot (resume_failed): the
// room is likely still there, and a fresh join (Rejoin) gets back in.
func (s *Session) SlotLost() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slotLost
}

// ResumeLost reports whether the session ended because signaling was lost and
// resume failed for a non-server reason (network, DNS, or timeout).
func (s *Session) ResumeLost() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeLost
}

// keyChangedEvent marks a member whose identity key changed; the mesh
// dropped its connection and keys, so it is connecting again.
func (s *Session) keyChangedEvent(id, name string) {
	s.mu.Lock()
	if s.mesh != nil && !s.mesh.HasMember(id) {
		s.mu.Unlock()
		return
	}
	m := s.members[id]
	if m == nil {
		m = &Member{ID: id, Name: name, Quality: "auto", asked: -1, Volume: 1}
		s.members[id] = m
	}
	m.Name = name
	m.State = "connecting"
	m.KeyChanged = true
	s.stopRemoteMediaLocked(id)
	s.mu.Unlock()
	s.changed()
}

// kickedReason tells us who removed us. The name comes from the server, so
// it is cleaned like our own.
func kickedReason(by string, ban bool) string {
	by = identity.CleanName(by)
	if ban {
		return by + " removed you from the room and banned you from rejoining."
	}
	return by + " removed you from the room."
}

// EndReason is why the session ended, if not by our leaving (e.g. kicked).
func (s *Session) EndReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endReason
}

// Volunteer joins (on) or leaves the room's relay queue. Leaving as the
// active relay hands over to the next volunteer, or back to full mesh.
func (s *Session) Volunteer(on bool) error {
	s.mu.Lock()
	s.relayRefused = false
	s.mu.Unlock()
	return s.mesh.Volunteer(on)
}

// State returns a snapshot.
func (s *Session) State() State {
	stats := s.mesh.Stats()
	owner := s.mesh.Owner()
	vers := s.mesh.Versions()
	layers := s.mesh.Layers()
	relays, me := s.mesh.Relays(), s.mesh.Me()
	home := s.mesh.Home(me)
	children := map[string]int{}
	for _, id := range append(s.mesh.Members(), me) {
		if h := s.mesh.Home(id); h != "" && h != id {
			children[h]++
		}
	}
	entries := func(ids []string) []RelayEntry {
		var out []RelayEntry
		for _, id := range ids {
			e := RelayEntry{ID: id, Name: s.mesh.Name(id), Me: id == me, Mine: id == home && id != me, Children: children[id]}
			if e.Me {
				e.Name = s.cfg.Name
			}
			out = append(out, e)
		}
		return out
	}
	relay := entries(relays)
	var waitIDs []string
	for _, id := range s.mesh.Queue() {
		if !slices.Contains(relays, id) {
			waitIDs = append(waitIDs, id)
		}
	}
	waiting := entries(waitIDs)
	upLimit, autoUp, peakUp, txUp := s.mesh.UploadStats()
	s.mu.Lock()
	defer s.mu.Unlock()
	selfState := s.feeds.State(feeds.Self)
	opts := NormalizeShareOptions(s.shareOpts)
	st := State{
		Room:              DisplayCode(s.sig.Welcome.Room),
		Link:              ShareLink(s.cfg.Server, s.sig.Welcome.Room, s.pw, s.mesh.Encrypted()),
		Source:            string(s.srcKind),
		Encoder:           s.encoder,
		LowKbps:           s.mesh.LowKbps(),
		UpdateRecommended: s.sig.Welcome.UpdateRecommended,
		Audio:             s.asel,
		AudioLevel:        s.alevel,
		Output:            s.output,
		Safety:            s.mesh.SafetyCode(),
		Started:           s.started.UTC().Format(time.RFC3339),
		Password:          s.pw,
		Relay:             relay,
		RelayPaused:       s.mesh.Paused(),
		RelayWaiting:      waiting,
		RelayMaxPeers:     proto.RelayMaxPeers,
		MeshComfortPeers:  proto.MeshComfortPeers,
		RelayRefused:      s.relayRefused,
		Encrypted:         s.mesh.Encrypted(),
		Reconnecting:      !s.reconnAt.IsZero(),
		IsOwner:           owner == s.mesh.Me(),
		IDKey:             s.idKey(),
		Name:              s.cfg.Name,
		Tag:               identity.Tag(s.idKey()),
		Resolution:        string(orRes(s.res)),
		Mode:              string(orMode(s.mode)),
		ShareOptions:      opts,
		EffectiveSlow:     opts.EffectiveSlowViewerFor(s.srcKind),
		UploadLimitKbps:   upLimit,
		AutoUploadKbps:    autoUp,
		PeakUploadKbps:    peakUp,
		UploadTestKbps:    s.mesh.SpeedTestKbps(),
		TxKbps:            txUp,
		HighFPS:           s.highFPSLocked(),
		ResolutionNote:    s.resNote,
		SourceNote:        s.srcNote,
		SelfEye:           selfState.Eye(),
		SelfState:         selfState,
		AutoWatch:         s.feeds.AutoWatch(),
		ShareNotice:       s.shareNotice,
	}
	if !s.reconnAt.IsZero() {
		st.GiveUpAt = s.reconnAt.Add(sigclient.ResumeWindow).UTC().Format(time.RFC3339)
	}
	for _, m := range s.members {
		c := *m
		c.Client = vers[m.ID]
		c.Owner = m.ID == owner
		c.Tag = identity.Tag(s.mesh.IDKey(m.ID))
		fst := s.feeds.State(m.ID)
		c.FeedState = fst
		c.Sharing = fst.Sharing()
		c.Watching = fst.Watched()
		c.Eye = fst.Eye()
		if pl := s.players[m.ID]; pl != nil {
			c.Frames = pl.Frames()
		}
		if ap := s.aplayers[m.ID]; ap != nil {
			c.Audio = ap.Buffers()
		}
		h := s.hear[m.ID]
		c.Heard, c.Loud = h.heard, h.loud
		ps := stats[m.ID]
		c.Pair, c.RTTms, c.Tx, c.Rx, c.Loss = ps.Pair, int(ps.RTT*1000), ps.TxBytes, ps.RxBytes, ps.Loss
		c.TxKbps, c.RxKbps, c.FPSIn = s.rates.of(m.ID, c.Tx, c.Rx, c.Frames)
		c.Limit = ps.Limit
		if c.Limit == "" && s.resNote != "" {
			c.Limit = "cpu"
		}
		c.Hint = linkHint(c)
		c.Relay, c.RelayFor = slices.Contains(relays, m.ID), children[m.ID]
		c.Via, c.ViaReencoded, c.ViaCheck = s.viaOf(m.ID)
		if l, ok := layers[m.ID]; ok {
			switch l {
			case media.High:
				c.Layer = "high"
			case media.Low:
				c.Layer = "low"
			case media.Rend1080:
				c.Layer = "1080p"
			case media.Rend720:
				c.Layer = "720p"
			case media.Rend540:
				c.Layer = "540p"
			case rtc.LayerOff:
				c.Layer = "off"
			}
		}
		st.Members = append(st.Members, c)
	}
	sort.Slice(st.Members, func(i, j int) bool { return st.Members[i].Name < st.Members[j].Name })
	return st
}

// rates turns the byte and frame counters State reads into per-second
// rates over at least rateWindow.
type rates struct {
	last map[string]rateSample
}

type rateSample struct {
	at            time.Time
	tx, rx        uint64
	frames        int
	txK, rxK, fps int
}

const rateWindow = 2 * time.Second

// of returns tx and rx kbit/s and frames/s for id (s.mu held).
func (r *rates) of(id string, tx, rx uint64, frames int) (int, int, int) {
	if r.last == nil {
		r.last = map[string]rateSample{}
	}
	now := time.Now()
	p, ok := r.last[id]
	if !ok || tx < p.tx || rx < p.rx || frames < p.frames {
		r.last[id] = rateSample{at: now, tx: tx, rx: rx, frames: frames}
		return 0, 0, 0
	}
	if dt := now.Sub(p.at); dt >= rateWindow {
		sec := dt.Seconds()
		p = rateSample{at: now, tx: tx, rx: rx, frames: frames,
			txK: int(float64(tx-p.tx) * 8 / 1000 / sec), rxK: int(float64(rx-p.rx) * 8 / 1000 / sec),
			fps: int(float64(frames-p.frames)/sec + 0.5)}
		r.last[id] = p
	}
	return p.txK, p.rxK, p.fps
}

// linkHint says, in a line, what looks wrong with the link to m.
func linkHint(m Member) string {
	switch {
	case m.State == "unreachable":
		return "No connection between you yet; trying again. If it keeps failing, a firewall may block it: send logs from both sides."
	case m.State != "connected":
		return ""
	case m.Loss >= 0.05:
		return "Heavy loss: your upload or their download is overloaded. Try a lower resolution."
	case m.Loss >= 0.01:
		return "Some loss: the link is close to full."
	case m.RTTms >= 300:
		return "Long delay: a far route, or a full buffer on the way."
	case strings.Contains(m.Pair, "relay"):
		return "Through a TURN server: a direct path was blocked (firewall or NAT)."
	case m.Limit == "cpu":
		return "Your computer can't encode faster: see the note under Resolution."
	}
	return ""
}

// Diagnostics is a text summary for bug reports: no room
// password, keys or names; peers are numbered.
func (s *Session) Diagnostics() string {
	st := s.State()
	var b strings.Builder
	fmt.Fprintf(&b, "sharing: %s at %s, target %d fps (HIGH %d fps, slow=%s, floor=%dp, smaller=%v, keep=%v), encoder %s\n",
		orDefault(st.Source, "nothing"), st.Resolution, st.ShareOptions.FPS, st.HighFPS,
		st.EffectiveSlow, st.ShareOptions.MinHeight, st.ShareOptions.SmallerCopy, st.ShareOptions.KeepQuality, orDefault(st.Encoder, "-"))
	if st.ResolutionNote != "" {
		fmt.Fprintf(&b, "note: %s\n", st.ResolutionNote)
	}
	upLimit := "automatic"
	if st.UploadLimitKbps > 0 {
		upLimit = fmt.Sprintf("%d kbit/s", st.UploadLimitKbps)
	} else if st.AutoUploadKbps > 0 {
		upLimit = fmt.Sprintf("auto (%d kbit/s)", st.AutoUploadKbps)
	}
	fmt.Fprintf(&b, "encrypted: %v, relays: %d, LOW %d kbit/s, upload tx %d kbit/s (peak %d kbit/s, limit %s)\n",
		st.Encrypted, len(st.Relay), st.LowKbps, st.TxKbps, st.PeakUploadKbps, upLimit)
	for i, m := range st.Members {
		fmt.Fprintf(&b, "peer %d: %s, %s, path %s, rtt %d ms, loss %.1f%%, out %d kbit/s (%s",
			i+1, orDefault(m.Client, "?"), m.State, orDefault(m.Pair, "-"), m.RTTms, m.Loss*100, m.TxKbps, orDefault(m.Layer, "-"))
		if m.Limit != "" {
			fmt.Fprintf(&b, ", limited by %s", m.Limit)
		}
		fmt.Fprintf(&b, "), in %d kbit/s %d fps", m.RxKbps, m.FPSIn)
		if m.Recv > 0 {
			fmt.Fprintf(&b, " (%dp)", m.Recv)
		}
		if m.Auto != "" || m.Quality != "auto" {
			fmt.Fprintf(&b, ", asked %s/%s", m.Quality, orDefault(m.Auto, "-"))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// Done is closed when the session ends.
func (s *Session) Done() <-chan struct{} { return s.done }

// Rejoin is what an in-call update needs to come back to the same room
// sharing the same things.
type Rejoin struct {
	Server       string            `json:"server,omitempty"` // "" = the built-in default (older files)
	Room         string            `json:"room"`
	Password     string            `json:"password"`
	Encrypted    bool              `json:"encrypted,omitempty"`
	Source       media.SourceKind  `json:"source,omitempty"`
	SourceName   string            `json:"sourceName,omitempty"` // a camera's name, to find it again if its ID changed (the app fills it)
	Resolution   media.Resolution  `json:"resolution,omitempty"`
	Mode         media.ContentMode `json:"mode,omitempty"`
	ShareOptions *ShareOptions     `json:"shareOptions,omitempty"`
	Audio        audio.Selection   `json:"audio"`
	Output       string            `json:"output,omitempty"`
	// Replaces identifies our lost seat to replace on the next join to the
	// same room. Kept in memory only (never written to disk).
	Replaces *proto.ReplaceSeat `json:"-"`
}

// Rejoin returns what to restore after an in-call update or a lost session.
func (s *Session) Rejoin() Rejoin {
	s.mu.Lock()
	defer s.mu.Unlock()
	opts := NormalizeShareOptions(s.shareOpts)
	var rep *proto.ReplaceSeat
	if s.lostSeat != nil {
		cp := *s.lostSeat
		rep = &cp
	}
	return Rejoin{Server: s.cfg.Server, Room: s.sig.Welcome.Room, Password: s.pw, Encrypted: s.mesh != nil && s.mesh.Encrypted(), Source: s.srcKind, Resolution: orRes(cmp.Or(s.resWant, s.res)), Mode: s.mode, ShareOptions: &opts, Audio: s.asel, Output: s.output, Replaces: rep}
}

// CloseForUpdate is Close telling the server we restart into a new build
// and rejoin shortly, so an owner gets the room back.
func (s *Session) CloseForUpdate() {
	s.sig.LeaveFor(proto.LeaveUpdate)
	s.Close()
}

// Close leaves the room and stops all media. Safe to call more than once.
func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.feeds.LeaveAll()
	src, asrc, sharer := s.src, s.asrc, s.sharer
	players, aplayers := s.players, s.aplayers
	s.src, s.asrc, s.sharer = nil, nil, nil
	s.players, s.aplayers = map[string]*media.Player{}, map[string]*media.AudioPlayer{}
	s.mu.Unlock()

	if src != nil {
		src.Stop()
	}
	if asrc != nil {
		asrc.Stop()
	}
	if sharer != nil {
		sharer.Close()
	}
	for _, pl := range players {
		pl.Stop()
	}
	s.regrid() // closed: no tiles, so the windows go
	for _, ap := range aplayers {
		ap.Stop()
	}
	s.stopSoundPlayer(true)
	s.mesh.Close()
	close(s.done)
	s.changed()
}

func buildOf(c *proto.ClientMeta) int {
	if c == nil {
		return 0
	}
	return c.Build
}

// retryWantedRes shares at the size chosen before a slow encoder stepped us
// down again, once the lower size ran well for resRetryAfter.
func (s *Session) retryWantedRes(src *media.VideoSource, kind media.SourceKind, res media.Resolution) {
	s.mu.Lock()
	want, tries, noStep := s.resWant, s.resRetries, s.resNoStep
	s.mu.Unlock()
	if want == "" || want == res || noStep {
		return // noStep: a step down didn't help, we stay
	}
	wait := resRetryAfter(tries)
	for end := time.Now().Add(wait); time.Now().Before(end); {
		select {
		case <-s.done:
			return
		case <-time.After(encodeWindow):
		}
		s.mu.Lock()
		current := s.src == src && orRes(s.res) == res && s.resWant == want && !s.resNoStep
		s.mu.Unlock()
		if !current {
			return
		}
	}
	s.mu.Lock()
	if s.src != src || orRes(s.res) != res || s.resWant != want || s.resNoStep {
		s.mu.Unlock()
		return
	}
	s.res, s.rends, s.resNote = want, nil, ""
	s.resTrial = nil
	s.mu.Unlock()
	s.cfg.Log.Info("trying the chosen resolution again", "from", res, "to", want, "after", wait.String())
	s.mesh.ResetRenditions()
	if err := s.SetSource(kind); err != nil {
		s.cfg.Log.Error("restart at the chosen resolution", "err", err)
	}
}
