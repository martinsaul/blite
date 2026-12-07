package rtc

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"blite/internal/identity"
	"blite/internal/proto"
	"blite/internal/server"
	"blite/internal/sigclient"
)

// Resumed with a departed member (including a member we only reached through a
// relay and never had in m.peers) drops that member's exchange and sender keys,
// fires OnPeer("gone"), and rotates our own sender key so the departed member
// can't decrypt subsequent frames.
func TestResumedMemberGoneRekeys(t *testing.T) {
	origDelay, origGrace := keySwitchDelay, keyGrace
	keySwitchDelay = 40 * time.Millisecond
	keyGrace = 40 * time.Millisecond

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Log: quiet})
	upTS := httptest.NewServer(srv)
	defer upTS.Close()
	upWS := "ws" + strings.TrimPrefix(upTS.URL, "http") + "/ws"

	var gateMu sync.Mutex
	var holdResume chan struct{} // when non-nil, holds resume handshakes until closed

	proxyTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		go func() {
			defer cancel()
			for {
				typ, b, err := down.Read(ctx)
				if err != nil {
					return
				}
				var env proto.Envelope
				if json.Unmarshal(b, &env) == nil && env.T == proto.TResume {
					gateMu.Lock()
					ch := holdResume
					gateMu.Unlock()
					if ch != nil {
						select {
						case <-ch:
						case <-ctx.Done():
							return
						}
					}
				}
				if up.Write(ctx, typ, b) != nil {
					return
				}
			}
		}()
		for {
			typ, b, err := up.Read(ctx)
			if err != nil {
				return
			}
			if down.Write(ctx, typ, b) != nil {
				return
			}
		}
	}))
	defer proxyTS.Close()
	proxyWS := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/ws"

	ctx := context.Background()
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}

	var goneMu sync.Mutex
	gonePeers := map[string]bool{}

	ak := identity.Ephemeral()
	asig, err := sigclient.Create(ctx, proxyWS, proto.Create{Name: "alice", IDKey: ak.Public(), Client: cm, E2EE: true}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	alice, err := New(asig, Options{
		Identity: ak,
		Build:    proto.E2EEBuild,
		Log:      quiet,
		OnPeer: func(id, _, state string) {
			if state == "gone" {
				goneMu.Lock()
				gonePeers[id] = true
				goneMu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		alice.Close()
		keySwitchDelay, keyGrace = origDelay, origGrace
	}()

	// Carol joins and volunteers as the room's relay.
	ck := identity.Ephemeral()
	csig, err := sigclient.Join(ctx, upWS, proto.Join{Room: asig.Welcome.Room, Name: "carol", IDKey: ck.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	carol, err := New(csig, Options{Identity: ck, Build: proto.E2EEBuild, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer carol.Close()
	if err := carol.Volunteer(true); err != nil {
		t.Fatal(err)
	}
	waitMesh(t, "carol active as relay on alice", 10*time.Second, func() bool {
		return slices.Equal(alice.Relays(), []string{csig.Welcome.PeerID})
	})

	// Dave joins while relay mode is active: Dave connects only to Carol, so
	// Alice never has Dave in m.peers (only in m.members), yet exchanges E2EE keys.
	dk := identity.Ephemeral()
	dsig, err := sigclient.Join(ctx, upWS, proto.Join{Room: asig.Welcome.Room, Name: "dave", IDKey: dk.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	dave, err := New(dsig, Options{Identity: dk, Build: proto.E2EEBuild, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	daveID := dsig.Welcome.PeerID

	waitMesh(t, "alice and dave exchange E2EE keys", 10*time.Second, func() bool {
		alice.crypt.Load().mu.Lock()
		_, aHasKX := alice.crypt.Load().peerKX[daveID]
		aHasOwner := len(alice.crypt.Load().kids[daveID]) > 0
		alice.crypt.Load().mu.Unlock()
		return aHasKX && aHasOwner && dave.crypt.Load().ring.Has(alice.crypt.Load().sender().KID)
	})
	alice.mu.Lock()
	_, daveDirect := alice.peers[daveID]
	alice.mu.Unlock()
	if daveDirect {
		t.Fatal("expected dave to be relayed-only (not in alice.peers)")
	}

	aliceID := asig.Welcome.PeerID
	daveSample := dave.encAudio([]byte{1, 2, 3, 4})
	if _, ok := alice.decAudio(daveID, daveSample); !ok {
		t.Fatal("alice should decrypt dave's audio before dave leaves")
	}
	oldAliceKID := alice.crypt.Load().sender().KID

	// Hold Alice's resume while Dave leaves, so Alice only learns Dave left via ev.Resumed.
	gate := make(chan struct{})
	gateMu.Lock()
	holdResume = gate
	gateMu.Unlock()

	asig.Drop()
	dave.Close()
	waitMesh(t, "carol sees dave leave", 5*time.Second, func() bool {
		return !slices.Contains(carol.Members(), daveID)
	})
	close(gate)

	// Wait for Alice to process ev.Resumed, drop Dave's keys, and rotate her sender key.
	waitMesh(t, "alice rotates sender key and drops dave on resume", 10*time.Second, func() bool {
		return alice.crypt.Load().sender().KID != oldAliceKID
	})
	waitMesh(t, "dave's retired sender key expires", 2*time.Second, func() bool {
		_, ok := alice.decAudio(daveID, dave.encAudio([]byte{1, 2, 3, 4}))
		return !ok
	})

	alice.crypt.Load().mu.Lock()
	_, stillHasKX := alice.crypt.Load().peerKX[daveID]
	stillHasOwner := len(alice.crypt.Load().kids[daveID]) > 0
	alice.crypt.Load().mu.Unlock()
	if stillHasKX || stillHasOwner {
		t.Fatalf("dave's E2EE state kept after resume: peerKX=%v owner=%v", stillHasKX, stillHasOwner)
	}
	goneMu.Lock()
	sawGone := gonePeers[daveID]
	goneMu.Unlock()
	if !sawGone {
		t.Fatal("OnPeer(dave, gone) not fired for relayed member gone on resume")
	}
	// Dave never received Alice's rotated sender key, while Carol did.
	newSample := alice.encAudio([]byte{9, 8, 7})
	if _, ok := dave.decAudio(aliceID, newSample); ok {
		t.Fatal("departed dave decrypted frame sealed with alice's post-resume key")
	}
	waitMesh(t, "carol receives alice's rotated key", 5*time.Second, func() bool {
		_, ok := carol.decAudio(aliceID, alice.encAudio([]byte{9, 8, 7}))
		return ok
	})
}

// Resumed with a present member whose identity key changed drops its
// PeerConnection and exchange/sender keys, rotates our sender key without
// sealing to the old exchange key, and raises OnKeyChanged.
func TestResumedChangedIDKeyDropsPeerAndRekeys(t *testing.T) {
	origDelay, origGrace := keySwitchDelay, keyGrace
	keySwitchDelay = 40 * time.Millisecond
	keyGrace = 40 * time.Millisecond

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Log: quiet})
	upTS := httptest.NewServer(srv)
	defer upTS.Close()
	upWS := "ws" + strings.TrimPrefix(upTS.URL, "http") + "/ws"

	var swapIDKey atomic.Value // string: when non-empty, replaces bob's IDKey in Welcome

	proxyTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			defer cancel()
			for {
				typ, b, err := down.Read(ctx)
				if err != nil {
					return
				}
				if up.Write(ctx, typ, b) != nil {
					return
				}
			}
		}()
		for {
			typ, b, err := up.Read(ctx)
			if err != nil {
				return
			}
			if fakeKey, _ := swapIDKey.Load().(string); fakeKey != "" {
				var env proto.Envelope
				if json.Unmarshal(b, &env) == nil && env.T == proto.TWelcome {
					var wl proto.Welcome
					if json.Unmarshal(b, &wl) == nil {
						for i := range wl.Peers {
							if wl.Peers[i].Name == "bob" {
								wl.Peers[i].IDKey = fakeKey
							}
						}
						b, _ = json.Marshal(wl)
					}
				}
			}
			if down.Write(ctx, typ, b) != nil {
				return
			}
		}
	}))
	defer proxyTS.Close()
	proxyWS := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/ws"

	ctx := context.Background()
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}

	var kcMu sync.Mutex
	var keyChangedPeer, keyChangedName string

	ak := identity.Ephemeral()
	asig, err := sigclient.Create(ctx, proxyWS, proto.Create{Name: "alice", IDKey: ak.Public(), Client: cm, E2EE: true}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	alice, err := New(asig, Options{
		Identity: ak,
		Build:    proto.E2EEBuild,
		Log:      quiet,
		OnKeyChanged: func(id, name string) {
			kcMu.Lock()
			keyChangedPeer, keyChangedName = id, name
			kcMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		alice.Close()
		keySwitchDelay, keyGrace = origDelay, origGrace
	}()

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

	aliceID := asig.Welcome.PeerID
	bobSample := bob.encAudio([]byte{5, 6, 7, 8})
	if _, ok := alice.decAudio(bobID, bobSample); !ok {
		t.Fatal("alice should decrypt bob before resume")
	}
	oldAliceKID := alice.crypt.Load().sender().KID

	// Swap Bob's identity key on Alice's next resume Welcome.
	newBobKey := identity.Ephemeral().Public()
	swapIDKey.Store(newBobKey)
	asig.Drop()

	waitMesh(t, "alice rotates key and fires OnKeyChanged", 10*time.Second, func() bool {
		kcMu.Lock()
		got := keyChangedPeer
		kcMu.Unlock()
		return got == bobID && alice.crypt.Load().sender().KID != oldAliceKID
	})

	kcMu.Lock()
	gotID, gotName := keyChangedPeer, keyChangedName
	kcMu.Unlock()
	if gotID != bobID || gotName != "bob" {
		t.Fatalf("OnKeyChanged = (%q, %q), want (%q, \"bob\")", gotID, gotName, bobID)
	}
	if alice.IDKey(bobID) != newBobKey {
		t.Fatalf("IDKey(bob) = %q, want %q", alice.IDKey(bobID), newBobKey)
	}
	alice.mu.Lock()
	curRemote := alice.peers[bobID]
	alice.mu.Unlock()
	if curRemote != nil || !oldRemote.closing.Load() {
		t.Fatalf("bob's connection was not dropped: peers[bob]=%v closing=%v", curRemote, oldRemote.closing.Load())
	}
	alice.crypt.Load().mu.Lock()
	_, hasKX := alice.crypt.Load().peerKX[bobID]
	alice.crypt.Load().mu.Unlock()
	if hasKX {
		t.Fatal("bob's old verified exchange key remained in peerKX")
	}
	if _, ok := alice.decAudio(bobID, bob.encAudio([]byte{5, 6, 7, 9})); ok {
		t.Fatal("bob's old sender key was not retired immediately on key change")
	}
	if _, ok := bob.decAudio(aliceID, alice.encAudio([]byte{1, 1, 1})); ok {
		t.Fatal("bob received alice's rotated sender key despite unverified new identity key")
	}
}

// Frames sealed with member A's sender key are rejected when attributed to
// member B (both audio and video), replayed frames are rejected, and a relay's
// sender key is accepted on an origin's video tile only when we asked that
// relay to transcode that origin (never for unsolicited ResizeReply or audio).
func TestE2EEMisattributionAndReplay(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Log: quiet})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	ctx := context.Background()
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}

	ak := identity.Ephemeral()
	asig, err := sigclient.Create(ctx, ws, proto.Create{Name: "alice", IDKey: ak.Public(), Client: cm, E2EE: true}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	alice, err := New(asig, Options{Identity: ak, Build: proto.E2EEBuild, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	bk := identity.Ephemeral()
	bsig, err := sigclient.Join(ctx, ws, proto.Join{Room: asig.Welcome.Room, Name: "bob", IDKey: bk.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := New(bsig, Options{Identity: bk, Build: proto.E2EEBuild, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	bobID := bsig.Welcome.PeerID

	ck := identity.Ephemeral()
	csig, err := sigclient.Join(ctx, ws, proto.Join{Room: asig.Welcome.Room, Name: "carol", IDKey: ck.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	carol, err := New(csig, Options{Identity: ck, Build: proto.E2EEBuild, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer carol.Close()
	carolID := csig.Welcome.PeerID

	waitMesh(t, "alice holds bob and carol sender keys", 10*time.Second, func() bool {
		return alice.crypt.Load().ring.Has(bob.crypt.Load().sender().KID) && alice.crypt.Load().ring.Has(carol.crypt.Load().sender().KID)
	})

	// Audio misattribution & replay.
	bobAudio := bob.encAudio([]byte{1, 2, 3, 4})
	if _, ok := alice.decAudio(carolID, bobAudio); ok {
		t.Fatal("alice accepted bob's audio attributed to carol")
	}
	if _, ok := alice.decAudio(bobID, bobAudio); !ok {
		t.Fatal("alice rejected bob's audio attributed to bob")
	}
	if _, ok := alice.decAudio(bobID, bobAudio); ok {
		t.Fatal("alice accepted replayed bob audio")
	}

	// Video misattribution & replay.
	plainAU := []byte{0, 0, 0, 1, 0x41, 10, 20, 30, 40}
	bobVideo := bob.encVideo(plainAU)
	if _, ok := alice.decVideo(carolID, "", bobVideo); ok {
		t.Fatal("alice accepted bob's video attributed to carol")
	}
	if _, ok := alice.decVideo(bobID, "", bobVideo); !ok {
		t.Fatal("alice rejected bob's video attributed to bob")
	}
	if _, ok := alice.decVideo(bobID, "", bobVideo); ok {
		t.Fatal("alice accepted replayed bob video")
	}

	// Relay transcoding authorization: Carol volunteers as relay for Bob -> Alice.
	if err := carol.Volunteer(true); err != nil {
		t.Fatal(err)
	}
	waitMesh(t, "alice uses carol as provider for bob", 10*time.Second, func() bool {
		alice.mu.Lock()
		p := alice.providerLocked(bobID)
		alice.mu.Unlock()
		return p == carolID
	})
	// Simulate provider report that Carol relays Bob's 1080p stream to Alice.
	alice.gotSending(carolID, sendingMsg{Origin: bobID, Height: 1080, Top: 1080})
	if alice.relayTranscodes(bobID, carolID) {
		t.Fatal("carol authorized to transcode bob before alice requested a resize")
	}
	// Unsolicited ResizeReply from Carol must not authorize Carol to sign Bob's video.
	alice.gotResizeReply(carolID, resizeReplyMsg{Origin: bobID, OK: true, Height: 720})
	if alice.relayTranscodes(bobID, carolID) {
		t.Fatal("unsolicited ResizeReply authorized carol to transcode bob")
	}
	carolVideo := carol.encVideo(plainAU)
	if _, ok := alice.decVideo(bobID, "", carolVideo); ok {
		t.Fatal("alice accepted carol's video on bob's tile without transcode authorization")
	}

	// Once Alice requests a resize for Bob from Carol, Carol is authorized to
	// seal transcoded video frames for Bob (never audio).
	if !alice.DecodeLag(bobID) {
		t.Fatal("DecodeLag did not request a resize")
	}
	if !alice.relayTranscodes(bobID, carolID) {
		t.Fatal("carol not authorized to transcode bob after alice requested a resize")
	}
	if _, ok := alice.decVideo(bobID, carolID, carolVideo); !ok {
		t.Fatal("alice rejected carol's transcoded video for bob after resize request")
	}
	if _, ok := alice.decAudio(bobID, carol.encAudio([]byte{7, 8, 9})); ok {
		t.Fatal("alice accepted carol's audio on bob's stream during video transcode")
	}
	// When Carol grants then later drops the idle transcode, authorization ends.
	alice.gotResizeReply(carolID, resizeReplyMsg{Origin: bobID, OK: true, Height: 720})
	if !alice.relayTranscodes(bobID, carolID) {
		t.Fatal("carol lost transcode authorization on OK ResizeReply")
	}
	alice.gotResizeReply(carolID, resizeReplyMsg{Origin: bobID, OK: false})
	if alice.relayTranscodes(bobID, carolID) {
		t.Fatal("carol kept transcode authorization after dropping rendition")
	}

	// A view cap asks carol for a rendition of bob; lifting it asks for the
	// original again, so carol's re-encoded copies are no longer bob's.
	alice.SetViewMaxHeight(720)
	alice.gotResizeReply(carolID, resizeReplyMsg{Origin: bobID, OK: true, Height: 720})
	if !alice.relayTranscodes(bobID, carolID) {
		t.Fatal("carol not authorized to transcode bob for a view cap")
	}
	alice.SetViewMaxHeight(0)
	if alice.relayTranscodes(bobID, carolID) {
		t.Fatal("carol kept transcode authorization after the view cap was lifted")
	}
}
