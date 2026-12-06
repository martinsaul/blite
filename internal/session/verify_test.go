package session

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"blite/internal/media"
	"blite/internal/proto"
	"blite/internal/server"
)

// A viewer checks what comes through its relay against the source's
// fingerprints: an honest relay checks out; when the video stops matching
// (here the source's prints are made to differ, which looks the same to
// the viewer as a relay substituting frames) the viewer notices within
// seconds, warns, and gets homed on another relay.
func TestRelayVerify(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.MultiRelayBuild}
	cfg := func(n string) Config {
		return Config{Server: ws, Name: n, View: media.ViewCount, Client: cm, Log: quiet}
	}
	ctx := context.Background()
	a, err := Create(ctx, cfg("alice"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.SetSource(media.SourceTest)
	join := func(n string) *Session {
		s, err := Join(ctx, cfg(n), a.sig.Welcome.Room, a.pw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	b, c, d := join("bob"), join("carol"), join("dave")
	framesGrow(t, "mesh: bob sees alice", b, "alice")
	if m := member(b, "alice"); m.Via != "" || m.ViaCheck != "" {
		t.Fatalf("direct stream shown via a relay: %+v", m)
	}

	if err := c.Volunteer(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "carol relays", 5*time.Second, func() bool { return relayName(b) == "carol" })
	if err := d.Volunteer(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "bob sees alice via carol, checked", 30*time.Second, func() bool {
		m := member(b, "alice")
		return m.Via == "carol" && m.ViaCheck == "ok"
	})
	waitFor(t, "carol marked as relay", 10*time.Second, func() bool {
		m := member(b, "carol")
		return m.Relay && m.RelayFor >= 1
	})
	// Honest forwarding keeps checking out.
	for end := time.Now().Add(12 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if m := member(b, "alice"); m.ViaCheck == "altering" {
			t.Fatal("honest relay judged altering")
		}
	}

	// From now on what bob gets through carol doesn't match alice's prints.
	a.mu.Lock()
	src := a.src
	a.mu.Unlock()
	src.SetOnPrint(func(h uint64) { a.mesh.OwnPrint(^h) })
	start := time.Now()
	waitFor(t, "bob catches it", 30*time.Second, func() bool {
		m := member(b, "alice")
		return m.ViaCheck == "altering" || m.Via == "dave"
	})
	t.Logf("caught after %v", time.Since(start).Round(time.Second))
	waitFor(t, "bob homed on dave", 20*time.Second, func() bool { return member(b, "alice").Via == "dave" })
	framesGrow(t, "bob sees alice via dave", b, "alice")
}
