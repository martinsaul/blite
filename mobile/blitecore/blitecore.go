// Package blitecore is the gomobile facade over Bellion Share's pure-Go
// core for the Android app. It creates and joins rooms as a viewer:
// signaling, the WebRTC mesh, signed fingerprints and E2EE all run
// unchanged from internal/rtc; the app gets decrypted H.264 access units
// and Opus frames and decodes them with MediaCodec. It also keeps the
// desktop's telemetry: the log (logs.go), per-second metrics
// (telemetry.go) and reports (report.go).
//
// Only gomobile-safe types cross the boundary: string, int, bool, []byte,
// error and the Listener interface. Events travel as JSON strings so the
// facade can grow without regenerating bindings.
package blitecore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"time"

	"blite/internal/identity"
	"blite/internal/link"
	"blite/internal/proto"
	"blite/internal/rtc"
	"blite/internal/sigclient"
)

// DefaultServer is the signaling server used when neither the user nor a
// link names one.
const DefaultServer = "wss://bellion.app/ws"

const platform = "android"

// build is the protocol level this core speaks: the desktop build number
// it was cut from, stamped by android/build-core.sh from scripts/version.sh
// (-X blite/mobile/blitecore.build=N). Servers and peers gate features on
// it, so it is never below the desktop's.
var (
	build     = "0"
	buildDate = ""
)

// Build is the core's build number (0 when not stamped).
func Build() int {
	n, _ := strconv.Atoi(build)
	return n
}

// CoreVersion is the core's build, its date and Go version, for About.
func CoreVersion() string { return coreLabel() }

func coreLabel() string {
	s := "core build " + build
	if buildDate != "" {
		s += " (" + buildDate + " UTC)"
	}
	return s + ", " + runtime.Version() + " " + runtime.GOARCH
}

// Layers for SetMaxLayer (the wire values of rtc.Mesh.SetMaxLayer).
const (
	LayerHigh = 0
	LayerLow  = 1
	LayerOff  = 2
)

// Listener receives everything the core reports. Calls come from Go
// goroutines (one per peer track for media): implementations must be
// thread-safe and must not block for long.
type Listener interface {
	// OnEvent gets one JSON object with a "type" field:
	//   {"type":"state","state":"joined","room","display","link","appLink","password","e2ee","self","owner","safetyCode","created"}
	//   {"type":"state","state":"reconnecting|connected|ended","reason"}
	//   {"type":"peer","id","name","display","tag","state":"connecting|connected|reconnecting|unreachable|gone|joined|renamed","keyChanged","version"}
	//   {"type":"sending","origin","height","top","congested"}: what a provider sends us
	//   {"type":"owner","id"}
	//   {"type":"safety","code"}
	//   {"type":"encrypted","link","appLink"}: the owner turned E2EE on mid-session
	//   {"type":"error","message","kicked","ban"}
	OnEvent(json string)
	// OnVideo gets one decrypted Annex-B H.264 access unit of origin.
	// keyframe: it holds an IDR slice (and, from Bellion senders, SPS/PPS).
	OnVideo(origin string, au []byte, keyframe bool)
	// OnAudio gets one decrypted Opus frame of origin (20 ms, 48 kHz).
	OnAudio(origin string, frame []byte)
}

// Client is one viewer: at most one room at a time.
type Client struct {
	l     Listener
	key   identity.Key
	known *identity.Known

	mu         sync.Mutex
	appVersion string
	osVersion  string
	name       string
	system     string // system.txt (SetSystemInfo)
	viewMax    int
	sig        *sigclient.Client
	mesh       *rtc.Mesh
	server     string
	room       string
	gen        int       // join generation: events of a left session are dropped
	netAt      time.Time // the last network change
	tel        telemetry
}

// NewClient loads (or creates) the device identity in dataDir, the app's
// private files dir. appVersion is the app's versionName and versionCode
// ("0.1.0 vc3"), osVersion the Android release, API level and device; both
// go to the server and peers with Build().
func NewClient(dataDir, appVersion, osVersion string, l Listener) (c *Client, err error) {
	defer recoverErr("NewClient", &err)
	if l == nil {
		return nil, errors.New("blitecore: nil listener")
	}
	if dataDir == "" {
		return nil, errors.New("blitecore: no data dir")
	}
	identity.SetDir(dataDir)
	key, err := identity.LoadOrCreate()
	if err != nil {
		return nil, err
	}
	c = &Client{l: l, key: key, known: identity.LoadKnown(), appVersion: appVersion, osVersion: osVersion, name: identity.LoadName()}
	c.tel.init()
	logger().Info("client", "app", appVersion, "os", osVersion, "core", coreLabel(), "tag", identity.Tag(key.Public()))
	return c, nil
}

