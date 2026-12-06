// Package sigclient is the client side of the Blite signaling protocol.
//
// If the WebSocket drops (Wi-Fi blip, proxy restart) the client resumes its
// slot with the server's resume token for up to ResumeWindow, so peer
// connections and media keep running; only a failed resume ends the session.
// The same resume also renews the socket every Options.Renew, for proxies
// and load balancers that cap how long a WebSocket may live.
package sigclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	neturl "net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"blite/internal/identity"
	"blite/internal/proto"
	"blite/internal/redact"
	"blite/internal/room"
)

// ResumeWindow is how long the client retries resuming its slot after a
// socket drop. Longer than the server's 60 s ResumeGrace because the server
// may take 30-75 s to notice a silent drop; a server resume_failed ends it
// immediately. (var for tests.)
var ResumeWindow = 90 * time.Second

// DefaultRenew is Options.Renew when it is 0: well inside the 2 h some
// load balancers allow a WebSocket.
const DefaultRenew = time.Hour

// DefaultHeartbeat is Options.Heartbeat when it is 0: well inside the
// server's 75 s idle timeout.
const DefaultHeartbeat = 25 * time.Second

// pingEvery keeps the socket from looking idle to servers and proxies that
// don't ping themselves and only count client traffic (some drop a
// WebSocket after 10 min).
const pingEvery = 5 * time.Minute

// oldSocketGrace is how long a renewal waits for the server to close the
// old socket before closing it itself.
const oldSocketGrace = 5 * time.Second

// Event is one message from the server after the welcome.
type Event struct {
	Joined  *proto.Peer   // peer-joined
	Left    string        // peer-left: peerId
	Signal  *proto.Signal // signal from a peer
	Resumed []proto.Peer  // reconnected; the room's current members
	// Topology is the room's new relay queue (head = relay; empty = mesh).
	// Also sent right after Resumed.
	Topology *proto.Topology
	// Plan is the room's new relay plan (servers that send plans send no
	// Topology). Also sent right after Resumed.
	Plan *proto.Plan
	// RelayRefused: the server refused our relay volunteering
	// (proto.ErrRelayUnsupported).
	RelayRefused bool
	// Renamed: a member's new display name.
	Renamed *proto.PeerRenamed
	// Owner is the room's new owner; also sent after Resumed.
	Owner *string
	// Kicked: the owner removed us; the server closes us next.
	Kicked *proto.Kicked
	// Encrypted is the room's end-to-end encryption: true when the owner
	// turned it on (proto.TEncrypted), and the welcome's after Resumed.
	Encrypted *bool
	// EncryptRefused: members whose builds can't encrypt kept the room
	// from being encrypted (proto.ErrE2EEUnsupported); their peer IDs.
	EncryptRefused []string
	// SpeedTest is a token for an upload speed test we asked for
	// (RequestSpeedTest).
	SpeedTest string
	Err       error // session over: left, kicked, or resume failed
}

// Client is a connected, seated signaling session.
type Client struct {
	Welcome proto.Welcome
	Events  chan Event

	url   string
	opt   Options
	wmu   sync.Mutex // serialises writes and guards ws swaps
	ws    *websocket.Conn
	early [][]byte // messages that came before the welcome, handled first by run
	left  chan struct{}
	// leaveReason is LeaveFor's reason, set before left is closed.
	leaveReason string
	kicked      chan struct{} // closed on TKicked: don't resume
	once        sync.Once
	// rmu: one reconnect at a time, a renewal or a resume.
	rmu sync.Mutex
	// renewed carries a renewal's welcome to run, which handles it as a
	// resume once the old socket is closed.
	renewed chan seated
	// hbSupported records whether the current server advertised
	// Welcome.Heartbeat.
	hbSupported atomic.Bool
	done        chan struct{} // closed when run ends
}

type seated struct {
	ws    *websocket.Conn
	w     proto.Welcome
	early [][]byte
}

// Options for Dial. HTTPClient may be nil.
type Options struct {
	HTTPClient *http.Client
	// Identity, when set, signs Create/Join with an IDProof proving
	// possession of IDKey.
	Identity identity.Key
	// OnState is told "reconnecting" / "connected" while resuming.
	OnState func(string)
	// OnDrop is told why the socket dropped, before a resume.
	OnDrop func(error)
	// Renew moves the session to a fresh socket this often, give or take
	// 10% (0 = DefaultRenew, < 0 = never). Members see nothing.
	Renew time.Duration
	// Heartbeat sends app-level liveness pings ("hb") this often when the
	// server advertises Welcome.Heartbeat (0 = DefaultHeartbeat, < 0 = never).
	Heartbeat time.Duration
}

