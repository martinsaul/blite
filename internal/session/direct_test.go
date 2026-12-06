package session

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"blite/internal/media"
	"blite/internal/proto"
	"blite/internal/server"
)

// slowBody passes at most rate bytes/s of r: an uplink that slow.
type slowBody struct {
	io.ReadCloser
	rate  float64
	start time.Time
	got   int64
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.start.IsZero() {
		b.start = time.Now()
	}
	for {
		if n := min(int64(b.rate*time.Since(b.start).Seconds())-b.got, int64(len(p)), 16<<10); n > 0 {
			k, err := b.ReadCloser.Read(p[:n])
			b.got += int64(k)
			return k, err
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// relayHarness serves srv with speed test uploads slowed to upKbps.
func relayHarness(t *testing.T, upKbps int) (*server.Server, func(string) Config) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Log: quiet})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proto.SpeedTestPath {
			r.Body = &slowBody{ReadCloser: r.Body, rate: float64(upKbps) * 1000 / 8}
		}
		srv.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.MultiRelayBuild}
	return srv, func(n string) Config {
		return Config{Server: ws, Name: n, View: media.ViewCount, Client: cm, Log: quiet, SpeedTest: true}
	}
}

// Volunteering runs a speed test: the server measures our upload, the
// planner gets it, and we see it.
func TestVolunteerSpeedTest(t *testing.T) {
	const up = 30_000
	srv, cfg := relayHarness(t, up)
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
	if err := a.Volunteer(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "speed test result", 30*time.Second, func() bool { return a.State().UploadTestKbps > 0 })
	got := a.State().UploadTestKbps
	if got < up*85/100 || got > up*115/100 {
		t.Fatalf("measured %d kbit/s through a %d kbit/s uplink", got, up)
	}
	if rec := srv.Rooms().Speed(a.sig.Welcome.Room, a.sig.Welcome.PeerID); rec != got {
		t.Fatalf("server recorded %d, we show %d", rec, got)
	}
	if b.State().UploadTestKbps != 0 {
		t.Fatal("a non-volunteer was tested")
	}
}

// A viewer whose only relay alters the video gets a direct link to the
// sharer (who has upload to spare) and watches it from there; the relay
// isn't chosen for that video again.
func TestRelayDistrustDirectFallback(t *testing.T) {
	srv, cfg := relayHarness(t, 10_000)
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
	b, c := join("bob"), join("carol")
	// Alice's upload, as a speed test would have found it.
	srv.Rooms().SetSpeed(a.sig.Welcome.Room, a.sig.Welcome.PeerID, 100_000)
	if err := b.Volunteer(true); err != nil {
		t.Fatal(err)
	}
	// Only through bob: the mesh link to alice is gone.
	waitFor(t, "carol sees alice only via bob, checked", 40*time.Second, func() bool {
		m := member(c, "alice")
		return m.Via == "bob" && m.ViaCheck == "ok" && m.Pair == "via bob"
	})

	// From now on what carol gets through bob doesn't match alice's prints.
	a.mu.Lock()
	src := a.src
	a.mu.Unlock()
	src.SetOnPrint(func(h uint64) { a.mesh.OwnPrint(^h) })
	direct := func() bool {
		m := member(c, "alice")
		return m.Via == "" && m.Pair != "" && !strings.HasPrefix(m.Pair, "via ")
	}
	waitFor(t, "carol on a direct link to alice", 40*time.Second, direct)
	if h := c.mesh.Home(c.mesh.Me()); h != b.mesh.Me() {
		t.Fatalf("carol homed on %q", h)
	}
	framesGrow(t, "carol sees alice directly", c, "alice")
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		if !direct() {
			t.Fatalf("alice's video back on the relay: %+v", member(c, "alice"))
		}
	}
	// Bob stops forwarding alice to carol: nothing else is shared.
	waitFor(t, "bob stops sending alice to carol", 15*time.Second, func() bool {
		return member(b, "carol").TxKbps < 100
	})
	if relayName(c) != "bob" {
		t.Fatalf("relay changed: %q", relayName(c))
	}
}
