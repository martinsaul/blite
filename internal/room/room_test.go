package room

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"blite/internal/proto"
)

var bg = context.Background()

type box struct {
	mu   sync.Mutex
	msgs []any
}

func (b *box) Send(m any) bool { b.mu.Lock(); b.msgs = append(b.msgs, m); b.mu.Unlock(); return true }
func (b *box) all() []any      { b.mu.Lock(); defer b.mu.Unlock(); return append([]any(nil), b.msgs...) }

const pw = "correct horse"

func TestCodeRoundTrip(t *testing.T) {
	for range 100 {
		c := NewCode()
		if got := NormalizeCode(Display(c)); got != c {
			t.Fatalf("NormalizeCode(Display(%q)) = %q", c, got)
		}
	}
	cases := map[string]string{
		"7k3q-x9md":     "7K3QX9MD",
		"7K3Q X9MD":     "7K3QX9MD",
		"OOOOIIII":      "00001111",
		"LLLL0000":      "11110000",
		"7K3QX9MU":      "",       // U is not Crockford
		"mamaco":        "MAMAC0", // a hosted room's own word
		"7K3":           "",       // too short
		"7K3QX9MDDDDDD": "",       // too long
		"7K3QX9Mé":      "",
	}
	for in, want := range cases {
		if got := NormalizeCode(in); got != want {
			t.Errorf("NormalizeCode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCreateJoinErrors(t *testing.T) {
	m := NewManager(time.Minute)
	if _, err := m.Create(bg, "abc", "a", "", false, "", 0, false, &box{}); err != ErrBadRequest {
		t.Fatalf("short password: %v", err)
	}
	if _, err := m.Create(bg, pw, "", "", false, "", 0, false, &box{}); err != ErrBadRequest {
		t.Fatalf("empty name: %v", err)
	}
	s, err := m.Create(bg, pw, "alice", "k1", true, "", 0, false, &box{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Join(bg, "ZZZZZZZZ", pw, "bob", "", false, "", 0, &box{}); err != ErrNoRoom {
		t.Fatalf("no room: %v", err)
	}
	if _, err := m.Join(bg, s.Room, "wrong password", "bob", "", false, "", 0, &box{}); err != ErrBadPassword {
		t.Fatalf("bad password: %v", err)
	}
	// No cap by default; the operator's cap counts everyone.
	for i := 1; i < 12; i++ {
		if _, err := m.Join(bg, s.Room, pw, "p", "", false, "", 0, &box{}); err != nil {
			t.Fatalf("join %d: %v", i, err)
		}
	}
	m.MaxPeers = 12
	if _, err := m.Join(bg, s.Room, pw, "thirteenth", "", false, "", 0, &box{}); err != ErrRoomFull {
		t.Fatalf("full: %v", err)
	}
}

// lastTopology is the newest Topology b received.
func lastTopology(b *box) (proto.Topology, bool) {
	msgs := b.all()
	for i := len(msgs) - 1; i >= 0; i-- {
		if t, ok := msgs[i].(proto.Topology); ok {
			return t, true
		}
	}
	return proto.Topology{}, false
}

// Above proto.RelayMaxPeers relay mode pauses: members are told an empty
// queue (mesh) with the volunteers waiting, and it resumes when the room
// shrinks back.
func TestRelayPausesInBigRooms(t *testing.T) {
	m := NewManager(time.Minute)
	m.MinRelayBuild = 0
	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "ka", true, "", 0, false, a)
	var last Seat
	for i := 1; i < proto.RelayMaxPeers; i++ {
		last, _ = m.Join(bg, sa.Room, pw, "p", "", false, "", 0, &box{})
	}
	if err := m.Volunteer(sa.Room, sa.PeerID, true); err != nil {
		t.Fatal(err)
	}
	if tp, _ := lastTopology(a); tp.Relay() != sa.PeerID || tp.Paused {
		t.Fatalf("relay at %d members: %+v", proto.RelayMaxPeers, tp)
	}
	big, err := m.Join(bg, sa.Room, pw, "sixth", "", false, "", 0, &box{})
	if err != nil {
		t.Fatal(err)
	}
	if tp, _ := lastTopology(a); tp.Relay() != "" || !tp.Paused || len(tp.Waiting) != 1 || tp.Waiting[0] != sa.PeerID {
		t.Fatalf("paused: %+v", tp)
	}
	if big.RelayQueue != nil || !big.RelayPaused || len(big.RelayWaiting) != 1 {
		t.Fatalf("joiner's seat: %+v", big)
	}
	m.Leave(sa.Room, last.PeerID)
	if tp, _ := lastTopology(a); tp.Relay() != sa.PeerID || tp.Paused {
		t.Fatalf("resumed: %+v", tp)
	}
}

func TestJoinAnnouncesAndListsPeers(t *testing.T) {
	m := NewManager(time.Minute)
	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "ka", true, "", 0, false, a)
	sb, err := m.Join(bg, sa.Room, pw, "bob", "kb", true, "", 0, &box{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sb.Others) != 1 || sb.Others[0].PeerID != sa.PeerID || sb.Others[0].IDKey != "ka" {
		t.Fatalf("bob sees %+v", sb.Others)
	}
	msgs := a.all()
	if len(msgs) != 1 {
		t.Fatalf("alice got %d msgs", len(msgs))
	}
	if pj, ok := msgs[0].(proto.PeerJoined); !ok || pj.PeerID != sb.PeerID || pj.Name != "bob" {
		t.Fatalf("alice got %+v", msgs[0])
	}
}

func TestRelayIsolation(t *testing.T) {
	m := NewManager(time.Minute)
	a, b, x := &box{}, &box{}, &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", 0, false, a)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", 0, b)
	sx, _ := m.Create(bg, pw, "mallory", "", false, "", 0, false, x)

	if m.Relay(sa.Room, sa.PeerID, sb.PeerID, "hi") != nil {
		t.Fatal("same-room relay failed")
	}
	// Mallory, in another room, names bob's peer ID: must not reach him,
	// whether she claims her own room or bob's.
	if m.Relay(sx.Room, sx.PeerID, sb.PeerID, "evil") != ErrNoPeer || m.Relay(sa.Room, sx.PeerID, sb.PeerID, "evil") != ErrNoPeer {
		t.Fatal("cross-room relay succeeded")
	}
	for _, msg := range b.all() {
		if msg == "evil" {
			t.Fatal("bob received cross-room message")
		}
	}
}

// busyBox takes relayed messages only while open, and records who sent them.
type busyBox struct {
	box
	open  bool
	froms []string
}

func (b *busyBox) SendFrom(from string, m any) bool {
	if !b.open {
		return false
	}
	b.froms = append(b.froms, from)
	return b.Send(m)
}

func TestRelayToBusyPeer(t *testing.T) {
	m := NewManager(time.Minute)
	a, b := &box{}, &busyBox{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", 0, false, a)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", 0, b)
	before := len(b.all())

	// A receiver that refuses a member's message: dropped, and the sender
	// hears ErrPeerBusy, never ErrNoPeer.
	if err := m.Relay(sa.Room, sa.PeerID, sb.PeerID, "hi"); err != ErrPeerBusy {
		t.Fatalf("relay to busy peer: %v", err)
	}
	if len(b.all()) != before {
		t.Fatal("dropped message was delivered")
	}
	b.open = true
	if err := m.Relay(sa.Room, sa.PeerID, sb.PeerID, "hi"); err != nil {
		t.Fatalf("relay to open peer: %v", err)
	}
	if len(b.froms) != 1 || b.froms[0] != sa.PeerID {
		t.Fatalf("relayed from %v, want alice", b.froms)
	}
}

func TestEmptyRoomGrace(t *testing.T) {
	m := NewManager(time.Minute)
	now := time.Unix(1_000_000, 0)
	m.now = func() time.Time { return now }
	sa, _ := m.Create(bg, pw, "alice", "", false, "", 0, false, &box{})
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", 0, &box{})
	m.Leave(sa.Room, sa.PeerID)
	m.Leave(sb.Room, sb.PeerID)

	// Empty but inside the grace period: the link still works.
	now = now.Add(DefaultEmptyGrace - time.Second)
	m.Sweep()
	sc, err := m.Join(bg, sa.Room, pw, "carol", "", false, "", 0, &box{})
	if err != nil {
		t.Fatalf("join inside empty grace: %v", err)
	}
	// Rejoining resets the clock; leaving starts it again.
	m.Leave(sc.Room, sc.PeerID)
	now = now.Add(DefaultEmptyGrace - time.Second)
	m.Sweep()
	if m.Count() != 1 {
		t.Fatal("room ended inside its empty grace period")
	}
	now = now.Add(2 * time.Second)
	m.Sweep()
	if m.Count() != 0 {
		t.Fatal("room survived its empty grace period")
	}
	if _, err := m.Join(bg, sa.Room, pw, "dave", "", false, "", 0, &box{}); err != ErrNoRoom {
		t.Fatalf("join ended room: %v", err)
	}
}

func TestResumeAndSweep(t *testing.T) {
	m := NewManager(time.Minute)
	now := time.Unix(1_000_000, 0)
	m.now = func() time.Time { return now }

	a1, b := &box{}, &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", 0, false, a1)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", 0, b)

	m.Disconnected(sa.Room, sa.PeerID, a1)
	if _, err := m.Resume(sa.Room, sa.PeerID, "wrong", &box{}); err != ErrResumeFailed {
		t.Fatalf("bad token: %v", err)
	}
	a2 := &box{}
	rs, err := m.Resume(sa.Room, sa.PeerID, sa.Resume, a2)
	if err != nil || len(rs.Others) != 1 || rs.Others[0].PeerID != sb.PeerID {
		t.Fatalf("resume: %v %+v", err, rs)
	}
	// The old socket closing late must not detach the resumed one.
	m.Disconnected(sa.Room, sa.PeerID, a1)
	if m.Relay(sb.Room, sb.PeerID, sa.PeerID, "after") != nil {
		t.Fatal("resumed peer unreachable after stale disconnect")
	}

	// Both drop; after the grace period the room ends.
	m.Disconnected(sa.Room, sa.PeerID, a2)
	m.Disconnected(sb.Room, sb.PeerID, b)
	now = now.Add(59 * time.Second)
	m.Sweep()
	if m.Count() != 1 {
		t.Fatal("swept inside grace window")
	}
	now = now.Add(2 * time.Second)
	m.Sweep() // peers expire; the empty room is kept for EmptyGrace
	now = now.Add(DefaultEmptyGrace + time.Second)
	m.Sweep()
	if m.Count() != 0 {
		t.Fatal("room with only expired peers survived")
	}
}

// topologies returns the relay queues a box was sent, in order.
func topologies(b *box) [][]string {
	var qs [][]string
	for _, msg := range b.all() {
		if t, ok := msg.(proto.Topology); ok {
			qs = append(qs, t.Queue)
		}
	}
	return qs
}

func TestRelayQueue(t *testing.T) {
	m := NewManager(time.Minute)
	b := DefaultMinRelayBuild
	a, bb, c := &box{}, &box{}, &box{}
	sa, _ := m.Create(bg, pw, "alice", "", false, "", b, false, a)
	sb, _ := m.Join(bg, sa.Room, pw, "bob", "", false, "", b, bb)
	sc, _ := m.Join(bg, sa.Room, pw, "carol", "", false, "", b, c)

	if err := m.Volunteer(sa.Room, sb.PeerID, true); err != nil {
		t.Fatal(err)
	}
	m.Volunteer(sa.Room, sb.PeerID, true) // no-op: already queued
	m.Volunteer(sa.Room, sc.PeerID, true)
	want := [][]string{{sb.PeerID}, {sb.PeerID, sc.PeerID}}
	if got := topologies(a); !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("alice saw %v, want %v", got, want)
	}

	// A late joiner learns the queue from its seat.
	sd, err := m.Join(bg, sa.Room, pw, "dave", "", false, "", b, &box{})
	if err != nil || !slices.Equal(sd.RelayQueue, []string{sb.PeerID, sc.PeerID}) {
		t.Fatalf("dave: %v %v", err, sd.RelayQueue)
	}

	// The active relay withdraws: carol takes over. Then carol leaves the
	// room: back to mesh.
	m.Volunteer(sa.Room, sb.PeerID, false)
	m.Leave(sa.Room, sc.PeerID)
	got := topologies(bb)
	if n := len(got); n < 2 || !slices.Equal(got[n-2], []string{sc.PeerID}) || len(got[n-1]) != 0 {
		t.Fatalf("bob saw %v", got)
	}
	// Withdrawing when not queued sends nothing.
	before := len(topologies(a))
	m.Volunteer(sa.Room, sb.PeerID, false)
	if len(topologies(a)) != before {
		t.Fatal("no-op withdraw broadcast a topology")
	}
}

func TestRelayBuildGate(t *testing.T) {
	m := NewManager(time.Minute)
	b := DefaultMinRelayBuild
	sa, _ := m.Create(bg, pw, "alice", "", false, "", b, false, &box{})
	sOld, _ := m.Join(bg, sa.Room, pw, "old", "", false, "", b-1, &box{})
	if err := m.Volunteer(sa.Room, sa.PeerID, true); err != ErrRelayUnsupported {
		t.Fatalf("volunteer with an old member: %v", err)
	}
	m.Leave(sa.Room, sOld.PeerID)
	if err := m.Volunteer(sa.Room, sa.PeerID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Join(bg, sa.Room, pw, "old", "", false, "", b-1, &box{}); err != ErrUpdateRequired {
		t.Fatalf("old join during relay: %v", err)
	}
	m.Volunteer(sa.Room, sa.PeerID, false)
	if _, err := m.Join(bg, sa.Room, pw, "old", "", false, "", b-1, &box{}); err != nil {
		t.Fatalf("old join in mesh: %v", err)
	}
}

func TestE2EERoomRefusesOldBuilds(t *testing.T) {
	m := NewManager(time.Minute)
	if _, err := m.Create(bg, pw, "old", "k0", true, "", proto.E2EEBuild-1, true, &box{}); err != ErrBadRequest {
		t.Fatalf("old build created an encrypted room: %v", err)
	}
	a, err := m.Create(bg, pw, "alice", "ka", true, "", proto.E2EEBuild, true, &box{})
	if err != nil || !a.E2EE {
		t.Fatalf("create: %+v %v", a, err)
	}
	if _, err := m.Join(bg, a.Room, pw, "bob", "kb", true, "", proto.E2EEBuild-1, &box{}); err != ErrUpdateRequired {
		t.Fatalf("old build joined: %v", err)
	}
	b, err := m.Join(bg, a.Room, pw, "carol", "kc", true, "", proto.E2EEBuild, &box{})
	if err != nil || !b.E2EE {
		t.Fatalf("join: %+v %v", b, err)
	}
	// Rooms without encryption still take old builds.
	c, _ := m.Create(bg, pw, "dave", "kd", true, "", proto.E2EEBuild, false, &box{})
	if _, err := m.Join(bg, c.Room, pw, "erin", "ke", true, "", 30, &box{}); err != nil {
		t.Fatalf("old build refused from a plain room: %v", err)
	}
}

func TestOpenRoom(t *testing.T) {
	m := NewManager(time.Minute)
	s, err := m.Create(bg, "", "alice", "k1", true, "", 0, false, &box{})
	if err != nil {
		t.Fatal(err)
	}
	// No password, or any password an older client sends, gets in.
	for _, p := range []string{"", "whatever"} {
		if _, err := m.Join(bg, s.Room, p, "bob", "", false, "", 0, &box{}); err != nil {
			t.Fatalf("join with %q: %v", p, err)
		}
	}
}

func TestChannelTie(t *testing.T) {
	m := NewManager(time.Minute)
	if _, ok := m.Channel("123456789"); ok {
		t.Fatal("no room yet")
	}
	s, _ := m.Create(bg, "", "alice", "k1", true, "", 0, false, &box{})
	if err := m.TieChannel(s.Room, "123456789"); err != nil {
		t.Fatal(err)
	}
	cr, ok := m.Channel("123456789")
	if !ok || cr.Room != s.Room || !cr.Open || cr.People != 1 {
		t.Fatalf("Channel = %+v %v", cr, ok)
	}
	s2, _ := m.Create(bg, pw, "bob", "k2", true, "", 0, false, &box{})
	if err := m.TieChannel(s2.Room, "123456789"); err != ErrChannelBusy {
		t.Fatalf("second tie: %v", err)
	}
	if err := m.TieChannel(s2.Room, "not-a-snowflake"); err != ErrBadRequest {
		t.Fatalf("bad id: %v", err)
	}
}

type replBox struct {
	box
	closed int
}

func (b *replBox) CloseWhenSent() { b.closed++ }

// A resume onto a new connection closes the old one once it has sent what
// was queued; resuming on the same connection doesn't.
func TestResumeClosesReplaced(t *testing.T) {
	m := NewManager(time.Minute)
	old := &replBox{}
	a, _ := m.Create(bg, "", "alice", "", false, "", 0, false, old)
	if _, err := m.Resume(a.Room, a.PeerID, a.Resume, old); err != nil || old.closed != 0 {
		t.Fatalf("same connection: err %v, closed %d", err, old.closed)
	}
	if _, err := m.Resume(a.Room, a.PeerID, a.Resume, &box{}); err != nil || old.closed != 1 {
		t.Fatalf("new connection: err %v, old closed %d times, want 1", err, old.closed)
	}
}

func TestProbe(t *testing.T) {
	m := NewManager(time.Minute)
	now := time.Unix(1_000_000, 0)
	m.now = func() time.Time { return now }

	a := &box{}
	sa, _ := m.Create(bg, pw, "alice", "ka", true, "", 0, false, a)
	so, _ := m.Create(bg, "", "open", "ko", true, "", 0, false, &box{})

	if !m.Probe(sa.Room, pw) {
		t.Fatal("probe with right password failed")
	}
	if m.Probe(sa.Room, "wrong password") || m.Probe(sa.Room, "") {
		t.Fatal("probe with wrong password succeeded")
	}
	if !m.Probe(so.Room, "") || !m.Probe(so.Room, "anything") {
		t.Fatal("probe on open room failed")
	}
	if m.Probe("ZZZZZZZZ", pw) {
		t.Fatal("probe on missing room succeeded")
	}
	if m.Count() != 2 || len(a.all()) != 0 {
		t.Fatalf("probe touched state: count=%d msgs=%v", m.Count(), a.all())
	}

	// Probing an empty room inside EmptyGrace must not reset its expiry clock.
	m.Leave(sa.Room, sa.PeerID)
	now = now.Add(DefaultEmptyGrace - time.Second)
	if !m.Probe(sa.Room, pw) {
		t.Fatal("probe inside empty grace failed")
	}
	now = now.Add(2 * time.Second)
	m.Sweep()
	if m.Probe(sa.Room, pw) {
		t.Fatal("probe kept empty room alive past EmptyGrace")
	}
}

// MaxRooms stops Create once the server holds that many rooms; joining and
// hosted fixed rooms still work.
func TestMaxRooms(t *testing.T) {
	m := NewManager(time.Minute)
	m.MaxRooms = 2
	var seats []Seat
	for i := range 2 {
		s, err := m.Create(bg, pw, "alice", "", false, "", 0, false, &box{})
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		seats = append(seats, s)
	}
	if _, err := m.Create(bg, pw, "carol", "", false, "", 0, false, &box{}); err != ErrServerFull {
		t.Fatalf("third create: %v", err)
	}
	if ErrServerFull.Error() != proto.ErrRateLimited {
		t.Fatalf("ErrServerFull goes out as %q", ErrServerFull)
	}
	if _, err := m.Join(bg, seats[0].Room, pw, "bob", "", false, "", 0, &box{}); err != nil {
		t.Fatalf("join at the cap: %v", err)
	}
	if _, err := m.CreateFixed(bg, NewCode(), pw, "relay", "khost", true, "", 0, false, nil, &box{}); err != nil {
		t.Fatalf("hosted room at the cap: %v", err)
	}
}

func TestPasswordDeriveTimeoutAndContext(t *testing.T) {
	m := NewManager(time.Minute)
	sa, err := m.Create(bg, pw, "alice", "ka", true, "", 0, false, &box{})
	if err != nil {
		t.Fatal(err)
	}

	// Occupy all 4 Argon2 slots.
	for range cap(hashSem) {
		hashSem <- struct{}{}
	}
	released := false
	release := func() {
		if !released {
			released = true
			for range cap(hashSem) {
				<-hashSem
			}
		}
	}
	defer release()

	// Caller context expires while waiting for a slot.
	cctx, cancel := context.WithTimeout(bg, 25*time.Millisecond)
	defer cancel()
	if _, err := m.Join(cctx, sa.Room, pw, "bob", "", false, "", 0, &box{}); !errors.Is(err, ErrServerBusy) || err.Error() != proto.ErrRateLimited {
		t.Fatalf("join with full hashSem: %v", err)
	}
	if _, err := m.ProbeContext(cctx, sa.Room, pw); !errors.Is(err, ErrServerBusy) {
		t.Fatalf("probe with cancelled ctx: %v", err)
	}

	// derive's own timeout fires even when ctx has no deadline.
	oldTimeout := hashTimeout
	hashTimeout = 25 * time.Millisecond
	defer func() { hashTimeout = oldTimeout }()
	if _, err := m.Create(bg, pw, "carol", "", false, "", 0, false, &box{}); !errors.Is(err, ErrServerBusy) {
		t.Fatalf("create past hashTimeout: %v", err)
	}

	// Open rooms skip Argon2, so they still work while hashSem is full.
	so, err := m.Create(bg, "", "open", "", false, "", 0, false, &box{})
	if err != nil {
		t.Fatalf("open create while hashSem full: %v", err)
	}
	if _, err := m.Join(bg, so.Room, "", "bob", "", false, "", 0, &box{}); err != nil {
		t.Fatalf("open join while hashSem full: %v", err)
	}

	release()
	hashTimeout = oldTimeout
	if _, err := m.Join(bg, sa.Room, pw, "bob", "", false, "", 0, &box{}); err != nil {
		t.Fatalf("join after slots released: %v", err)
	}
}

type replaceableBox struct {
	box
	closed bool
}

func (b *replaceableBox) CloseWhenSent() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
}

func (b *replaceableBox) wasClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// JoinReplacing removes the named seat (proved by its resume token) as a
// normal leave before seating the newcomer, closes its outbox, keeps ownership
// if the replaced seat owned the room, and silently ignores wrong/other-room
// tokens.
func TestJoinReplacesSeat(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := NewManager(time.Minute)
	m.now = func() time.Time { return now }
	m.MinRelayBuild = 0
	m.MaxPeers = 2

	a1, bb := &replaceableBox{}, &replaceableBox{}
	a, err := m.Create(bg, pw, "alice", "ka", true, "", 0, false, a1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Join(bg, a.Room, pw, "bob", "kb", true, "", 0, bb)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Volunteer(a.Room, a.PeerID, true); err != nil {
		t.Fatal(err)
	}

	// Wrong token is ignored silently (here MaxPeers=2 rejects because no seat was removed).
	if _, err := m.JoinReplacing(bg, a.Room, pw, "alice", "ka", true, "", 0, &proto.ReplaceSeat{PeerID: a.PeerID, Token: "wrong"}, &box{}); err != ErrRoomFull {
		t.Fatalf("wrong token with full room: %v, want ErrRoomFull", err)
	}
	if a1.wasClosed() {
		t.Fatal("wrong token closed old outbox")
	}

	// Valid token replaces alice's online seat even at MaxPeers=2, closes its
	// outbox, announces peer-left + topology + peer-joined + owner, and keeps
	// ownership on the new seat without briefly electing bob.
	a2Box := &replaceableBox{}
	a2, err := m.JoinReplacing(bg, a.Room, pw, "alice", "ka", true, "", 0, &proto.ReplaceSeat{PeerID: a.PeerID, Token: a.Resume}, a2Box)
	if err != nil {
		t.Fatalf("replace join: %v", err)
	}
	if !a1.wasClosed() {
		t.Fatal("old outbox was not closed")
	}
	if a2.PeerID == a.PeerID {
		t.Fatal("new seat reused old peer ID")
	}
	if a2.Owner != a2.PeerID || ownerOf(m, a.Room) != a2.PeerID {
		t.Fatalf("owner = %q (room %q), want new alice %q", a2.Owner, ownerOf(m, a.Room), a2.PeerID)
	}
	if len(a2.Others) != 1 || a2.Others[0].PeerID != b.PeerID {
		t.Fatalf("new alice sees %+v, want only bob", a2.Others)
	}
	var sawLeft, sawJoined, sawNewOwner, sawBobOwner bool
	for _, msg := range bb.all() {
		switch v := msg.(type) {
		case proto.PeerLeft:
			if v.PeerID == a.PeerID {
				sawLeft = true
			}
		case proto.PeerJoined:
			if v.PeerID == a2.PeerID {
				if !sawLeft {
					t.Fatal("peer-joined sent before peer-left")
				}
				sawJoined = true
			}
		case proto.Owner:
			if v.PeerID == b.PeerID {
				sawBobOwner = true
			}
			if v.PeerID == a2.PeerID {
				sawNewOwner = true
			}
		}
	}
	if !sawLeft || !sawJoined || !sawNewOwner || sawBobOwner {
		t.Fatalf("bob msgs: left=%v joined=%v newOwner=%v bobOwner=%v", sawLeft, sawJoined, sawNewOwner, sawBobOwner)
	}
	if tp, ok := lastTopology(&bb.box); !ok || len(tp.Queue) != 0 {
		t.Fatalf("relay queue not cleared on replace: %+v", tp)
	}

	// Non-owner replacing own seat does not steal ownership.
	m.MaxPeers = 0
	b2Box := &replaceableBox{}
	b2, err := m.JoinReplacing(bg, a.Room, pw, "bob", "kb", true, "", 0, &proto.ReplaceSeat{PeerID: b.PeerID, Token: b.Resume}, b2Box)
	if err != nil {
		t.Fatal(err)
	}
	if !bb.wasClosed() {
		t.Fatal("bob's old outbox was not closed")
	}
	if b2.Owner != a2.PeerID || ownerOf(m, a.Room) != a2.PeerID {
		t.Fatalf("non-owner replace changed owner to %q", b2.Owner)
	}

	// Wrong token when room has space: ignored silently, join still succeeds
	// and old peer remains.
	c, err := m.JoinReplacing(bg, a.Room, pw, "carol", "kc", true, "", 0, &proto.ReplaceSeat{PeerID: b2.PeerID, Token: "nope"}, &box{})
	if err != nil {
		t.Fatalf("wrong token join failed: %v", err)
	}
	if b2Box.wasClosed() {
		t.Fatal("wrong token closed bob2")
	}
	_ = c

	// Token belonging to a peer in another room is ignored silently.
	otherBox := &replaceableBox{}
	other, err := m.Create(bg, pw, "dave", "kd", true, "", 0, false, otherBox)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.JoinReplacing(bg, a.Room, pw, "eve", "ke", true, "", 0, &proto.ReplaceSeat{PeerID: other.PeerID, Token: other.Resume}, &box{}); err != nil {
		t.Fatalf("other-room token join failed: %v", err)
	}
	if otherBox.wasClosed() {
		t.Fatal("cross-room replace closed peer in other room")
	}
	m.mu.Lock()
	_, daveStillThere := m.rooms[other.Room].peers[other.PeerID]
	m.mu.Unlock()
	if !daveStillThere {
		t.Fatal("cross-room replace removed peer from other room")
	}
}

// Owner replacing a disconnected seat keeps ownership within OwnerReturnWindow
// (even without an identity key), and loses it after OwnerReturnWindow even
// before Sweep runs.
func TestJoinReplacesDisconnectedOwner(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := NewManager(time.Hour)
	m.now = func() time.Time { return now }

	ba, bb := &box{}, &box{}
	a, _ := m.Create(bg, pw, "alice", "", false, "", 0, false, ba)
	b, _ := m.Join(bg, a.Room, pw, "bob", "", false, "", 0, bb)

	m.Disconnected(a.Room, a.PeerID, ba)
	now = now.Add(OwnerReturnWindow - time.Second)
	a2, err := m.JoinReplacing(bg, a.Room, pw, "alice", "", false, "", 0, &proto.ReplaceSeat{PeerID: a.PeerID, Token: a.Resume}, &box{})
	if err != nil || a2.Owner != a2.PeerID {
		t.Fatalf("within window: owner=%q err=%v, want new alice", a2.Owner, err)
	}

	// Past OwnerReturnWindow (without Sweep): ownership passes on instead of
	// staying with alice.
	a2Box := &box{}
	a2, _ = m.Resume(a.Room, a2.PeerID, a2.Resume, a2Box)
	m.Disconnected(a.Room, a2.PeerID, a2Box)
	now = now.Add(OwnerReturnWindow + time.Second)
	a3, err := m.JoinReplacing(bg, a.Room, pw, "alice", "", false, "", 0, &proto.ReplaceSeat{PeerID: a2.PeerID, Token: a2.Resume}, &box{})
	if err != nil {
		t.Fatal(err)
	}
	if a3.Owner != b.PeerID {
		t.Fatalf("past window: owner=%q, want bob %q", a3.Owner, b.PeerID)
	}
}
