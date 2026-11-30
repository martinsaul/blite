package media

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestLagGuard(t *testing.T) {
	var buf bytes.Buffer
	old := Log
	Log = slog.New(slog.NewTextHandler(&buf, nil))
	defer func() { Log = old }()

	g := &lagGuard{max: 100, what: "test"}
	now := time.Now()
	if !g.admit(0, now) || !g.admit(100, now) {
		t.Fatal("dropped while within max")
	}
	for i := range 5 {
		if g.admit(101, now.Add(time.Duration(i)*time.Second)) {
			t.Fatal("admitted past max")
		}
	}
	if n := strings.Count(buf.String(), "decoder behind"); n != 1 {
		t.Fatalf("logged %d times in 5 s, want 1", n)
	}
	g.admit(101, now.Add(lagLogEvery))
	if n := strings.Count(buf.String(), "decoder behind"); n != 2 {
		t.Fatalf("logged %d times after lagLogEvery, want 2", n)
	}
}

// A decoder slower than what arrives: 300 pushes of 1 MiB stay bounded
// (the queue grew to 299 MiB before), dropped by Go past videoLagMax and
// by the appsrc past videoQueueMax.
func TestReceiveQueueBounded(t *testing.T) {
	Init()
	p, err := launch(videoIn + " ! identity sleep-time=100000 ! fakesink sync=false")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	in, err := p.element("in")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.start(); err != nil {
		t.Fatal(err)
	}
	au := make([]byte, 1<<20)
	g := &lagGuard{max: videoLagMax, what: "test"}
	dropped := 0
	for range 300 {
		if !g.push(in, au) {
			dropped++
		}
		if q := in.QueuedBytes(); q > videoLagMax+uint64(len(au)) {
			t.Fatalf("queued %d bytes with the guard", q)
		}
	}
	if dropped == 0 {
		t.Fatal("nothing dropped")
	}
	for range 300 {
		in.Push(au)
		if q := in.QueuedBytes(); q > videoQueueMax+uint64(len(au)) {
			t.Fatalf("queued %d bytes in the appsrc", q)
		}
	}
}

// Received audio stays bounded too: the appsrc drops the oldest frames.
func TestReceiveAudioQueueBounded(t *testing.T) {
	Init()
	p, err := launch(audioIn + " ! identity sleep-time=100000 ! fakesink sync=false")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	in, err := p.element("ain")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.start(); err != nil {
		t.Fatal(err)
	}
	frame := make([]byte, 64<<10)
	for range 100 {
		in.Push(frame)
		if q := in.QueuedBytes(); q > 11*uint64(len(frame)) {
			t.Fatalf("queued %d bytes", q)
		}
	}
}
