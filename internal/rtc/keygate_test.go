package rtc

import (
	"testing"
	"time"
)

func TestKeyGate(t *testing.T) {
	idr := []byte{0, 0, 0, 1, 0x67, 1, 2, 0, 0, 1, 0x68, 3, 0, 0, 1, 0x65, 9}
	p := []byte{0, 0, 0, 1, 0x41, 9, 9}
	plis := 0
	g := &keyGate{pli: func() { plis++ }}
	if g.pass(p, 0) || plis != 1 {
		t.Fatalf("start: a P frame passed, or no PLI (%d)", plis)
	}
	if !g.pass(idr, 0) || !g.pass(p, 0) {
		t.Fatal("IDR and what follows must pass")
	}
	if g.pass(p, 3) {
		t.Fatal("a frame after lost packets passed")
	}
	if g.pass(p, 0) {
		t.Fatal("still waiting for a keyframe")
	}
	if plis != 1 { // the second loss came within pliInterval of the first PLI
		t.Fatalf("PLIs %d, want 1 (throttled)", plis)
	}
	if !g.pass(idr, 0) {
		t.Fatal("keyframe after loss")
	}
	if HasIDR(p) || !HasIDR(idr) {
		t.Fatal("HasIDR")
	}
}

// Without an IDR the gate stays shut however long it waits, asking again
// every keyAsk.
func TestKeyGateNeverOpensWithoutIDR(t *testing.T) {
	p := []byte{0, 0, 0, 1, 0x41, 9, 9}
	plis := 0
	g := &keyGate{pli: func() { plis++ }}
	g.lost()
	g.since = time.Now().Add(-time.Minute)
	for range 3 {
		g.asked = time.Time{}
		if g.pass(p, 0) {
			t.Fatal("a P frame passed a long wait without an IDR")
		}
	}
	if plis != 3 {
		t.Fatalf("PLIs %d, want one per keyAsk", plis)
	}
}

func TestKeyBudget(t *testing.T) {
	var b keyBudget
	now := time.Now()
	for i := range keyBurst {
		if !b.take(now.Add(time.Duration(i)*keySpacing), false) {
			t.Fatalf("ask %d of the burst refused", i)
		}
	}
	now = now.Add((keyBurst - 1) * keySpacing)
	if b.take(now.Add(keySpacing), false) {
		t.Fatal("an ask past the burst was allowed")
	}
	now = now.Add(keySpacing + keyRefill)
	if !b.take(now, false) {
		t.Fatal("no keyframe after a refill")
	}
	if b.take(now.Add(keySpacing/2), false) {
		t.Fatal("an ask within keySpacing was allowed")
	}
}

// A relay asks for the viewers behind it too: after its burst it still gets
// one every relayKeyRefill, which an ordinary peer doesn't.
func TestKeyBudgetRelay(t *testing.T) {
	var relay, peer keyBudget
	now := time.Now()
	nr, np := 0, 0
	const asks = 20
	for range asks {
		if relay.take(now, true) {
			nr++
		}
		if peer.take(now, false) {
			np++
		}
		now = now.Add(relayKeyRefill)
	}
	if nr != asks {
		t.Fatalf("relay got %d of %d asks spaced relayKeyRefill apart", nr, asks)
	}
	// keyBurst, then one per keyRefill over the asks-1 gaps.
	if want := keyBurst + int(time.Duration(asks-1)*relayKeyRefill/keyRefill); np != want {
		t.Fatalf("ordinary peer got %d, want %d", np, want)
	}
}

// A burst of PLIs from one peer makes one keyframe, and doesn't use up
// another peer's budget.
func TestKeyForPerPeer(t *testing.T) {
	keys := 0
	m := &Mesh{opt: Options{OnKeyframe: func(int) { keys++ }}}
	spam, other := &remote{id: "spam"}, &remote{id: "other"}
	for range 100 {
		m.keyFor(spam, layerHigh)
	}
	if keys != 1 {
		t.Fatalf("a burst of PLIs made %d keyframes, want 1", keys)
	}
	m.keyFor(other, layerHigh)
	if keys != 2 {
		t.Fatal("another peer's PLI was refused")
	}
}

// A relay's PLIs, spaced as the encoder allows, get the relay's budget; an
// ordinary peer's the ordinary one.
func TestKeyForRelay(t *testing.T) {
	keys := 0
	m := &Mesh{opt: Options{OnKeyframe: func(int) { keys++ }}}
	m.plan.Relays = []string{"relay"}
	for _, c := range []struct {
		id   string
		want int
	}{{"relay", relayKeyBurst}, {"viewer", keyBurst}} {
		keys = 0
		r := &remote{id: c.id}
		for range relayKeyBurst + 2 {
			r.keys.allowed = r.keys.allowed.Add(-keySpacing) // past the spacing
			m.keyFor(r, layerHigh)
		}
		if keys != c.want {
			t.Fatalf("%s: %d keyframes, want %d", c.id, keys, c.want)
		}
	}
}

type fakeTranscoder struct{ ok bool }

func (f *fakeTranscoder) Push([]byte) bool  { return f.ok }
func (f *fakeTranscoder) ForceKeyframe(int) {}
func (f *fakeTranscoder) Stop()             {}

// An access unit the player or the transcoder dropped (its decoder behind)
// makes the gate wait for the next keyframe.
func TestDeliverDropRearmsGate(t *testing.T) {
	idr := []byte{0, 0, 0, 1, 0x67, 1, 2, 0, 0, 1, 0x68, 3, 0, 0, 1, 0x65, 9}
	p := []byte{0, 0, 0, 1, 0x41, 9, 9}
	for _, c := range []struct {
		name         string
		player, tran bool
	}{{"player", false, true}, {"transcoder", true, false}} {
		took := 0
		m := &Mesh{opt: Options{OnVideo: func(string, []byte) bool {
			took++
			return c.player
		}}}
		tr := &fakeTranscoder{ok: c.tran}
		g := &keyGate{pli: func() {}}
		if !g.pass(idr, 0) {
			t.Fatal("IDR held")
		}
		m.deliver(g, tr, true, "o", idr)
		if g.pass(p, 0) {
			t.Fatalf("%s: the frame after a dropped one passed", c.name)
		}
		tr.ok = true
		m.opt.OnVideo = func(string, []byte) bool { return true }
		if !g.pass(idr, 0) {
			t.Fatalf("%s: the next keyframe was held", c.name)
		}
		m.deliver(g, tr, true, "o", idr)
		if !g.pass(p, 0) {
			t.Fatalf("%s: delivered frames re-armed the gate", c.name)
		}
		if took != 1 {
			t.Fatalf("%s: OnVideo got %d, want 1", c.name, took)
		}
	}
}