func signSeatProof(url, op, roomCode string, key identity.Key, idKey string) (idKeyOut, idProof string, idTime int64) {
	if len(key.Private) == 0 {
		return idKey, "", 0
	}
	pub := key.Public()
	if idKey == "" {
		idKey = pub
	}
	if idKey != pub {
		return idKey, "", 0
	}
	t := time.Now().Unix()
	msg := proto.IDProofMessage(proto.ProofHost(url), op, roomCode, t, idKey)
	return idKey, base64.StdEncoding.EncodeToString(key.Sign(proto.IDProofPurpose, msg)), t
}

// Create dials url and creates a room.
func Create(ctx context.Context, url string, m proto.Create, o Options) (*Client, error) {
	m.T = proto.TCreate
	if m.IDProof == "" && len(o.Identity.Private) > 0 {
		code := ""
		if m.Room != "" {
			code = room.NormalizeCode(m.Room)
		}
		m.IDKey, m.IDProof, m.IDTime = signSeatProof(url, proto.TCreate, code, o.Identity, m.IDKey)
	}
	return enter(ctx, url, m, o)
}

// Join dials url and joins a room.
func Join(ctx context.Context, url string, m proto.Join, o Options) (*Client, error) {
	m.T = proto.TJoin
	if m.IDProof == "" && len(o.Identity.Private) > 0 {
		m.IDKey, m.IDProof, m.IDTime = signSeatProof(url, proto.TJoin, room.NormalizeCode(m.Room), o.Identity, m.IDKey)
	}
	return enter(ctx, url, m, o)
}

// ProbeStatus is what Probe learned about a room.
type ProbeStatus int

const (
	ProbeGone        ProbeStatus = iota // probe-result {exists: false}
	ProbeExists                         // probe-result {exists: true}
	ProbeUnsupported                    // older server (bad_request)
)

// Probe asks url whether room exists with password, without joining it.
// Older servers that don't understand probe reply bad_request, reported as
// ProbeUnsupported.
func Probe(ctx context.Context, url, room, password string, o Options) (ProbeStatus, error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(dctx, url, &websocket.DialOptions{HTTPClient: o.HTTPClient})
	if err != nil {
		return 0, dialErr(url, err)
	}
	ws.SetReadLimit(64 << 10)
	b, _ := json.Marshal(proto.Probe{T: proto.TProbe, Room: room, Password: password})
	if err := ws.Write(dctx, websocket.MessageText, b); err != nil {
		ws.CloseNow()
		return 0, err
	}
	_, b, err = ws.Read(dctx)
	ws.Close(websocket.StatusNormalClosure, "")
	if err != nil {
		return 0, err
	}
	var env proto.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return 0, err
	}
	switch env.T {
	case proto.TProbeResult:
		var r proto.ProbeResult
		if err := json.Unmarshal(b, &r); err != nil {
			return 0, err
		}
		if r.Exists {
			return ProbeExists, nil
		}
		return ProbeGone, nil
	case proto.TError:
		var e proto.Error
		if err := json.Unmarshal(b, &e); err != nil {
			return 0, err
		}
		if e.Code == proto.ErrBadRequest {
			return ProbeUnsupported, nil
		}
		return 0, ServerError(e.Code)
	default:
		return 0, fmt.Errorf("unexpected probe reply %q", env.T)
	}
}

// ServerError is an error code returned by the server.
type ServerError string

func (e ServerError) Error() string { return "server: " + string(e) }

// errResumeFailed marks an Event.Err produced when resume() fails.
var errResumeFailed = errors.New("resume failed")

// SlotLost reports whether err (an Event.Err) ended the session because
// the server no longer had our slot when we resumed (resume_failed): it
// restarted without our room, or another server held us meanwhile. The
// room may well still be there; a fresh join gets back in.
func SlotLost(err error) bool {
	var se ServerError
	return errors.As(err, &se) && se == proto.ErrResumeFail
}

