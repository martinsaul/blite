package rtc

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"blite/internal/identity"
	"blite/internal/proto"
	"blite/internal/server"
	"blite/internal/sigclient"
)

// TestUnreachableNonOffererLeftDoesNotReturn reproduces the owner/non-offerer
// bug: a peer goes unreachable (m.peers[id] deleted with offerer=false), then
// peer-left arrives (via Kick). OnPeer("gone") must fire, and neither
// reconcile() nor any later tick may recreate the peer or re-emit unreachable.
func TestUnreachableNonOffererLeftDoesNotReturn(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	ctx := context.Background()
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}

	var evMu sync.Mutex
	var events []string
	record := func(id, _, state string) {
		evMu.Lock()
		events = append(events, id+":"+state)
		evMu.Unlock()
	}

	okKey := identity.Ephemeral()
	osig, err := sigclient.Create(ctx, ws, proto.Create{Name: "owner", IDKey: okKey.Public(), Client: cm, E2EE: true}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	owner, err := New(osig, Options{Identity: okKey, Build: proto.E2EEBuild, Log: quiet, OnPeer: record})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()

	gk := identity.Ephemeral()
	gsig, err := sigclient.Join(ctx, ws, proto.Join{Room: osig.Welcome.Room, Name: "guest", IDKey: gk.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	guest, err := New(gsig, Options{Identity: gk, Build: proto.E2EEBuild, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	guestID := gsig.Welcome.PeerID

	waitMesh(t, "owner and guest connected", 15*time.Second, func() bool {
		owner.mu.Lock()
		r := owner.peers[guestID]
		owner.mu.Unlock()
		return r != nil && r.connected.Load()
	})

	owner.mu.Lock()
	r := owner.peers[guestID]
	offerer := r.offerer
	owner.mu.Unlock()
	if offerer {
		t.Fatal("expected room creator (owner) to be the non-offerer")
	}

	// Simulate ICE failure reaching unreachable() on the non-offerer side.
	owner.unreachable(r, false)

	owner.mu.Lock()
	_, inPeers := owner.peers[guestID]
	redials := owner.redials[guestID]
	owner.mu.Unlock()
	if inPeers {
		t.Fatal("unreachable peer still in m.peers")
	}
	if redials == 0 {
		t.Fatal("expected redials > 0 after unreachable")
	}

	// reconcile() must not immediately re-offer to an unreachable peer.
	owner.reconcile()
	owner.mu.Lock()
	_, reoffered := owner.peers[guestID]
	owner.mu.Unlock()
	if reoffered {
		t.Fatal("reconcile() re-offered to an unreachable peer")
	}

	// Owner kicks the unreachable guest; peer-left must fire OnPeer("gone").
	if err := owner.Kick(guestID, false); err != nil {
		t.Fatal(err)
	}
	waitMesh(t, "owner processes peer-left for unreachable guest", 5*time.Second, func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return slices.Contains(events, guestID+":gone")
	})

	// Run reconcile and wait briefly to ensure nothing brings the peer back.
	owner.reconcile()
	time.Sleep(100 * time.Millisecond)

	if owner.HasMember(guestID) {
		t.Fatal("departed guest still in owner.members")
	}
	owner.mu.Lock()
	_, stillPeer := owner.peers[guestID]
	stillRedials := owner.redials[guestID]
	owner.mu.Unlock()
	if stillPeer || stillRedials != 0 {
		t.Fatalf("stale state after left: inPeers=%v redials=%d", stillPeer, stillRedials)
	}

	evMu.Lock()
	defer evMu.Unlock()
	goneIdx := -1
	for i, ev := range events {
		if ev == guestID+":gone" {
			goneIdx = i
		}
	}
	if goneIdx < 0 {
		t.Fatalf("missing gone event: %v", events)
	}
	for _, ev := range events[goneIdx+1:] {
		if strings.HasPrefix(ev, guestID+":") {
			t.Fatalf("unexpected event for departed peer after gone: %v", events)
		}
	}
}

// TestUnreachableOffererPendingRedialCancelledOnLeft ensures a pending redial
// goroutine from unreachable(offerer=true) does not resurrect a peer that left
// before the redial timer fired.
func TestUnreachableOffererPendingRedialCancelledOnLeft(t *testing.T) {
	origRedial := redialFirst
	redialFirst = 60 * time.Millisecond
	t.Cleanup(func() { redialFirst = origRedial })

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	ctx := context.Background()
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}

	okKey := identity.Ephemeral()
	osig, err := sigclient.Create(ctx, ws, proto.Create{Name: "owner", IDKey: okKey.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	owner, err := New(osig, Options{Identity: okKey, Build: proto.E2EEBuild, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ownerID := osig.Welcome.PeerID

	var evMu sync.Mutex
	var events []string
	gk := identity.Ephemeral()
	gsig, err := sigclient.Join(ctx, ws, proto.Join{Room: osig.Welcome.Room, Name: "guest", IDKey: gk.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	guest, err := New(gsig, Options{
		Identity: gk,
		Build:    proto.E2EEBuild,
		Log:      quiet,
		OnPeer: func(id, _, state string) {
			evMu.Lock()
			events = append(events, id+":"+state)
			evMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()

	waitMesh(t, "guest connected to owner", 15*time.Second, func() bool {
		guest.mu.Lock()
		r := guest.peers[ownerID]
		guest.mu.Unlock()
		return r != nil && r.connected.Load()
	})

	guest.mu.Lock()
	r := guest.peers[ownerID]
	guest.mu.Unlock()

	// Schedule a redial in 60 ms, then have owner leave before it fires.
	guest.unreachable(r, true)
	owner.Close()

	waitMesh(t, "guest sees owner gone", 5*time.Second, func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return slices.Contains(events, ownerID+":gone")
	})

	// Wait past the redial timer and verify the peer stays gone.
	time.Sleep(150 * time.Millisecond)

	// Also verify stale unreachable() and newPeer() on a departed peer are no-ops.
	guest.unreachable(r, true)
	if _, err := guest.newPeer(ownerID); err == nil {
		t.Fatal("newPeer succeeded for a departed member")
	}

	guest.mu.Lock()
	_, inPeers := guest.peers[ownerID]
	guest.mu.Unlock()
	if inPeers || guest.HasMember(ownerID) {
		t.Fatalf("departed owner resurrected: inPeers=%v member=%v", inPeers, guest.HasMember(ownerID))
	}

	evMu.Lock()
	defer evMu.Unlock()
	goneIdx := -1
	for i, ev := range events {
		if ev == ownerID+":gone" {
			goneIdx = i
		}
	}
	if goneIdx < 0 {
		t.Fatalf("missing gone event: %v", events)
	}
	for _, ev := range events[goneIdx+1:] {
		if strings.HasPrefix(ev, ownerID+":") {
			t.Fatalf("unexpected event for departed peer after gone: %v", events)
		}
	}
}
