package session

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"blite/internal/identity"
	"blite/internal/media"
	"blite/internal/proto"
	"blite/internal/server"
	"blite/internal/sigclient"
)

// Ownership end to end: the creator owns the room, hands it over, an owner
// whose connection drops keeps it when it resumes, and the owner bans
// someone, who is told why and can't rejoin.
func TestOwnerTransferHandoffBan(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cfg := func(n string) Config { return Config{Server: ws, Name: n, View: "none", Log: quiet} }
	ctx := context.Background()

	a, err := Create(ctx, cfg("alice"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Join(ctx, cfg("bob"), a.sig.Welcome.Room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	c, err := Join(ctx, cfg("carol"), a.sig.Welcome.Room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitFor(t, "everyone sees alice as owner", 10*time.Second, func() bool {
		return a.State().IsOwner && member(b, "alice").Owner && member(c, "alice").Owner &&
			member(a, "carol").State == "connected" && member(a, "bob").State == "connected"
	})
	if err := b.Kick(peerID(b, "carol"), false); err == nil {
		t.Fatal("bob kicked without owning the room")
	}

	if err := a.Transfer(peerID(a, "carol")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "carol owns", 5*time.Second, func() bool { return c.State().IsOwner && member(a, "carol").Owner })

	// Carol's signaling drops: the room is held for her, and she resumes
	// as its owner.
	c.sig.Drop()
	waitFor(t, "carol back, still owner", 15*time.Second, func() bool {
		st := c.State()
		return !st.Reconnecting && st.IsOwner && member(a, "carol").Owner
	})
	if err := c.Transfer(peerID(c, "alice")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "alice owns", 5*time.Second, func() bool { return a.State().IsOwner && member(c, "alice").Owner })

	// Alice bans bob.
	if err := a.Kick(peerID(a, "bob"), true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-b.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("bob's session didn't end")
	}
	if r := b.EndReason(); !strings.Contains(r, "alice removed you") || !strings.Contains(r, "banned") {
		t.Fatalf("bob told %q", r)
	}
	waitFor(t, "bob gone for carol", 5*time.Second, func() bool { return member(c, "bob").ID == "" })
	bobKey := b.cfg.Identity
	again := cfg("bob")
	again.Identity = bobKey
	if _, err := Join(ctx, again, a.sig.Welcome.Room, a.pw); !sigclient.IsServerError(err, proto.ErrBanned) {
		t.Fatalf("banned bob rejoined: %v", err)
	}
	_ = media.ViewCount
}

// Display names: a rename reaches the others; everyone sees the same tag
// for a member, derived from its identity key.
func TestRenameAndTag(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cfg := func(n string) Config { return Config{Server: ws, Name: n, View: "none", Log: quiet} }
	ctx := context.Background()
	a, err := Create(ctx, cfg("alice"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Join(ctx, cfg("bob"), a.sig.Welcome.Room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	waitFor(t, "connected", 10*time.Second, func() bool { return member(a, "bob").State == "connected" })
	if got, want := member(a, "bob").Tag, b.State().Tag; got == "" || got != want {
		t.Fatalf("alice sees bob's tag %q, bob's own %q", got, want)
	}
	if err := b.Rename("Robert#9999"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "alice sees the new name", 5*time.Second, func() bool { return member(a, "Robert9999").ID != "" })
	if b.State().Name != "Robert9999" {
		t.Fatalf("bob's own name %q", b.State().Name)
	}
}

// In-call update end to end: the owner leaves saying it updates;
// the room is held for it; the new build joins with the same identity from
// the Rejoin info, owns the room again and shares the same source.
func TestOwnerUpdateRejoin(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cfg := func(n string) Config { return Config{Server: ws, Name: n, View: media.ViewCount, Log: quiet} }
	ctx := context.Background()

	acfg := cfg("alice")
	acfg.Identity = identity.Ephemeral()
	a, err := Create(ctx, acfg, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Join(ctx, cfg("bob"), a.sig.Welcome.Room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := a.SetSource(media.SourceTest); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "bob sees alice's video, alice owns", 15*time.Second, func() bool {
		f, _ := frames(b, "alice")
		return f > 0 && member(b, "alice").Owner
	})

	r := a.Rejoin()
	if r.Room != a.sig.Welcome.Room || r.Password != a.pw || r.Source != media.SourceTest {
		t.Fatalf("rejoin info %+v", r)
	}
	a.CloseForUpdate()
	waitFor(t, "alice gone for bob", 5*time.Second, func() bool { return member(b, "alice").ID == "" })
	if b.State().IsOwner {
		t.Fatal("bob took the room while alice updated")
	}

	a2, err := Join(ctx, acfg, r.Room, r.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()
	if err := a2.SetSource(r.Source); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "alice back as owner, sharing again", 15*time.Second, func() bool {
		f, _ := frames(b, "alice")
		return a2.State().IsOwner && member(b, "alice").Owner && f > 0
	})
}

// A member that went unreachable on the non-offerer side must vanish from
// session.members and State() when kicked (peer-left), and must not be
// re-added by late peerEvent("unreachable") or gotSending callbacks.
func TestKickUnreachableMemberRemovesFromSession(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cfg := func(n string) Config { return Config{Server: ws, Name: n, View: "none", Log: quiet} }
	ctx := context.Background()

	owner, err := Create(ctx, cfg("Tin"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()

	guestOld, err := Join(ctx, cfg("Alex"), owner.sig.Welcome.Room, owner.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer guestOld.Close()
	oldID := guestOld.sig.Welcome.PeerID

	waitFor(t, "owner sees Alex connected", 10*time.Second, func() bool {
		return member(owner, "Alex").State == "connected"
	})

	// Put Alex's old seat into "unreachable" on the owner side.
	owner.peerEvent(oldID, "Alex", "unreachable")
	if st := member(owner, "Alex").State; st != "unreachable" {
		t.Fatalf("old Alex state = %q, want unreachable", st)
	}

	// Alex joins again with a new peer ID while the old seat is still listed.
	guestNew, err := Join(ctx, cfg("Alex"), owner.sig.Welcome.Room, owner.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer guestNew.Close()
	newID := guestNew.sig.Welcome.PeerID

	waitFor(t, "owner sees both old and new Alex seats", 10*time.Second, func() bool {
		var hasOld, hasNew bool
		for _, m := range owner.State().Members {
			if m.ID == oldID && m.State == "unreachable" {
				hasOld = true
			}
			if m.ID == newID && m.State == "connected" {
				hasNew = true
			}
		}
		return hasOld && hasNew
	})

	// Owner kicks the old unreachable seat.
	if err := owner.Kick(oldID, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "old unreachable seat vanishes from owner state", 5*time.Second, func() bool {
		for _, m := range owner.State().Members {
			if m.ID == oldID {
				return false
			}
		}
		return true
	})

	// Late unreachable/connected/sending callbacks for the departed seat must
	// not re-add it to session.members.
	owner.peerEvent(oldID, "Alex", "unreachable")
	owner.peerEvent(oldID, "Alex", "connected")
	owner.gotSending(oldID, 720, 720, false)

	for _, m := range owner.State().Members {
		if m.ID == oldID {
			t.Fatalf("departed member %s reappeared in State().Members: %+v", oldID, m)
		}
	}
}

// End-to-end: session.Create (plain and hosted fixed) and session.Join carry
// identity proofs accepted by the server; an unproven imposter claiming a
// listed owner's key cannot hijack hosted room ownership, while the real owner
// joining via session.Join takes ownership.
func TestSessionIDProofHostedRoom(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{HostKey: "host-secret", Log: quiet})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	ctx := context.Background()

	ownerKey := identity.Ephemeral()
	relayKey := identity.Ephemeral()

	relay, err := Create(ctx, Config{
		Server: ws, Name: "relay", View: "none", Log: quiet,
		Identity: relayKey, HostRoom: "7K3QX9MD", HostKey: "host-secret",
		HostOwners: []string{ownerKey.Public()},
	}, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	if !srv.Rooms().PeerProven(relay.sig.Welcome.Room, relay.sig.Welcome.PeerID) {
		t.Fatal("hosted relay Create was not proven")
	}
	if !relay.State().IsOwner {
		t.Fatal("relay should own empty hosted room")
	}

	// An unproven imposter joins via raw sigclient without Identity, claiming ownerKey.
	imp, err := sigclient.Join(ctx, ws, proto.Join{
		Room: "7K3QX9MD", Password: "correct horse", Name: "imposter", IDKey: ownerKey.Public(),
	}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer imp.Leave()
	if srv.Rooms().PeerProven("7K3QX9MD", imp.Welcome.PeerID) {
		t.Fatal("imposter marked proven")
	}
	if imp.Welcome.Owner != relay.sig.Welcome.PeerID {
		t.Fatalf("imposter took hosted ownership: owner=%q, want relay %q", imp.Welcome.Owner, relay.sig.Welcome.PeerID)
	}

	// The real owner joins via session.Join with ownerKey -> proven, takes ownership.
	realOwner, err := Join(ctx, Config{
		Server: ws, Name: "alice", View: "none", Log: quiet, Identity: ownerKey,
	}, "7K3QX9MD", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	defer realOwner.Close()
	if !srv.Rooms().PeerProven("7K3QX9MD", realOwner.sig.Welcome.PeerID) {
		t.Fatal("session.Join with Identity was not proven")
	}
	waitFor(t, "real owner takes hosted room ownership", 5*time.Second, func() bool {
		return realOwner.State().IsOwner && !relay.State().IsOwner
	})
}

// The owner's name in "removed you" comes from the server: no control or
// text direction characters, and no longer than any display name.
func TestKickedReasonCleansName(t *testing.T) {
	if r := kickedReason("Eve\u202e\n", false); r != "Eve removed you from the room." {
		t.Fatalf("kicked: %q", r)
	}
	if r := kickedReason("\u2067Eve\u2069", true); r != "Eve removed you from the room and banned you from rejoining." {
		t.Fatalf("banned: %q", r)
	}
	if r := kickedReason(strings.Repeat("x", 5000), false); len(r) > 64+len(" removed you from the room.") {
		t.Fatalf("long name kept: %d bytes", len(r))
	}
}

// Events about someone the mesh doesn't list as a member never add them to
// the people list.
func TestNoGhostMembers(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	a, err := Create(context.Background(), Config{Server: ws, Name: "alice", View: "none", Log: quiet}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for _, st := range []string{"untrusted", "unreachable", "connected", "reconnecting"} {
		a.peerEvent("ghost", "Ghost", st)
	}
	a.keyChangedEvent("ghost", "Ghost")
	for _, m := range a.State().Members {
		if m.ID == "ghost" {
			t.Fatalf("ghost member added: %+v", m)
		}
	}
}
