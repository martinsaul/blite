package room

import (
	"slices"
	"testing"
	"time"

	"blite/internal/proto"
)

func lastPlan(b *box) (proto.Plan, int) {
	n := 0
	var last proto.Plan
	for _, m := range b.all() {
		if p, ok := m.(proto.Plan); ok {
			last = p
			n++
		}
	}
	return last, n
}

func countHomes(p proto.Plan) map[string]int {
	n := map[string]int{}
	for id, h := range p.Home {
		if id != h {
			n[h]++
		}
	}
	return n
}

// Newer builds get plans, not topologies, and one relay serves a room of
// any size while it has capacity; more volunteers become relays when it
// runs out, and homes stay put.
func TestPlanMultiRelay(t *testing.T) {
	m := NewManager(time.Minute)
	nb := proto.MultiRelayBuild
	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", nb, false, a)
	if sa.Plan == nil || len(sa.Plan.Relays) != 0 {
		t.Fatalf("creator's plan: %+v", sa.Plan)
	}
	ids := []string{sa.PeerID}
	boxes := []*box{a}
	for i := 1; i < 4; i++ {
		b := &box{}
		s, _ := m.Join(bg, sa.Room, pw, "p", "", false, "", nb, b)
		ids, boxes = append(ids, s.PeerID), append(boxes, b)
	}
	if err := m.Volunteer(sa.Room, ids[0], true); err != nil {
		t.Fatal(err)
	}
	p, _ := lastPlan(a)
	if len(p.Relays) != 1 || p.Relays[0] != ids[0] || p.Home[ids[3]] != ids[0] || p.Epoch == 0 {
		t.Fatalf("one relay: %+v", p)
	}
	for _, m := range a.all() {
		if _, ok := m.(proto.Topology); ok {
			t.Fatal("a newer build got a topology")
		}
	}
	// A second volunteer isn't needed yet (the default capacity is 4).
	m.Volunteer(sa.Room, ids[1], true)
	if p, _ := lastPlan(a); len(p.Relays) != 1 || len(p.Queue) != 2 {
		t.Fatalf("second volunteer while not needed: %+v", p)
	}
	// Grow past what one relay takes: the second volunteer relays too, and
	// the first one's members stay with it.
	for i := 0; i < 4; i++ {
		b := &box{}
		s, _ := m.Join(bg, sa.Room, pw, "q", "", false, "", nb, b)
		ids, boxes = append(ids, s.PeerID), append(boxes, b)
	}
	p, _ = lastPlan(a)
	if len(p.Relays) != 2 || p.Relays[0] != ids[0] || p.Relays[1] != ids[1] {
		t.Fatalf("two relays: %+v", p)
	}
	if p.Home[ids[2]] != ids[0] || p.Home[ids[1]] != ids[1] || p.Paused {
		t.Fatalf("homes: %+v", p.Home)
	}
	if n := countHomes(p); n[ids[0]] > defaultChildren || n[ids[1]] > defaultChildren {
		t.Fatalf("over capacity: %v", n)
	}
	// The new joiner learns the plan from its seat; the plan is the same.
	b := &box{}
	s, _ := m.Join(bg, sa.Room, pw, "late", "", false, "", nb, b)
	if s.Plan == nil || s.Plan.Home[s.PeerID] == "" {
		t.Fatalf("late joiner's plan: %+v", s.Plan)
	}
	p, _ = lastPlan(a)
	if p.Epoch != s.Plan.Epoch {
		t.Fatalf("epochs: %d vs %d", p.Epoch, s.Plan.Epoch)
	}
	// The first relay withdraws: everyone moves to the second.
	m.Volunteer(sa.Room, ids[0], false)
	p, _ = lastPlan(a)
	if len(p.Relays) != 1 || p.Relays[0] != ids[1] || p.Home[ids[0]] != ids[1] {
		t.Fatalf("after withdrawal: %+v", p)
	}
}