func (c *Client) meta() *proto.ClientMeta {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &proto.ClientMeta{Platform: platform, AppVersion: c.appVersion, Build: Build(), BuildDate: buildDate, OSVersion: c.osVersion}
}

// Name is the saved display name ("" = none yet).
func (c *Client) Name() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.name
}

// SetName saves the display name (cleaned: returns what was kept) and, in
// a room, renames us there.
func (c *Client) SetName(name string) (kept string, err error) {
	defer recoverErr("SetName", &err)
	name = identity.CleanName(name)
	if err := identity.SaveName(name); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.name = name
	mesh := c.mesh
	c.mu.Unlock()
	if mesh != nil && name != "" {
		go recovered("Rename", func() {
			if err := mesh.Rename(name); err != nil {
				logger().Warn("rename", "err", err)
			}
		})
	}
	return name, nil
}

// DisplayName is the name with this device's tag (name#1234).
func (c *Client) DisplayName() string { return identity.Display(c.Name(), c.key.Public()) }

// Tag is this device's 4-digit tag.
func (c *Client) Tag() string { return identity.Tag(c.key.Public()) }

// PublicKey is this device's identity key (idKey).
func (c *Client) PublicKey() string { return c.key.Public() }

// E2EEBuild is the lowest build encrypted rooms admit.
func E2EEBuild() int { return proto.E2EEBuild }

// ParseJoin parses what the user pasted or an incoming link: a share link
// (https://HOST/j/CODE#pw, bshare://join/CODE?server=HOST#pw, blite://) or a
// room code with an optional #password. server is used for bare codes and
// for links that name no server. Returns JSON
// {"server","room","password","e2ee","isLink"}; e2ee: the link marks the
// room as end-to-end encrypted (pass it to Join).
func ParseJoin(input, server string) (res string, err error) {
	defer recoverErr("ParseJoin", &err)
	srv, code, pw, e2ee, isLink, err := link.ParseJoinInput(input)
	if err != nil {
		return "", err
	}
	if srv == "" {
		if srv = server; srv == "" {
			srv = DefaultServer
		}
		if srv, err = link.NormalizeServer(srv); err != nil {
			return "", err
		}
	}
	b, err := json.Marshal(map[string]any{"server": srv, "room": code, "password": pw, "e2ee": e2ee, "isLink": isLink})
	return string(b), err
}

// NormalizeServer turns a typed server (host, host:port, URL) into a
// signaling URL.
func NormalizeServer(s string) (string, error) { return link.NormalizeServer(s) }

// ServerHost is a signaling URL's host, for display.
func ServerHost(s string) string { return link.ServerHost(s) }

// DisplayCode formats a room code as XXXX-XXXX.
func DisplayCode(code string) string { return link.DisplayCode(code) }

// ShareLink is the https link to a room (e2ee: marked as end-to-end
// encrypted); AppLink the bshare:// one.
func ShareLink(server, room, password string, e2ee bool) string {
	return link.ShareLink(server, room, password, e2ee)
}

// AppLink is the bshare:// link that opens the app on a room.
func AppLink(server, room, password string, e2ee bool) string {
	return link.AppLink(server, DefaultServer, room, password, e2ee)
}

