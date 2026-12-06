package rtc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"

	"blite/internal/e2ee"
	"blite/internal/identity"
	"blite/internal/proto"
	"blite/internal/server"
	"blite/internal/sigclient"
)

// injectProxy forwards a client's socket to the server at upWS and lets the
// test send that client extra messages as if the server sent them. rewrite,
// if set, may change each server message on the way.
func injectProxy(t *testing.T, upWS string, rewrite func([]byte) []byte) (proxyWS string, inject func(v any)) {
	t.Helper()
	var mu sync.Mutex
	var cur *websocket.Conn
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		down, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer down.CloseNow()
		up, _, err := websocket.Dial(r.Context(), upWS, nil)
		if err != nil {
			return
		}
		defer up.CloseNow()
		mu.Lock()
		cur = down
		mu.Unlock()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			defer cancel()
			for {
				typ, b, err := down.Read(ctx)
				if err != nil || up.Write(ctx, typ, b) != nil {
					return
				}
			}
		}()
		for {
			typ, b, err := up.Read(ctx)
			if err != nil {
				return
			}
			if rewrite != nil {
				b = rewrite(b)
			}
			if down.Write(ctx, typ, b) != nil {
				return
			}
		}
	}))
	t.Cleanup(ts.Close)
	inject = func(v any) {
		t.Helper()
		b, _ := json.Marshal(v)
		mu.Lock()
		c := cur
		mu.Unlock()
		if c == nil || c.Write(context.Background(), websocket.MessageText, b) != nil {
			t.Fatal("inject: no client socket")
		}
	}
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws", inject
}

