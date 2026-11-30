package session

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"blite/internal/media"
	"blite/internal/server"
	"blite/internal/sigclient"
)

func frames(s *Session, name string) (int, string) {
	for _, m := range s.State().Members {
		if m.Name == name {
			return m.Frames, m.State
		}
	}
	return 0, ""
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A dropped signaling socket must not end the call: media keeps flowing, the
// slot is resumed, and signaling works again afterwards (a new peer can join
// and connect to the resumed one).
func TestSignalingDropResumes(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cfg := func(n string) Config { return Config{Server: ws, Name: n, View: media.ViewCount, Log: quiet} }
	ctx := context.Background()

	a, err := Create(ctx, cfg("alice"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.SetSource(media.SourceTest)
	b, err := Join(ctx, cfg("bob"), a.sig.Welcome.Room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.SetSource(media.SourceTest)
	waitFor(t, "first frames", 15*time.Second, func() bool { f, _ := frames(b, "alice"); return f > 20 })

	before, _ := frames(b, "alice")
	a.sig.Drop() // network blip on alice's signaling only
	time.Sleep(2 * time.Second)
	after, st := frames(b, "alice")
	if after <= before || st != "connected" {
		t.Fatalf("media stalled during signaling outage: %d -> %d (%s)", before, after, st)
	}
	select {
	case <-a.Done():
		t.Fatal("alice's session ended on a signaling drop")
	default:
	}

	c, err := Join(ctx, cfg("carol"), a.sig.Welcome.Room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitFor(t, "carol connects to resumed alice", 15*time.Second, func() bool { _, st := frames(c, "alice"); return st == "connected" })
}

// A resume the server refuses (it no longer has our slot: it restarted
// without it, or swept it while we were on another server) ends the
// session as SlotLost, with what a fresh join needs in Rejoin.
func TestSlotLost(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Log: quiet})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cfg := func(n string) Config { return Config{Server: ws, Name: n, View: media.ViewCount, Log: quiet} }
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

	// A plain drop resumes: not lost.
	a.sig.Drop()
	time.Sleep(time.Second)
	select {
	case <-a.Done():
		t.Fatal("alice's session ended on a signaling drop")
	default:
	}

	srv.Rooms().Leave(b.sig.Welcome.Room, b.sig.Welcome.PeerID) // the server forgets bob
	b.sig.Drop()
	select {
	case <-b.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("bob's session survived a refused resume")
	}
	if !b.SlotLost() || b.EndReason() == "" {
		t.Fatalf("bob: SlotLost %v, reason %q", b.SlotLost(), b.EndReason())
	}
	if rj := b.Rejoin(); rj.Room != a.sig.Welcome.Room || rj.Password != a.pw || rj.Server != ws {
		t.Fatalf("rejoin data: %+v", rj)
	}
	if a.SlotLost() {
		t.Fatal("alice lost her slot")
	}
	a.Close()
	<-a.Done()
	if a.SlotLost() {
		t.Fatal("leaving counted as a lost slot")
	}
}

// When signaling drops and resume fails for a non-server reason (network down
// past ResumeWindow), the session ends with ResumeLost() and exposes Replaces
// in Rejoin() (memory only, not JSON). Joining again with Replaces removes the
// stale still-online seat on the server so the room never shows a duplicate.
func TestNetworkResumeFailureKeepsLostSeat(t *testing.T) {
	oldWin := sigclient.ResumeWindow
	sigclient.ResumeWindow = 300 * time.Millisecond
	t.Cleanup(func() { sigclient.ResumeWindow = oldWin })

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Log: quiet})
	upTS := httptest.NewServer(srv)
	defer upTS.Close()
	upWS := "ws" + strings.TrimPrefix(upTS.URL, "http") + "/ws"

	var block atomic.Bool
	var mu sync.Mutex
	var downSocks []net.Conn
	var holdUp []func()
	proxyTS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if block.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		down, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer down.CloseNow()
		up, _, err := websocket.Dial(r.Context(), upWS, nil)
		if err != nil {
			return
		}
		releaseUp := make(chan struct{})
		var relOnce sync.Once
		rel := func() { relOnce.Do(func() { close(releaseUp) }) }
		mu.Lock()
		holdUp = append(holdUp, rel)
		mu.Unlock()
		defer func() {
			<-releaseUp
			up.CloseNow()
		}()
		go func() {
			for {
				typ, b, err := down.Read(context.Background())
				if err != nil {
					return
				}
				if up.Write(context.Background(), typ, b) != nil {
					return
				}
			}
		}()
		for {
			typ, b, err := up.Read(context.Background())
			if err != nil {
				return
			}
			if down.Write(context.Background(), typ, b) != nil {
				return
			}
		}
	}))
	proxyTS.Config.ConnState = func(c net.Conn, st http.ConnState) {
		if st == http.StateHijacked {
			mu.Lock()
			downSocks = append(downSocks, c)
			mu.Unlock()
		}
	}
	proxyTS.Start()
	defer func() {
		mu.Lock()
		for _, fn := range holdUp {
			fn()
		}
		mu.Unlock()
		proxyTS.Close()
	}()
	proxyWS := "ws" + strings.TrimPrefix(proxyTS.URL, "http") + "/ws"

	ctx := context.Background()
	a, err := Create(ctx, Config{Server: upWS, Name: "alice", View: media.ViewCount, Log: quiet}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Join(ctx, Config{Server: proxyWS, Name: "bob", View: media.ViewCount, Log: quiet}, a.sig.Welcome.Room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	oldID, oldTok := b.sig.Welcome.PeerID, b.sig.Welcome.Resume

	// Block new connections and drop bob's client-facing socket while keeping
	// the origin-side socket open (stale seat on the server).
	block.Store(true)
	mu.Lock()
	for _, c := range downSocks {
		c.Close()
	}
	mu.Unlock()

	select {
	case <-b.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("bob's session did not end after ResumeWindow")
	}
	if !b.ResumeLost() || b.SlotLost() {
		t.Fatalf("bob: ResumeLost=%v SlotLost=%v, want true/false", b.ResumeLost(), b.SlotLost())
	}
	rj := b.Rejoin()
	if rj.Replaces == nil || rj.Replaces.PeerID != oldID || rj.Replaces.Token != oldTok {
		t.Fatalf("bob Rejoin.Replaces = %+v, want {%q, token}", rj.Replaces, oldID)
	}
	// Replaces must stay memory-only (json:"-").
	raw, _ := json.Marshal(rj)
	if strings.Contains(string(raw), oldTok) {
		t.Fatalf("Rejoin JSON leaked resume token: %s", raw)
	}

	// Rejoin with Replaces: old stale seat is removed, alice sees only the new bob.
	block.Store(false)
	b2, err := Join(ctx, Config{Server: proxyWS, Name: "bob", View: media.ViewCount, Log: quiet, Replaces: rj.Replaces}, rj.Room, rj.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	waitFor(t, "alice sees only new bob", 10*time.Second, func() bool {
		ms := a.State().Members
		return len(ms) == 1 && ms[0].ID == b2.sig.Welcome.PeerID && ms[0].ID != oldID
	})
}