// ResumeFailed reports whether err (an Event.Err) ended the session because
// signaling was lost and resume() failed (for any reason: server refusal or
// network/DNS/timeout).
func ResumeFailed(err error) bool {
	return errors.Is(err, errResumeFailed)
}

// IsAnyServerError reports whether err wraps any ServerError returned by the
// server.
func IsAnyServerError(err error) bool {
	var se ServerError
	return errors.As(err, &se)
}

// maxEarly caps the messages we keep that arrive before the welcome: the
// server seats us before sending it, so members may already signal us (an
// end-to-end exchange key).
const maxEarly = 64

// errSent wraps dialSeat's errors after first went out: the server may have
// acted on it (moved our slot to this socket) even though we got no welcome.
var errSent = errors.New("sent")

// dialSeat opens a socket, sends first, and reads the welcome. Messages
// that arrive before it are returned in early, in order.
func dialSeat(ctx context.Context, url string, first any, o Options) (*websocket.Conn, proto.Welcome, [][]byte, error) {
	var w proto.Welcome
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(dctx, url, &websocket.DialOptions{HTTPClient: o.HTTPClient})
	if err != nil {
		return nil, w, nil, dialErr(url, err)
	}
	ws.SetReadLimit(64 << 10)
	b, _ := json.Marshal(first)
	if err := ws.Write(dctx, websocket.MessageText, b); err != nil {
		ws.CloseNow()
		return nil, w, nil, err
	}
	var early [][]byte
	for {
		_, b, err = ws.Read(dctx)
		if err != nil {
			ws.CloseNow()
			return nil, w, nil, fmt.Errorf("%w: %w", errSent, err)
		}
		var env proto.Envelope
		json.Unmarshal(b, &env)
		switch env.T {
		case proto.TWelcome:
			if err := json.Unmarshal(b, &w); err != nil {
				ws.CloseNow()
				return nil, w, nil, fmt.Errorf("%w: %w", errSent, err)
			}
			if w.V > proto.Version {
				// A newer protocol than ours: only an update can talk to it.
				ws.CloseNow()
				return nil, w, nil, fmt.Errorf("%w: %w", errSent, ServerError(proto.ErrUpdateRequired))
			}
			return ws, w, early, nil
		case proto.TError:
			var e proto.Error
			json.Unmarshal(b, &e)
			ws.CloseNow()
			return nil, w, nil, fmt.Errorf("%w: %w", errSent, ServerError(e.Code))
		}
		if len(early) == maxEarly {
			ws.CloseNow()
			return nil, w, nil, fmt.Errorf("%w: no welcome after %d messages (last %q)", errSent, maxEarly, env.T)
		}
		early = append(early, b)
	}
}

func enter(ctx context.Context, url string, first any, o Options) (*Client, error) {
	ws, w, early, err := dialSeat(ctx, url, first, o)
	if err != nil {
		return nil, err
	}
	c := &Client{Welcome: w, Events: make(chan Event, 64), url: url, opt: o, ws: ws, early: early, left: make(chan struct{}), kicked: make(chan struct{}), renewed: make(chan seated, 1), done: make(chan struct{})}
	c.hbSupported.Store(w.Heartbeat)
	go c.run()
	go c.keepalive()
	return c, nil
}

func (c *Client) conn() *websocket.Conn {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws
}

func (c *Client) state(s string) {
	if c.opt.OnState != nil {
		c.opt.OnState(s)
	}
}

func (c *Client) hasLeft() bool {
	select {
	case <-c.left:
		return true
	default:
		return false
	}
}

