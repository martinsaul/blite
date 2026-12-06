package rtc

import (
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"blite/internal/identity"
	"blite/internal/proto"
	"blite/internal/sigclient"
	"blite/internal/vhash"
)

// printMesh is a bare mesh for member me in room r, knowing ids' keys.
func printMesh(me string, ids map[string]identity.Key) *Mesh {
	m := &Mesh{
		sig:    &sigclient.Client{Welcome: proto.Welcome{Room: "r", PeerID: me}},
		opt:    Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Identity: ids[me]},
		idKeys: map[string]string{},
	}
	for id, k := range ids {
		m.idKeys[id] = k.Public()
	}
	return m
}

// A batch only counts if its sender's identity key signed it, for us, in
// this room; in encrypted rooms only sealed to us.
func TestPrintsSigned(t *testing.T) {
	ids := map[string]identity.Key{"a": identity.Ephemeral(), "b": identity.Ephemeral(), "c": identity.Ephemeral()}
	a, b, c := printMesh("a", ids), printMesh("b", ids), printMesh("c", ids)
	out := []printSample{{TS: 1, Hash: 42}}

	msg, ok := a.printsFor("b", out)
	if !ok {
		t.Fatal("no batch")
	}
	if got, ok := b.openPrints("a", *msg); !ok || got.Samples[0].Hash != 42 {
		t.Fatalf("good batch: %v %+v", ok, got)
	}
	if _, ok := b.openPrints("c", *msg); ok {
		t.Fatal("a's batch accepted as c's")
	}
	if _, ok := c.openPrints("a", *msg); ok {
		t.Fatal("batch for b accepted by c")
	}
	bad := *msg
	var pb printBatch
	json.Unmarshal(bad.Batch, &pb)
	pb.Samples[0].Hash = 7
	bad.Batch, _ = json.Marshal(pb)
	if _, ok := b.openPrints("a", bad); ok {
		t.Fatal("altered batch accepted")
	}
	// c signs a batch claiming to be from a
	forged, _ := c.printsFor("b", out)
	json.Unmarshal(forged.Batch, &pb)
	pb.From = "a"
	forged.Batch, _ = json.Marshal(pb)
	if _, ok := b.openPrints("a", *forged); ok {
		t.Fatal("batch signed by the wrong peer accepted")
	}

	// Encrypted room: sealed to the member, plain ones refused.
	ca, cb := newCrypt("a"), newCrypt("b")
	ca.peerKX["b"], cb.peerKX["a"] = cb.ex.Public(), ca.ex.Public()
	a.crypt.Store(ca)
	b.crypt.Store(cb)
	sealed, ok := a.printsFor("b", out)
	if !ok || sealed.Sealed == "" || sealed.Batch != nil {
		t.Fatalf("not sealed: %+v", sealed)
	}
	if _, ok := b.openPrints("a", *sealed); !ok {
		t.Fatal("sealed batch refused")
	}
	if _, ok := b.openPrints("a", *msg); ok {
		t.Fatal("plain batch accepted in an encrypted room")
	}
	if _, ok := a.printsFor("c", out); ok {
		t.Fatal("sent without a key to seal with")
	}
}

// Our frames are checked against the source's prints around them: a relay
// that passes the video on (even re-encoded: a few bits off) checks out,
// one that substitutes its own is caught within printJudge.
func TestPrintsJudge(t *testing.T) {
	m := printMesh("b", nil)
	t0 := time.Now()
	run := func(off func(i int) uint64) (*printView, time.Duration) {
		pv := &printView{relay: "r"}
		for i := range 30 {
			at := t0.Add(time.Duration(i) * time.Second)
			// the source's prints, 4 a second, a different picture every second
			for q := range 4 {
				pv.src = append(pv.src, printAt{at.Add(time.Duration(q) * 250 * time.Millisecond), uint64(i) * 0x9e3779b97f4a7c15})
			}
			pv.ours = append(pv.ours, printAt{at.Add(300 * time.Millisecond), uint64(i)*0x9e3779b97f4a7c15 ^ off(i)})
			if m.judgeLocked(pv, at.Add(300*time.Millisecond)) {
				return pv, at.Sub(t0)
			}
		}
		return pv, -1
	}
	if pv, at := run(func(int) uint64 { return 0b1011 }); at >= 0 || len(pv.results) == 0 {
		t.Fatalf("honest re-encode judged altering at %v (%d results)", at, len(pv.results))
	}
	_, at := run(func(i int) uint64 { return 0xffff_0000_ffff })
	if at < 0 || at > printJudge+printWindow+time.Second {
		t.Fatalf("substitution caught at %v", at)
	}
	if vhash.Distance(0, 0xffff_0000_ffff) <= vhash.Match {
		t.Fatal("test substitution too close")
	}
}

// With "only original video" on, or once a relay was caught altering video,
// we don't ask relays for re-encoded copies.
func TestNoRenditionFromRelay(t *testing.T) {
	m := printMesh("b", nil)
	m.rend.init()
	vs := &viewState{from: "relay", top: 1080, height: 360}
	if m.noRenditionFrom("relay") {
		t.Fatal("refused by default")
	}
	m.SetOriginalOnly(true)
	if m.askResizeLocked("origin", vs, 720, false, time.Now()) || vs.askedFrom != "" {
		t.Fatal("asked a relay for a rendition with original only on")
	}
	m.SetOriginalOnly(false)
	m.prints.distrust = map[string]bool{"relay": true}
	if m.askResizeLocked("origin", vs, 720, false, time.Now()) {
		t.Fatal("asked a distrusted relay for a rendition")
	}
	if m.noRenditionFrom("other") {
		t.Fatal("other relays refused too")
	}
}