// Reported upload decides capacity and which volunteer relays first;
// TURN-only volunteers never relay.
func TestPlanCaps(t *testing.T) {
	m := NewManager(time.Minute)
	nb := proto.MultiRelayBuild
	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", nb, false, a)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", nb, &box{})
	sc, _ := m.Join(bg, sa.Room, pw, "carol", "", false, "", nb, &box{})
	for i := 0; i < 6; i++ {
		m.Join(bg, sa.Room, pw, "x", "", false, "", nb, &box{})
	}
	m.SetCaps(sa.Room, sb.PeerID, proto.Caps{UpKbps: 100_000, UpSource: "declared", Reach: "public"})
	m.SetCaps(sa.Room, sc.PeerID, proto.Caps{UpKbps: 500_000, Reach: "turn"})
	m.Volunteer(sa.Room, sc.PeerID, true)
	if p, _ := lastPlan(a); len(p.Relays) != 0 {
		t.Fatalf("TURN-only relay: %+v", p)
	}
	m.Volunteer(sa.Room, sa.PeerID, true)
	m.Volunteer(sa.Room, sb.PeerID, true)
	// alice (default capacity 4) relays first: she volunteered first and
	// bob alone wasn't there yet. With bob in, his capacity covers the room
	// but alice stays (sticky).
	p, _ := lastPlan(a)
	if len(p.Relays) != 2 || p.Relays[0] != sa.PeerID || p.Relays[1] != sb.PeerID {
		t.Fatalf("relays: %+v", p)
	}
	if err := m.SetCaps(sa.Room, sa.PeerID, proto.Caps{Reach: "bogus"}); err != ErrBadRequest {
		t.Fatalf("bad caps: %v", err)
	}
}

// A declared upload, however big, doesn't beat a measured one; the server
// clamps what it is told.
func TestPlanMeasuredBeatsDeclared(t *testing.T) {
	m := NewManager(time.Minute)
	nb := proto.MultiRelayBuild
	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", nb, false, a)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", nb, &box{})
	sc, _ := m.Join(bg, sa.Room, pw, "carol", "", false, "", nb, &box{})
	for i := 0; i < 6; i++ {
		m.Join(bg, sa.Room, pw, "x", "", false, "", nb, &box{})
	}
	if err := m.SetCaps(sa.Room, sb.PeerID, proto.Caps{UpKbps: 10_000_000, UpSource: "declared", Reach: "public"}); err != nil {
		t.Fatal(err)
	}
	m.SetCaps(sa.Room, sc.PeerID, proto.Caps{UpKbps: 50_000, UpSource: "passive", Reach: "public"})
	m.Volunteer(sa.Room, sb.PeerID, true)
	m.Volunteer(sa.Room, sc.PeerID, true)
	// bob alone would have covered the room had his claim counted.
	p, _ := lastPlan(a)
	if len(p.Relays) != 2 || p.Relays[1] != sc.PeerID {
		t.Fatalf("relays: %+v", p)
	}
	if n := countHomes(p)[sb.PeerID]; n > defaultChildren {
		t.Fatalf("declared relay got %d children", n)
	}
	m.SetCaps(sa.Room, sb.PeerID, proto.Caps{UpKbps: 10_000_000, UpSource: "passive"})
	if got := m.rooms[sa.Room].peers[sb.PeerID].caps.UpKbps; got != maxUpKbps {
		t.Fatalf("not clamped: %d", got)
	}
}

// A member that asks to avoid its relay is homed on another one, and stays
// put when there is no other.
func TestPlanAvoidRelay(t *testing.T) {
	m := NewManager(time.Minute)
	nb := proto.MultiRelayBuild
	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", nb, false, a)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", nb, &box{})
	sc, _ := m.Join(bg, sa.Room, pw, "carol", "", false, "", nb, &box{})
	m.Volunteer(sa.Room, sb.PeerID, true)
	m.AvoidRelay(sa.Room, sa.PeerID, sb.PeerID)
	if p, _ := lastPlan(a); p.Home[sa.PeerID] != sb.PeerID {
		t.Fatalf("only relay avoided: %+v", p)
	}
	m.Volunteer(sa.Room, sc.PeerID, true)
	p, _ := lastPlan(a)
	if p.Home[sa.PeerID] != sc.PeerID {
		t.Fatalf("alice still on the relay she avoids: %+v", p)
	}
	if err := m.AvoidRelay(sa.Room, "nobody", sb.PeerID); err != ErrNoRoom {
		t.Fatalf("unknown member: %v", err)
	}
}