// run reads until the socket drops, then resumes; it closes Events at the end.
func (c *Client) run() {
	defer close(c.Events)
	defer close(c.done)
	ws := c.conn()
	for {
		for _, b := range c.early {
			c.handle(b)
		}
		c.early = nil
		// ws, not c.conn(): if a second renewal swaps sockets between our
		// taking this one and reading it, this one must still be read.
		err := c.readLoop(ws)
		if c.hasLeft() {
			c.Events <- Event{Err: errors.New("left")}
			return
		}
		select {
		case <-c.kicked:
			c.Events <- Event{Err: errors.New("kicked")}
			return
		default:
		}
		c.rmu.Lock()
		var w proto.Welcome
		select {
		case r := <-c.renewed: // a renewal replaced the socket
			ws, w, c.early = r.ws, r.w, r.early
		default:
			if c.opt.OnDrop != nil {
				c.opt.OnDrop(err)
			}
			c.state("reconnecting")
			var rerr error
			if ws, w, rerr = c.resume(); rerr != nil {
				c.rmu.Unlock()
				if c.hasLeft() {
					c.Events <- Event{Err: errors.New("left")}
					return
				}
				c.Events <- Event{Err: fmt.Errorf("signaling lost (%v); %w: %w", err, errResumeFailed, rerr)}
				return
			}
			c.state("connected")
		}
		c.hbSupported.Store(w.Heartbeat)
		c.rmu.Unlock()
		c.Events <- Event{Resumed: w.Peers}
		if w.Plan != nil {
			c.Events <- Event{Plan: w.Plan}
		} else {
			c.Events <- Event{Topology: &proto.Topology{T: proto.TTopology, Queue: w.RelayQueue, Paused: w.RelayPaused, Waiting: w.RelayWaiting}}
		}
		owner := w.Owner
		c.Events <- Event{Owner: &owner}
		e2ee := w.E2EE
		c.Events <- Event{Encrypted: &e2ee}
	}
}