// ProbeRoom says whether a room still exists: "ready", "gone", or "" when
// the server can't be reached. It blocks (up to 10 s).
func ProbeRoom(server, room, password string) (res string) {
	defer recoverErr("ProbeRoom", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := sigclient.Probe(ctx, server, room, password, sigclient.Options{})
	if err != nil || st == sigclient.ProbeUnsupported {
		return ""
	}
	if st == sigclient.ProbeExists {
		return "ready"
	}
	return "gone"
}

// Create makes a new room on server (an empty password gets a random one;
// e2ee encrypts its media end to end) and enters it as a viewer. It blocks
// until seated (or 20 s): call it off the UI thread.
func (c *Client) Create(server, password, name string, e2ee bool) (err error) {
	defer recoverErr("Create", &err)
	if password == "" {
		password = link.RandomPassword()
	}
	return c.enter(server, "", password, name, e2ee)
}

// Join enters room on server (a ws:// or wss:// signaling URL) as a viewer.
// e2ee: the link said the room is end-to-end encrypted, so a server that
// seats us in a plain room is refused (ErrE2EEDowngrade). It blocks until
// seated (or 20 s): call it off the UI thread. A previous session is left
// first.
func (c *Client) Join(server, room, password, name string, e2ee bool) (err error) {
	defer recoverErr("Join", &err)
	return c.enter(server, room, password, name, e2ee)
}

// errE2EEDowngrade: we asked for or expected an encrypted room and the
// server seated us in a plain one (as session.ErrE2EEDowngrade).
var errE2EEDowngrade = errors.New("the server did not make the room end-to-end encrypted")

// enter creates (room "") or joins a room. e2ee: create an encrypted room,
// or expect the joined one to be.
func (c *Client) enter(server, room, password, name string, e2ee bool) error {
	c.Leave()
	c.mu.Lock()
	c.gen++
	gen := c.gen
	c.mu.Unlock()
	if name = identity.CleanName(name); name == "" {
		name = c.Name()
	}
	log := logger()
	meta := c.meta()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	opts := sigclient.Options{
		OnState: func(s string) {
			log.Info("signaling", "state", s)
			c.tel.setReconnecting(s == "reconnecting")
			c.emitIf(gen, map[string]any{"type": "state", "state": s})
			if s == "connected" {
				c.afterResume()
			}
		},
		OnDrop: func(err error) { log.Info("signaling dropped", "err", err) },
		// Signs create and join with our identity key: servers don't let an
		// unproven key own a room.
		Identity: c.key,
	}
	var sig *sigclient.Client
	var err error
	if room == "" {
		e2ee = e2ee && meta.Build >= proto.E2EEBuild // unstamped builds create plain rooms, as desktop dev builds
		log.Info("creating a room", "server", server, "e2ee", e2ee, "build", meta.Build, "client", meta.Label())
		sig, err = sigclient.Create(ctx, server, proto.Create{Password: password, Name: name, IDKey: c.key.Public(), Client: meta,
			E2EE: e2ee}, opts)
	} else {
		log.Info("joining", "server", server, "room", room, "build", meta.Build, "client", meta.Label())
		sig, err = sigclient.Join(ctx, server, proto.Join{Room: room, Password: password, Name: name, IDKey: c.key.Public(), Client: meta}, opts)
	}
	if err != nil {
		log.Warn("not seated", "err", err)
		c.emitIf(gen, map[string]any{"type": "error", "message": err.Error()})
		return err
	}
	w := sig.Welcome
	if e2ee && !w.E2EE {
		log.Warn("not seated: the room isn't end-to-end encrypted", "room", w.Room)
		sig.Leave()
		c.emitIf(gen, map[string]any{"type": "error", "message": errE2EEDowngrade.Error()})
		return errE2EEDowngrade
	}
	idKeys := map[string]string{}
	for _, p := range w.Peers {
		idKeys[p.PeerID] = p.IDKey
	}
	var mesh *rtc.Mesh
	var meshMu sync.Mutex
	getMesh := func() *rtc.Mesh {
		meshMu.Lock()
		defer meshMu.Unlock()
		return mesh
	}
	peer := func(id, name, state string) {
		k := idKeys[id]
		ver := ""
		if m := getMesh(); m != nil {
			if mk := m.IDKey(id); mk != "" {
				k = mk
			}
			ver = m.Versions()[id]
		}
		ev := map[string]any{"type": "peer", "id": id, "name": name, "display": identity.Display(name, k), "tag": identity.Tag(k), "state": state, "version": ver}
		if k != "" && name != "" && (state == "joined" || state == "connecting" || state == "renamed" || state == "connected") {
			ev["keyChanged"] = c.known.Check(name, k)
		}
		c.emitIf(gen, ev)
		if m := getMesh(); m != nil && (state == "connected" || state == "gone" || state == "joined") {
			c.emitIf(gen, map[string]any{"type": "safety", "code": m.SafetyCode()})
		}
	}
	m, err := rtc.New(sig, rtc.Options{
		OnVideo: func(origin string, au []byte) bool {
			if c.current(gen) {
				c.l.OnVideo(origin, au, rtc.HasIDR(au))
			}
			return true // the app's decoder asks for a keyframe itself when it falls behind
		},
		OnAudio: func(origin string, frame []byte) {
			if c.current(gen) {
				c.l.OnAudio(origin, frame)
			}
		},
		OnPeer:    func(id, name, state string) { peer(id, name, state) },
		OnJoined:  func(id, name string) { peer(id, name, "joined") },
		OnRenamed: func(id, name string) { peer(id, name, "renamed") },
		OnKeyChanged: func(id, name string) {
			// A new identity key for a member: it is a new identity until
			// it proves the key, as on desktop.
			k := idKeys[id]
			if m := getMesh(); m != nil {
				if mk := m.IDKey(id); mk != "" {
					k = mk
				}
			}
			c.emitIf(gen, map[string]any{"type": "peer", "id": id, "name": name, "display": identity.Display(name, k),
				"tag": identity.Tag(k), "state": "connecting", "keyChanged": true})
		},
		OnEncrypted: func() {
			log.Info("the session is now end-to-end encrypted")
			c.tel.encrypted()
			c.emitIf(gen, map[string]any{"type": "encrypted", "link": link.ShareLink(server, w.Room, password, true),
				"appLink": link.AppLink(server, DefaultServer, w.Room, password, true)})
		},
		OnE2EEDowngrade: func() {
			log.Warn("leaving: the server tried to turn end-to-end encryption off")
			c.endIf(gen, errE2EEDowngrade.Error())
		},
		OnSending: func(origin string, height, top int, congested bool) {
			c.emitIf(gen, map[string]any{"type": "sending", "origin": origin, "height": height, "top": top, "congested": congested})
		},
		OnOwner: func(id string) { c.emitIf(gen, map[string]any{"type": "owner", "id": id}) },
		OnKicked: func(by string, ban bool) {
			c.emitIf(gen, map[string]any{"type": "error", "message": "removed from the room by " + by, "kicked": true, "ban": ban})
		},
		// Viewer only: no encoder (CanEncode nil), never a relay that
		// transcodes (NewTranscoder nil), no shared UDP port or router
		// mapping (Port nil: no /proc/net/route, no UPnP).
		Identity: c.key,
		Build:    meta.Build,
		Log:      log,
	})
	if err != nil {
		sig.Leave()
		c.emitIf(gen, map[string]any{"type": "error", "message": err.Error()})
		return err
	}
	meshMu.Lock()
	mesh = m
	meshMu.Unlock()
	c.mu.Lock()
	if c.gen != gen { // Leave ran meanwhile
		c.mu.Unlock()
		m.Close()
		sig.Leave()
		return errors.New("blitecore: left while joining")
	}
	c.sig, c.mesh, c.server, c.room = sig, m, server, w.Room
	viewMax := c.viewMax
	c.mu.Unlock()
	if viewMax > 0 {
		m.SetViewMaxHeight(viewMax)
	}
	c.tel.joined(w.E2EE)
	log.Info("seated", "room", w.Room, "e2ee", w.E2EE, "self", w.PeerID, "peers", len(w.Peers), "created", room == "")
	c.emitIf(gen, map[string]any{"type": "state", "state": "joined", "room": w.Room, "display": link.DisplayCode(w.Room),
		"link": link.ShareLink(server, w.Room, password, w.E2EE), "appLink": link.AppLink(server, DefaultServer, w.Room, password, w.E2EE),
		"password": password, "server": server, "e2ee": w.E2EE, "self": w.PeerID, "owner": m.Owner(),
		"safetyCode": m.SafetyCode(), "created": room == ""})
	for _, p := range w.Peers {
		peer(p.PeerID, p.Name, "connecting")
	}
	go func() {
		<-m.Done()
		reason := ""
		if err := m.SignalingErr(); err != nil {
			reason = err.Error()
		}
		log.Info("session ended", "room", w.Room, "reason", reason)
		c.tel.left()
		c.emitIf(gen, map[string]any{"type": "state", "state": "ended", "reason": reason})
	}()
	return nil
}

// Leave leaves the room (no-op when not in one).
func (c *Client) Leave() {
	defer recoverErr("Leave", nil)
	c.mu.Lock()
	sig, mesh := c.sig, c.mesh
	c.sig, c.mesh = nil, nil
	c.gen++
	c.mu.Unlock()
	if mesh != nil {
		logger().Info("leaving")
		mesh.Close()
	}
	if sig != nil {
		sig.Leave()
	}
	c.tel.left()
}

// endIf ends session gen for reason: the app is told "ended", then we
// leave (which drops the session's later events).
func (c *Client) endIf(gen int, reason string) {
	if !c.current(gen) {
		return
	}
	c.emitIf(gen, map[string]any{"type": "state", "state": "ended", "reason": reason})
	go recovered("Leave", func() {
		if c.current(gen) {
			c.Leave()
		}
	})
}

func (c *Client) curMesh() *rtc.Mesh {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mesh
}

// SetMaxLayer asks for at most layer (LayerHigh, LayerLow, LayerOff) of
// origin's video.
func (c *Client) SetMaxLayer(origin string, layer int) (err error) {
	defer recoverErr("SetMaxLayer", &err)
	mesh := c.curMesh()
	if mesh == nil {
		return errors.New("blitecore: not in a room")
	}
	if layer < LayerHigh || layer > LayerOff {
		return errors.New("blitecore: bad layer")
	}
	c.tel.setLayer(origin, layer)
	logger().Info("max layer", "origin", origin, "layer", layer)
	return mesh.SetMaxLayer(origin, layer)
}

// SetViewMaxHeight caps the video we take for a view height (the
// screen's, at most 1080; 0 = no cap), in this room and the next: at the
// view's height, or at the next rendition up when the view is at least 90%
// of it (rtc.ViewCap). It returns the decision for the app's log.
func (c *Client) SetViewMaxHeight(height int) (res string) {
	defer recoverErr("SetViewMaxHeight", nil)
	c.mu.Lock()
	c.viewMax = height
	mesh := c.mesh
	c.mu.Unlock()
	if mesh != nil {
		mesh.SetViewMaxHeight(height)
	}
	limit, rule := rtc.ViewCap(height)
	logger().Info("view max height", "view", height, "cap", limit, "rule", rule)
	return fmt.Sprintf("view %d px: cap %d (%s)", height, limit, rule)
}

// RequestKeyframe asks origin's provider for a keyframe, e.g. after a
// decoder error or a new surface. It reports whether a request went out
// (they are spaced).
func (c *Client) RequestKeyframe(origin string) (ok bool) {
	defer recoverErr("RequestKeyframe", nil)
	mesh := c.curMesh()
	return mesh != nil && mesh.RequestKeyframe(origin)
}

// NetworkChanged is told that the phone's network changed (desc for the
// log: "wifi", "cellular", "none"): connections restart ICE at once, and
// again once signaling is back if it dropped meanwhile (offers sent while
// it was down are lost).
func (c *Client) NetworkChanged(desc string) {
	defer recoverErr("NetworkChanged", nil)
	logger().Info("network", "now", desc)
	c.mu.Lock()
	c.netAt = time.Now()
	c.mu.Unlock()
	if mesh := c.curMesh(); mesh != nil && desc != "none" {
		go recovered("NetworkChanged", mesh.NetworkChanged)
	}
}

// netResume is how long after a network change a signaling resume
// restarts ICE again.
const netResume = time.Minute

func (c *Client) afterResume() {
	c.mu.Lock()
	recent := !c.netAt.IsZero() && time.Since(c.netAt) < netResume
	mesh := c.mesh
	c.mu.Unlock()
	if recent && mesh != nil {
		logger().Info("signaling back after a network change: restarting ICE")
		go recovered("NetworkChanged", mesh.NetworkChanged)
	}
}

// SafetyCode is the room's safety code ("" when not in a room).
func (c *Client) SafetyCode() string {
	defer recoverErr("SafetyCode", nil)
	if mesh := c.curMesh(); mesh != nil {
		return mesh.SafetyCode()
	}
	return ""
}

func (c *Client) current(gen int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen == gen
}

func (c *Client) emitIf(gen int, ev map[string]any) {
	if !c.current(gen) {
		return
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	defer recoverErr("OnEvent", nil)
	c.l.OnEvent(string(b))
}

// IsKeyframe reports whether an Annex-B access unit holds an IDR slice.
func IsKeyframe(au []byte) bool { return rtc.HasIDR(au) }