// A relay whose speed test the server measured fast serves more than the
// default; a client's own claim doesn't count.
func TestPlanSpeedTest(t *testing.T) {
	m := NewManager(time.Minute)
	nb := proto.MultiRelayBuild
	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", nb, false, a)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", nb, &box{})
	sc, _ := m.Join(bg, sa.Room, pw, "carol", "", false, "", nb, &box{})
	for i := 0; i < 8; i++ {
		m.Join(bg, sa.Room, pw, "x", "", false, "", nb, &box{})
	}
	m.Volunteer(sa.Room, sb.PeerID, true)
	m.Volunteer(sa.Room, sc.PeerID, true)
	if !m.Volunteering(sa.Room, sb.PeerID) || m.Volunteering(sa.Room, sa.PeerID) {
		t.Fatal("Volunteering")
	}
	if p, _ := lastPlan(a); len(p.Relays) != 2 {
		t.Fatalf("untested relays: %+v", p)
	}
	// A claim in caps, however big, isn't a speed test.
	if err := m.SetCaps(sa.Room, sb.PeerID, proto.Caps{UpKbps: 900_000, UpSource: "speedtest"}); err != ErrBadRequest {
		t.Fatalf("speedtest caps accepted: %v", err)
	}
	if err := m.SetSpeed(sa.Room, sb.PeerID, 100_000); err != nil {
		t.Fatal(err)
	}
	p, _ := lastPlan(a)
	if n := countHomes(p)[sb.PeerID]; n <= defaultChildren {
		t.Fatalf("speed-tested relay serves %d: %+v", n, p)
	}
	m.SetSpeed(sa.Room, sb.PeerID, 5_000_000)
	if got := m.rooms[sa.Room].peers[sb.PeerID].speedKbps; got != maxUpKbps {
		t.Fatalf("not clamped: %d", got)
	}
	if err := m.SetSpeed(sa.Room, "nobody", 1000); err != ErrNoRoom {
		t.Fatalf("unknown member: %v", err)
	}
}

// A member that avoids the room's only relay gets a direct link to each
// sharer with upload to spare (by its measured upload), keeps it across
// replans, and is never homed on that relay again while another is there.
func TestPlanDirectFallback(t *testing.T) {
	m := NewManager(time.Minute)
	nb := proto.MultiRelayBuild
	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", nb, false, a)      // sharer, spare upload
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", nb, &box{})   // relay
	sc, _ := m.Join(bg, sa.Room, pw, "carol", "", false, "", nb, &box{}) // viewer
	sd, _ := m.Join(bg, sa.Room, pw, "dave", "", false, "", nb, &box{})  // sharer, no spare upload
	room, alice, bob, carol, dave := sa.Room, sa.PeerID, sb.PeerID, sc.PeerID, sd.PeerID
	dc := proto.Caps{Direct: true, Reach: "public"}
	m.SetCaps(room, alice, proto.Caps{Direct: true, UpKbps: 20_000, UpSource: "passive"})
	m.SetCaps(room, bob, dc)
	m.SetCaps(room, carol, dc)
	m.SetCaps(room, dave, proto.Caps{Direct: true, UpKbps: 6000, UpSource: "passive"})
	m.SetSharing(room, alice, true)
	m.SetSharing(room, dave, true)
	m.Volunteer(room, bob, true)
	m.AvoidRelay(room, carol, bob)
	p, _ := lastPlan(a)
	if p.Home[carol] != bob || !slices.Equal(p.Direct[carol], []string{alice}) || len(p.Direct) != 1 {
		t.Fatalf("direct fallback: %+v", p)
	}
	// Replans keep it; a sharer that stops sharing loses it.
	m.Join(bg, room, pw, "erin", "", false, "", nb, &box{})
	if p, _ = lastPlan(a); !slices.Equal(p.Direct[carol], []string{alice}) {
		t.Fatalf("lost on replan: %+v", p)
	}
	m.SetSharing(room, alice, false)
	if p, _ = lastPlan(a); len(p.Direct) != 0 {
		t.Fatalf("direct to a non-sharer: %+v", p)
	}
	m.SetSharing(room, alice, true)
	// Without Direct in its caps the viewer gets none.
	m.SetCaps(room, carol, proto.Caps{Reach: "public"})
	if p, _ = lastPlan(a); len(p.Direct) != 0 {
		t.Fatalf("direct for an older build: %+v", p)
	}
	m.SetCaps(room, carol, dc)
	// A second relay takes carol; bob, with more room, never gets her back.
	sf, _ := m.Join(bg, room, pw, "frank", "", false, "", nb, &box{})
	m.SetCaps(room, sf.PeerID, dc)
	m.SetSpeed(room, bob, 100_000)
	m.Volunteer(room, sf.PeerID, true)
	p, _ = lastPlan(a)
	if p.Home[carol] != sf.PeerID || len(p.Direct) != 0 {
		t.Fatalf("not on the other relay: %+v", p)
	}
	for i := 0; i < 3; i++ {
		m.Join(bg, room, pw, "x", "", false, "", nb, &box{})
		if p, _ = lastPlan(a); p.Home[carol] == bob {
			t.Fatalf("carol back on the relay she avoids: %+v", p)
		}
	}
	// The other relay leaves: back to the direct link.
	m.Volunteer(room, sf.PeerID, false)
	if p, _ = lastPlan(a); !slices.Equal(p.Direct[carol], []string{alice}) {
		t.Fatalf("no direct link after the other relay left: %+v", p)
	}
	// A sharer whose upload isn't known takes exactly one direct stream:
	// carol gets it, hank (also avoiding bob) only alice.
	sg, _ := m.Join(bg, room, pw, "gina", "", false, "", nb, &box{})
	sh, _ := m.Join(bg, room, pw, "hank", "", false, "", nb, &box{})
	gina, hank := sg.PeerID, sh.PeerID
	m.SetCaps(room, gina, dc)
	m.SetCaps(room, hank, dc)
	m.SetSharing(room, gina, true)
	m.AvoidRelay(room, hank, bob)
	p, _ = lastPlan(a)
	if !slices.Equal(p.Direct[carol], []string{alice, gina}) || !slices.Equal(p.Direct[hank], []string{alice}) {
		t.Fatalf("unknown upload: %+v", p.Direct)
	}
}