// resume retries with backoff until ResumeWindow runs out or the server says no.
func (c *Client) resume() (*websocket.Conn, proto.Welcome, error) {
	deadline := time.Now().Add(ResumeWindow)
	wait := 500 * time.Millisecond
	msg := c.resumeMsg()
	for {
		if c.hasLeft() {
			return nil, proto.Welcome{}, errors.New("left")
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		doneDial := make(chan struct{})
		go func() {
			select {
			case <-c.left:
				cancel()
			case <-doneDial:
			}
		}()
		ws, w, early, err := dialSeat(ctx, c.url, msg, c.opt)
		close(doneDial)
		cancel()
		if err == nil {
			c.wmu.Lock()
			c.ws = ws
			c.wmu.Unlock()
			c.early = early // handled by run after the resume events
			return ws, w, nil
		}
		var se ServerError
		if errors.As(err, &se) {
			return nil, w, err // resume_failed: slot gone, retrying won't help
		}
		if time.Now().Add(wait).After(deadline) {
			return nil, w, err
		}
		timer := time.NewTimer(wait)
		select {
		case <-c.left:
			timer.Stop()
			return nil, proto.Welcome{}, errors.New("left")
		case <-timer.C:
		}
		if wait < 5*time.Second {
			wait *= 2
		}
	}
}

func (c *Client) resumeMsg() proto.Resume {
	return proto.Resume{T: proto.TResume, Room: c.Welcome.Room, PeerID: c.Welcome.PeerID, Token: c.Welcome.Resume}
}

// keepalive sends app-level heartbeats, pings every pingEvery and renews the
// socket every Options.Renew until the session ends.
func (c *Client) keepalive() {
	every := c.opt.Renew
	if every == 0 {
		every = DefaultRenew
	}
	hbEvery := c.opt.Heartbeat
	if hbEvery == 0 {
		hbEvery = DefaultHeartbeat
	}
	var hbC <-chan time.Time
	if hbEvery > 0 {
		hbt := time.NewTicker(hbEvery)
		defer hbt.Stop()
		hbC = hbt.C
	}
	tick := time.Minute
	if every > 0 && every < tick {
		tick = every
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	next, ping := time.Now().Add(jitter(every)), time.Now().Add(pingEvery)
	for {
		select {
		case <-c.done:
			return
		case <-hbC:
			if c.hbSupported.Load() && !c.hasLeft() {
				_ = c.send(proto.Envelope{T: proto.THeartbeat})
			}
			continue
		case <-t.C:
		}
		now := time.Now()
		if every > 0 && !now.Before(next) {
			if c.renew() {
				next = now.Add(jitter(every))
			} else {
				next = now.Add(min(every, time.Minute)) // try again soon
			}
			ping = now.Add(pingEvery)
			continue
		}
		if !now.Before(ping) {
			ping = now.Add(pingEvery)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			c.conn().Ping(ctx) // a dead socket is run's business
			cancel()
		}
	}
}

// jitter is d give or take 10%, so clients that joined together don't all
// renew together.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return d - d/10 + rand.N(d/5+1)
}

// renew resumes on a new socket and switches to it. The server moves our
// slot to the new socket, then closes the old one once what was queued on
// it is out; run reads the old one to its end first, so nothing is lost or
// reordered. It reports false if it couldn't (the old socket carries on).
func (c *Client) renew() bool {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	select {
	case <-c.done: // the session ended while we waited for rmu
		return false
	default:
	}
	if c.hasLeft() || len(c.renewed) > 0 { // run hasn't taken the last one yet
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	ws, w, early, err := dialSeat(ctx, c.url, c.resumeMsg(), c.opt)
	cancel()
	if errors.Is(err, errSent) {
		// The server may have moved our slot to the socket that just
		// failed: drop the old one too, so run resumes properly.
		c.conn().CloseNow()
		return false
	}
	if err != nil {
		return false
	}
	c.wmu.Lock()
	if c.hasLeft() {
		// Our Leave may have gone out on the old socket after the server
		// moved us: say it again here.
		b, _ := json.Marshal(proto.Leave{T: proto.TLeave, Reason: c.leaveReason})
		wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ws.Write(wctx, websocket.MessageText, b)
		cancel()
		c.wmu.Unlock()
		ws.Close(websocket.StatusNormalClosure, "")
		return false
	}
	old := c.ws
	c.ws = ws
	c.wmu.Unlock()
	c.renewed <- seated{ws: ws, w: w, early: early}
	// Servers that don't close a replaced socket: close it ourselves.
	time.AfterFunc(oldSocketGrace, func() { old.Close(websocket.StatusNormalClosure, "renewed") })
	return true
}

func (c *Client) readLoop(ws *websocket.Conn) error {
	for {
		_, b, err := ws.Read(context.Background())
		if err != nil {
			return err
		}
		c.handle(b)
	}
}

// handle turns one server message into events.
func (c *Client) handle(b []byte) {
	var env proto.Envelope
	if json.Unmarshal(b, &env) != nil {
		return
	}
	switch env.T {
	case proto.TPeerJoined:
		var m proto.PeerJoined
		if json.Unmarshal(b, &m) == nil {
			p := m.Peer
			c.Events <- Event{Joined: &p}
		}
	case proto.TPeerLeft:
		var m proto.PeerLeft
		if json.Unmarshal(b, &m) == nil {
			c.Events <- Event{Left: m.PeerID}
		}
	case proto.TSignal:
		var m proto.Signal
		if json.Unmarshal(b, &m) == nil {
			c.Events <- Event{Signal: &m}
		}
	case proto.TTopology:
		var m proto.Topology
		if json.Unmarshal(b, &m) == nil {
			c.Events <- Event{Topology: &m}
		}
	case proto.TPlan:
		var m proto.Plan
		if json.Unmarshal(b, &m) == nil {
			c.Events <- Event{Plan: &m}
		}
	case proto.TPeerRenamed:
		var m proto.PeerRenamed
		if json.Unmarshal(b, &m) == nil {
			c.Events <- Event{Renamed: &m}
		}
	case proto.TOwner:
		var m proto.Owner
		if json.Unmarshal(b, &m) == nil {
			c.Events <- Event{Owner: &m.PeerID}
		}
	case proto.TKicked:
		var m proto.Kicked
		if json.Unmarshal(b, &m) == nil {
			select {
			case <-c.kicked:
			default:
				close(c.kicked)
			}
			c.Events <- Event{Kicked: &m}
		}
	case proto.TSpeedTest:
		var m proto.SpeedTest
		if json.Unmarshal(b, &m) == nil && m.Token != "" {
			c.Events <- Event{SpeedTest: m.Token}
		}
	case proto.TEncrypted:
		on := true
		c.Events <- Event{Encrypted: &on}
	case proto.TError:
		// no_peer etc. are informational.
		var e proto.Error
		if json.Unmarshal(b, &e) != nil {
			return
		}
		switch e.Code {
		case proto.ErrRelayUnsupported:
			c.Events <- Event{RelayRefused: true}
		case proto.ErrE2EEUnsupported:
			c.Events <- Event{EncryptRefused: append([]string{}, e.Peers...)}
		}
	}
}

func (c *Client) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, b)
}

// Signal sends opaque data to a peer. While reconnecting it fails; callers
// (ICE trickle) tolerate that.
func (c *Client) Signal(to string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return c.send(proto.Signal{T: proto.TSignal, To: to, Data: raw})
}