// A peer-joined for a member we already have, carrying another identity key,
// is handled like a changed key on resume: connection and exchange key
// dropped, our sender key replaced, OnKeyChanged told. The same key again
// changes nothing.
func TestPeerJoinedKeyChangeRekeys(t *testing.T) {
	origDelay, origGrace := keySwitchDelay, keyGrace
	keySwitchDelay, keyGrace = 40*time.Millisecond, 40*time.Millisecond
	defer func() { keySwitchDelay, keyGrace = origDelay, origGrace }()

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	upWS := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	proxyWS, inject := injectProxy(t, upWS, nil)

	ctx := context.Background()
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}

	var mu sync.Mutex
	var keyChanged []string
	var joined int
	renamed := make(chan string, 4)

	ak := identity.Ephemeral()
	asig, err := sigclient.Create(ctx, proxyWS, proto.Create{Name: "alice", IDKey: ak.Public(), Client: cm, E2EE: true}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	alice, err := New(asig, Options{
		Identity: ak, Build: proto.E2EEBuild, Log: quiet,
		OnKeyChanged: func(id, name string) {
			mu.Lock()
			keyChanged = append(keyChanged, id+"/"+name)
			mu.Unlock()
		},
		OnJoined: func(string, string) {
			mu.Lock()
			joined++
			mu.Unlock()
		},
		OnRenamed: func(_, name string) { renamed <- name },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	bk := identity.Ephemeral()
	bsig, err := sigclient.Join(ctx, upWS, proto.Join{Room: asig.Welcome.Room, Name: "bob", IDKey: bk.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := New(bsig, Options{Identity: bk, Build: proto.E2EEBuild, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	bobID := bsig.Welcome.PeerID

	waitMesh(t, "alice-bob connected with E2EE keys", 10*time.Second, func() bool {
		alice.mu.Lock()
		r := alice.peers[bobID]
		alice.mu.Unlock()
		alice.crypt.Load().mu.Lock()
		_, hasKX := alice.crypt.Load().peerKX[bobID]
		alice.crypt.Load().mu.Unlock()
		return r != nil && r.connected.Load() && hasKX && bob.crypt.Load().ring.Has(alice.crypt.Load().sender().KID)
	})
	alice.mu.Lock()
	oldRemote := alice.peers[bobID]
	alice.mu.Unlock()
	oldKID := alice.crypt.Load().sender().KID
	mu.Lock()
	joinedBefore := joined
	mu.Unlock()

	// marker waits until alice's loop handled everything injected before it.
	marker := func(name string) {
		t.Helper()
		inject(proto.PeerRenamed{T: proto.TPeerRenamed, PeerID: "marker", Name: name})
		select {
		case got := <-renamed:
			if got != name {
				t.Fatalf("renamed %q, want %q", got, name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("marker %q never handled", name)
		}
	}
	announce := func(key string) {
		inject(proto.PeerJoined{T: proto.TPeerJoined, Peer: proto.Peer{PeerID: bobID, Name: "bob", IDKey: key, Client: cm.Label(), Build: proto.E2EEBuild}})
	}

	// Same key: nothing changes.
	announce(bk.Public())
	marker("m1")
	time.Sleep(3 * keySwitchDelay)
	alice.mu.Lock()
	same := alice.peers[bobID] == oldRemote
	alice.mu.Unlock()
	alice.crypt.Load().mu.Lock()
	_, hasKX := alice.crypt.Load().peerKX[bobID]
	alice.crypt.Load().mu.Unlock()
	mu.Lock()
	kc := len(keyChanged)
	mu.Unlock()
	if !same || oldRemote.closing.Load() || !hasKX || kc != 0 || alice.crypt.Load().sender().KID != oldKID {
		t.Fatalf("same key changed things: sameRemote=%v closing=%v hasKX=%v keyChanged=%d rekeyed=%v",
			same, oldRemote.closing.Load(), hasKX, kc, alice.crypt.Load().sender().KID != oldKID)
	}
	if _, ok := alice.decAudio(bobID, bob.encAudio([]byte{1, 2, 3})); !ok {
		t.Fatal("bob's sender key lost on a same-key peer-joined")
	}

	// Another key: like a changed key on resume.
	fake := identity.Ephemeral().Public()
	announce(fake)
	waitMesh(t, "alice rekeys and reports the changed key", 5*time.Second, func() bool {
		mu.Lock()
		n := len(keyChanged)
		mu.Unlock()
		return n == 1 && alice.crypt.Load().sender().KID != oldKID
	})
	mu.Lock()
	if keyChanged[0] != bobID+"/bob" || joined != joinedBefore {
		t.Fatalf("OnKeyChanged %v, OnJoined calls %d (before %d)", keyChanged, joined, joinedBefore)
	}
	mu.Unlock()
	if alice.IDKey(bobID) != fake {
		t.Fatal("bob's identity key not updated")
	}
	if !oldRemote.closing.Load() {
		t.Fatal("bob's connection was not dropped")
	}
	alice.crypt.Load().mu.Lock()
	_, hasKX = alice.crypt.Load().peerKX[bobID]
	alice.crypt.Load().mu.Unlock()
	if hasKX {
		t.Fatal("bob's exchange key kept")
	}
	if _, ok := alice.decAudio(bobID, bob.encAudio([]byte{1, 2, 4})); ok {
		t.Fatal("bob's sender key kept")
	}
	if _, ok := bob.decAudio(asig.Welcome.PeerID, alice.encAudio([]byte{9})); ok {
		t.Fatal("alice's new sender key went to the old exchange key")
	}
}

// Signals from someone who isn't a member are ignored (and logged once in a
// while), never reaching the identity check or OnPeer.
func TestSignalFromNonMemberIgnored(t *testing.T) {
	var logMu sync.Mutex
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(lockedWriter{&logMu, &logBuf}, nil))
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	proxyWS, inject := injectProxy(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws", nil)

	strangerLog.Lock()
	strangerLog.at = time.Time{}
	strangerLog.Unlock()

	var peerEvents atomic.Int32
	renamed := make(chan struct{}, 1)
	ak := identity.Ephemeral()
	asig, err := sigclient.Create(context.Background(), proxyWS, proto.Create{Name: "alice", IDKey: ak.Public()}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	alice, err := New(asig, Options{Identity: ak, Log: log,
		OnPeer:    func(string, string, string) { peerEvents.Add(1) },
		OnRenamed: func(string, string) { renamed <- struct{}{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	offer, _ := json.Marshal(signalMsg{SDP: &webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "v=0\r\na=fingerprint:sha-256 AB\r\n"}, Sig: []byte("x")})
	for range 3 {
		inject(proto.Signal{T: proto.TSignal, From: "ghost", Data: offer})
	}
	inject(proto.PeerRenamed{T: proto.TPeerRenamed, PeerID: "marker", Name: "m"})
	select {
	case <-renamed:
	case <-time.After(5 * time.Second):
		t.Fatal("marker never handled")
	}
	alice.mu.Lock()
	_, has := alice.peers["ghost"]
	alice.mu.Unlock()
	logMu.Lock()
	out := logBuf.String()
	logMu.Unlock()
	if has || peerEvents.Load() != 0 {
		t.Fatalf("ghost got a peer (%v) or OnPeer events (%d)", has, peerEvents.Load())
	}
	if strings.Contains(out, "identity check failed") {
		t.Fatalf("ghost's signal reached the identity check:\n%s", out)
	}
	if n := strings.Count(out, "non-member"); n != 1 {
		t.Fatalf("logged %d times, want once:\n%s", n, out)
	}
}

// A member announcing another member's key id first doesn't keep the real
// owner's key out: keys are held per sender.
func TestKIDSquatDoesNotBlockOwner(t *testing.T) {
	m := newTestMeshForUpload(t)
	m.origins = map[string]*origin{}
	m.crypt.Store(newCrypt("carol"))
	alice, bob := newCrypt("alice"), newCrypt("bob")
	m.crypt.Load().peerKX["alice"], m.crypt.Load().peerKX["bob"] = alice.ex.Public(), bob.ex.Public()
	carolPub := m.crypt.Load().ex.Public()

	squat := &e2ee.SenderKey{KID: alice.cur.KID, Key: e2ee.NewSenderKey().Key}
	sealed, err := bob.ex.SealKey(carolPub, squat)
	if err != nil {
		t.Fatal(err)
	}
	m.gotKey("bob", keyMsg{Sealed: sealed})
	if sealed, err = alice.ex.SealKey(carolPub, alice.cur); err != nil {
		t.Fatal(err)
	}
	m.gotKey("alice", keyMsg{Sealed: sealed})

	if _, ok := m.decAudio("alice", alice.cur.EncryptAudio([]byte{1})); !ok {
		t.Fatal("alice's key refused after bob announced its id")
	}
	if _, ok := m.decVideo("alice", "", alice.cur.EncryptVideo([]byte{0, 0, 0, 1, 0x41, 2})); !ok {
		t.Fatal("alice's video refused after bob announced her key id")
	}

	// Forgetting bob leaves alice's key in place.
	m.cryptForget("bob", 0)
	if _, ok := m.decAudio("alice", alice.cur.EncryptAudio([]byte{3})); !ok {
		t.Fatal("forgetting bob dropped alice's key")
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// A server listing us among the members (welcome, resume or peer-joined) is
// ignored: we never become our own peer.
func TestOwnPeerIDIgnored(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	fake := identity.Ephemeral().Public()
	var welcomes atomic.Int32
	proxyWS, inject := injectProxy(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws", func(b []byte) []byte {
		var env proto.Envelope
		var w proto.Welcome
		if json.Unmarshal(b, &env) != nil || env.T != proto.TWelcome || json.Unmarshal(b, &w) != nil {
			return b
		}
		welcomes.Add(1)
		w.Peers = append(w.Peers, proto.Peer{PeerID: w.PeerID, Name: "me", IDKey: fake})
		out, _ := json.Marshal(w)
		return out
	})

	var joined, keyChanged, peerEvents atomic.Int32
	renamed := make(chan string, 4)
	ak := identity.Ephemeral()
	asig, err := sigclient.Create(context.Background(), proxyWS, proto.Create{Name: "alice", IDKey: ak.Public(), E2EE: true,
		Client: &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	me := asig.Welcome.PeerID
	alice, err := New(asig, Options{Identity: ak, Build: proto.E2EEBuild, Log: quiet,
		OnJoined:     func(string, string) { joined.Add(1) },
		OnKeyChanged: func(string, string) { keyChanged.Add(1) },
		OnPeer:       func(string, string, string) { peerEvents.Add(1) },
		OnRenamed:    func(_, name string) { renamed <- name },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	marker := func(name string) {
		t.Helper()
		inject(proto.PeerRenamed{T: proto.TPeerRenamed, PeerID: "marker", Name: name})
		select {
		case <-renamed:
		case <-time.After(10 * time.Second):
			t.Fatalf("marker %q never handled", name)
		}
	}
	check := func(when string) {
		t.Helper()
		alice.mu.Lock()
		member, _ := alice.members[me]
		_, peer := alice.peers[me]
		alice.mu.Unlock()
		alice.crypt.Load().mu.Lock()
		kx := alice.crypt.Load().kxSent[me]
		alice.crypt.Load().mu.Unlock()
		if member || peer || kx || alice.IDKey(me) != "" || joined.Load() != 0 || keyChanged.Load() != 0 || peerEvents.Load() != 0 {
			t.Fatalf("%s: we became our own peer: member=%v peer=%v kx=%v idKey=%q joined=%d keyChanged=%d onPeer=%d",
				when, member, peer, kx, alice.IDKey(me), joined.Load(), keyChanged.Load(), peerEvents.Load())
		}
	}
	marker("m1")
	check("welcome")

	inject(proto.PeerJoined{T: proto.TPeerJoined, Peer: proto.Peer{PeerID: me, Name: "me", IDKey: fake}})
	marker("m2")
	check("peer-joined")

	asig.Drop()
	waitMesh(t, "resumed", 10*time.Second, func() bool { return welcomes.Load() >= 2 })
	marker("m3")
	check("resume")
}