// With an older build in the room the plan is the legacy one: the queue's
// head relays for everyone, paused above proto.RelayMaxPeers; the older
// member gets topologies.
func TestPlanLegacyRoom(t *testing.T) {
	m := NewManager(time.Minute)
	nb := proto.MultiRelayBuild
	a, old := &box{}, &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", nb, false, a)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", nb, &box{})
	m.Join(bg, sa.Room, pw, "old", "", false, "", nb-1, old)
	m.Volunteer(sa.Room, sb.PeerID, true)
	m.Volunteer(sa.Room, sa.PeerID, true)
	p, _ := lastPlan(a)
	if len(p.Relays) != 1 || p.Relays[0] != sb.PeerID || p.Home[sa.PeerID] != sb.PeerID {
		t.Fatalf("legacy plan: %+v", p)
	}
	if _, n := lastPlan(old); n != 0 {
		t.Fatal("older build got a plan")
	}
	if tp, _ := lastTopology(old); tp.Relay() != sb.PeerID {
		t.Fatalf("older build's topology: %+v", tp)
	}
	for i := 0; i < 3; i++ {
		m.Join(bg, sa.Room, pw, "x", "", false, "", nb, &box{})
	}
	if p, _ := lastPlan(a); !p.Paused || len(p.Relays) != 0 {
		t.Fatalf("legacy room of 6: %+v", p)
	}
	if tp, _ := lastTopology(old); !tp.Paused {
		t.Fatalf("older build not told of the pause: %+v", tp)
	}
}

func TestCapacity(t *testing.T) {
	for _, c := range []struct {
		caps  proto.Caps
		speed int
		want  int
	}{
		{proto.Caps{}, 0, defaultChildren},
		{proto.Caps{UpKbps: 1000, UpSource: "declared"}, 0, minChildren},
		{proto.Caps{UpKbps: 1000, UpSource: "passive"}, 0, defaultChildren},
		{proto.Caps{UpKbps: 50_000, UpSource: "passive"}, 0, 7},
		{proto.Caps{UpKbps: 1_000_000, UpSource: "passive"}, 0, maxChildren},
		// Declared upload never raises capacity, only lowers it.
		{proto.Caps{UpKbps: 1_000_000, UpSource: "declared"}, 0, defaultChildren},
		{proto.Caps{UpKbps: 10_000_000, UpSource: "declared"}, 0, defaultChildren},
		// The server's speed test counts as measured; the higher of it
		// and the passive peak wins; a declared limit still caps it.
		{proto.Caps{}, 100_000, 15},
		{proto.Caps{UpKbps: 20_000, UpSource: "passive"}, 50_000, 7},
		{proto.Caps{UpKbps: 100_000, UpSource: "passive"}, 20_000, 15},
		{proto.Caps{UpKbps: 30_000, UpSource: "declared"}, 100_000, 4},
		{proto.Caps{UpKbps: 5000, UpSource: "declared"}, 100_000, minChildren},
	} {
		if got := (&Peer{caps: c.caps, speedKbps: c.speed}).capacity(); got != c.want {
			t.Errorf("%+v speed %d: %d, want %d", c.caps, c.speed, got, c.want)
		}
	}
}