// Volunteer joins (on) or leaves the room's relay queue.
func (c *Client) Volunteer(on bool) error {
	return c.send(proto.RelayVolunteer{T: proto.TRelayVolunteer, On: on})
}

// AvoidRelay asks not to be homed on relay.
func (c *Client) AvoidRelay(relay string) error {
	return c.send(proto.RelayAvoid{T: proto.TRelayAvoid, Relay: relay})
}

// Caps reports what we could do as a relay.
func (c *Client) Caps(m proto.Caps) error {
	m.T = proto.TCaps
	return c.send(m)
}

// Rename sets our display name in the room.
func (c *Client) Rename(name string) error {
	return c.send(proto.Rename{T: proto.TRename, Name: name})
}

// Sharing tells the server whether we are sharing video right now.
func (c *Client) Sharing(on bool) error {
	return c.send(proto.Sharing{T: proto.TSharing, On: on})
}

// Transfer (owner) makes peerID the room's owner.
func (c *Client) Transfer(peerID string) error {
	return c.send(proto.Transfer{T: proto.TTransfer, PeerID: peerID})
}

// Kick (owner) removes peerID from the room; ban also bars it from coming back.
func (c *Client) Kick(peerID string, ban bool) error {
	return c.send(proto.Kick{T: proto.TKick, PeerID: peerID, Ban: ban})
}

// Encrypt (owner) turns on end-to-end encryption for the room.
func (c *Client) Encrypt() error {
	return c.send(proto.Encrypt{T: proto.TEncrypt})
}

// leaveCloseWait bounds how long Leave waits for the server to close the
// socket after our Leave before dropping it itself. A full close handshake
// can take 5 s or more when the server doesn't answer; on quit that is time
// the process runs on after its UI is gone.
var leaveCloseWait = time.Second

// Leave tells the server we're gone and closes the socket.
func (c *Client) Leave() { c.LeaveFor("") }

// LeaveFor is Leave with a reason (proto.LeaveUpdate). It returns within
// about leaveCloseWait (plus the Leave write's own timeout).
//
// The Leave is out once send returns: Write has handed the frame to the
// socket, and closing a socket still sends what is queued on it. The server
// closes the socket when it has read the Leave, which ends run (it keeps
// reading meanwhile, so nothing unread makes our close a reset); we wait for
// that, then close without a handshake. A renewal that moved us to a new
// socket repeats the Leave there (renew checks hasLeft under wmu).
func (c *Client) LeaveFor(reason string) {
	c.once.Do(func() {
		c.leaveReason = reason
		close(c.left)
		c.send(proto.Leave{T: proto.TLeave, Reason: reason})
		t := time.NewTimer(leaveCloseWait)
		defer t.Stop()
		select {
		case <-c.done: // the server closed us: the Leave arrived
		case <-t.C:
		}
		c.conn().CloseNow()
	})
}

// Drop closes the socket without leaving (tests: simulates a network blip).
func (c *Client) Drop() { c.conn().CloseNow() }

// IsServerError reports whether err is the given server error code.
func IsServerError(err error, code string) bool {
	var se ServerError
	return errors.As(err, &se) && string(se) == code
}

type redactedDialError struct {
	msg   string
	inner error
}

func (e redactedDialError) Error() string { return e.msg }
func (e redactedDialError) Unwrap() error { return e.inner }

func dialErr(url string, err error) error {
	var inner error
	var opErr *net.OpError
	switch {
	case errors.Is(err, context.Canceled):
		inner = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		inner = context.DeadlineExceeded
	case errors.As(err, &opErr) && opErr != nil:
		var sub error
		if opErr.Err != nil {
			var ue *neturl.Error
			if s := opErr.Err.Error(); !errors.As(opErr.Err, &ue) && redact.Text(s) == s {
				sub = opErr.Err
			} else {
				sub = errors.New(redact.Text(s))
			}
		}
		inner = &net.OpError{
			Op:     opErr.Op,
			Net:    opErr.Net,
			Source: opErr.Source,
			Addr:   opErr.Addr,
			Err:    sub,
		}
	}
	return redactedDialError{
		msg:   fmt.Sprintf("dial %s: %s", redact.URL(url), redact.Text(err.Error())),
		inner: inner,
	}
}
