package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"

	"blite/internal/identity"
	"blite/internal/media"
	"blite/internal/proto"
	"blite/internal/server"
	"blite/internal/session"
)

// downgradingProxy passes signaling through to upWS, turning welcomes
// plain while downgrade is set.
func downgradingProxy(t *testing.T, upWS string, downgrade *atomic.Bool) string {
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
			var wl proto.Welcome
			if downgrade.Load() && json.Unmarshal(b, &wl) == nil && wl.T == proto.TWelcome {
				wl.E2EE = false
				b, _ = json.Marshal(wl)
			}
			if down.Write(ctx, typ, b) != nil {
				return
			}
		}
	}))
	t.Cleanup(ts.Close)
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
}

// Once we saw a room encrypted (here: its owner upgraded it while we were
// in it), every later way back in expects encryption: the Discord channel
// paths and a typed code refuse a plain welcome. Someone who never saw the
// room takes what the first welcome says.
func TestDowngradeRefusedAfterUpgrade(t *testing.T) {
	tempServers(t)
	tempRecent(t)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Log: quiet})
	srv.SetChannelCheck(func(_, _ string) bool { return true }) // the bot sees everyone in it
	upTS := httptest.NewServer(srv)
	defer upTS.Close()
	upWS := "ws" + strings.TrimPrefix(upTS.URL, "http") + "/ws"
	var downgrade atomic.Bool
	proxyWS := downgradingProxy(t, upWS, &downgrade)

	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}
	mk := func(serverURL, name string) *App {
		a := New(session.Config{Server: serverURL, Name: name, View: media.ViewCount, Client: cm, Identity: identity.Ephemeral(), Log: quiet}, media.SourceTest)
		a.ConfirmServer = func(string) bool { return true }
		t.Cleanup(a.Shutdown)
		return a
	}
	ctx := context.Background()
	const channel = "777222"

	carol := mk(proxyWS, "carol") // made first: apps share the recents file
	alice := mk(upWS, "alice")
	alice.setDiscord(func(d *Discord) { d.Status, d.ChannelID = "ready", channel })
	if err := alice.EnterChannel(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	code := strings.ReplaceAll(alice.State().(UIState).Session.Room, "-", "")
	bob := mk(proxyWS, "bob")
	bob.setDiscord(func(d *Discord) { d.Status, d.ChannelID, d.Room = "ready", channel, code })
	if err := bob.JoinChannel(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if bob.State().(UIState).Session.Encrypted {
		t.Fatal("plain channel room joined as encrypted")
	}
	if err := alice.Encrypt(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "bob's session encrypted", func() bool {
		st := bob.State().(UIState).Session
		return st != nil && st.Encrypted
	})
	bob.Leave()
	waitFor(t, "bob remembers the room as encrypted", func() bool { return bob.seenEncrypted(proxyWS, code) })

	downgrade.Store(true)
	for _, tc := range []struct {
		name string
		join func() error
	}{
		{"JoinChannel", func() error { return bob.JoinChannel(ctx, "") }},
		{"EnterChannel", func() error { return bob.EnterChannel(ctx, "", false) }},
		{"GoLiveInChannel", func() error { return bob.GoLiveInChannel(ctx, "", false) }},
		{"typed code", func() error { return bob.JoinLink(ctx, code) }},
	} {
		if err := tc.join(); !errors.Is(err, session.ErrE2EEDowngrade) {
			t.Fatalf("%s into a downgraded room: %v, want ErrE2EEDowngrade", tc.name, err)
		}
		if bob.State().(UIState).Session != nil {
			t.Fatalf("%s: in a session after a downgrade", tc.name)
		}
	}

	// Carol never saw the room: the first welcome decides.
	carol.setDiscord(func(d *Discord) { d.Status, d.ChannelID, d.Room = "ready", channel, code })
	if err := carol.JoinChannel(ctx, ""); err != nil {
		t.Fatalf("first-time join: %v", err)
	}
	carol.Leave()

	downgrade.Store(false)
	if err := bob.JoinChannel(ctx, ""); err != nil {
		t.Fatalf("join without the downgrade: %v", err)
	}
	if !bob.State().(UIState).Session.Encrypted {
		t.Fatal("rejoined unencrypted")
	}
}
