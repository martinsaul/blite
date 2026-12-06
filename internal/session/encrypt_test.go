package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"blite/internal/identity"
	"blite/internal/media"
	"blite/internal/proto"
	"blite/internal/server"
)

// An unencrypted session of three, one relaying, is upgraded by its
// owner: only the owner may, an old build blocks it by name, and once it
// is on media keeps flowing, encrypted, through the relay and directly.
func TestEncryptUpgrade(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cfg := func(n string, build int) Config {
		return Config{Server: ws, Name: n, View: media.ViewCount, Client: &proto.ClientMeta{AppVersion: "0.1.0", Build: build}, Log: quiet}
	}
	ctx := context.Background()

	a, err := Create(ctx, cfg("alice", proto.E2EEBuild), "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	room := a.sig.Welcome.Room
	b, err := Join(ctx, cfg("bob", proto.E2EEBuild), room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	c, err := Join(ctx, cfg("carol", proto.E2EEBuild), room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if a.State().Encrypted || a.Rejoin().Encrypted {
		t.Fatal("plain room reported encrypted")
	}
	a.SetSource(media.SourceTest)
	b.SetSource(media.SourceTest)
	if err := c.Volunteer(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "alice and bob meet through carol", 20*time.Second, func() bool {
		return strings.HasPrefix(member(b, "alice").Pair, "via ") && strings.HasPrefix(member(a, "bob").Pair, "via ")
	})
	framesGrow(t, "plain: bob decodes alice via carol", b, "alice")

	if err := b.Encrypt(); !errors.Is(err, errEncryptNotOwner) {
		t.Fatalf("bob encrypted: %v", err)
	}
	old, err := Join(ctx, cfg("old", proto.E2EEBuild-1), room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "alice sees old", 10*time.Second, func() bool { return member(a, "old").ID != "" })
	var blocked *EncryptBlocked
	if err := a.Encrypt(); !errors.As(err, &blocked) || !slices.Equal(blocked.Names, []string{"old"}) {
		t.Fatalf("encrypt with an old build in the room: %v", err)
	}
	if a.State().Encrypted || b.State().Encrypted {
		t.Fatal("a refused encrypt changed the session")
	}
	old.Close()
	waitFor(t, "old gone", 10*time.Second, func() bool { return member(a, "old").ID == "" })

	if err := a.Encrypt(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Session{a, b, c} {
		waitFor(t, "everyone encrypted", 10*time.Second, func() bool { return s.State().Encrypted && s.Rejoin().Encrypted })
	}
	waitFor(t, "everyone encrypts what they send", 10*time.Second, func() bool {
		return a.mesh.Sealing() && b.mesh.Sealing() && c.mesh.Sealing()
	})
	framesGrow(t, "encrypted: bob decodes alice via carol", b, "alice")
	framesGrow(t, "encrypted: alice decodes bob via carol", a, "bob")
	framesGrow(t, "encrypted: carol decodes alice", c, "alice")
	if err := a.Encrypt(); err != nil {
		t.Fatalf("encrypting again: %v", err)
	}

	// Without alice's keys bob decodes nothing more from her: the media
	// really is encrypted, and her plain frames no longer play.
	b.mesh.ForgetKeysOf(a.sig.Welcome.PeerID)
	time.Sleep(time.Second)
	before := member(b, "alice").Frames
	time.Sleep(3 * time.Second)
	if got := member(b, "alice").Frames; got > before+2 {
		t.Fatalf("bob decoded %d frames from alice without her key", got-before)
	}
	framesGrow(t, "alice still decodes bob", a, "bob")
}

// The first welcome decides; after that, a resume welcome may turn
// encryption on (an upgrade we missed) but never off: a session that saw
// it on leaves with ErrE2EEDowngrade.
func TestEncryptResumeDowngradeRefused(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, resume bool
		ends          bool
	}{
		{"plain stays plain", false, false, false},
		{"missed upgrade", false, true, false},
		{"encrypted stays encrypted", true, true, false},
		{"downgrade", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
			peerKey := identity.Ephemeral()
			var conns, leaves atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer ws.CloseNow()
				_, first, err := ws.Read(r.Context())
				if err != nil {
					return
				}
				var env proto.Envelope
				json.Unmarshal(first, &env)
				e2ee := tc.first
				if env.T == proto.TResume {
					e2ee = tc.resume
				}
				b, _ := json.Marshal(proto.Welcome{T: proto.TWelcome, Room: "7K3QX9MD", PeerID: "alice", Resume: "tok", E2EE: e2ee,
					Peers: []proto.Peer{{PeerID: "host", Name: "host", IDKey: peerKey.Public(), Build: proto.E2EEBuild}}})
				ws.Write(r.Context(), websocket.MessageText, b)
				if conns.Add(1) == 1 {
					time.Sleep(200 * time.Millisecond)
					return // drop the first connection: the client resumes
				}
				for {
					_, msg, err := ws.Read(r.Context())
					if err != nil {
						return
					}
					if json.Unmarshal(msg, &env) == nil && env.T == proto.TLeave {
						leaves.Add(1)
					}
				}
			}))
			defer ts.Close()
			ws := "ws" + strings.TrimPrefix(ts.URL, "http")
			cfg := Config{Server: ws, Name: "alice", View: media.ViewCount, Client: &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}, Log: quiet}
			s, err := Join(context.Background(), cfg, "7K3QX9MD", "pw1234")
			if err != nil {
				t.Fatalf("first welcome refused: %v", err)
			}
			defer s.Close()
			if s.State().Encrypted != tc.first {
				t.Fatalf("encrypted %v after a welcome saying %v", s.State().Encrypted, tc.first)
			}
			waitFor(t, "resumed", 10*time.Second, func() bool { return conns.Load() >= 2 })
			if tc.ends {
				waitFor(t, "session ends", 10*time.Second, func() bool {
					select {
					case <-s.Done():
						return true
					default:
						return false
					}
				})
				if s.EndReason() != ErrE2EEDowngrade.Error() || !s.Rejoin().Encrypted || s.SlotLost() || s.ResumeLost() {
					t.Fatalf("after a downgrade: reason %q, rejoin encrypted %v", s.EndReason(), s.Rejoin().Encrypted)
				}
				waitFor(t, "left", 5*time.Second, func() bool { return leaves.Load() > 0 })
				return
			}
			want := tc.first || tc.resume
			waitFor(t, "encryption follows the resume", 5*time.Second, func() bool { return s.State().Encrypted == want })
			time.Sleep(300 * time.Millisecond)
			select {
			case <-s.Done():
				t.Fatalf("session ended: %q", s.EndReason())
			default:
			}
		})
	}
}
