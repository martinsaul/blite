package room

import (
	"slices"
	"testing"
	"time"

	"blite/internal/proto"
)

func encryptedMsgs(b *box) int {
	n := 0
	for _, m := range b.all() {
		if _, ok := m.(proto.Encrypted); ok {
			n++
		}
	}
	return n
}

func e2eeOf(m *Manager, code string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rooms[code].e2ee
}

// Only the owner turns encryption on; everyone is told once; asking again
// changes nothing; new members are seated encrypted and old builds are kept
// out from then on.
func TestEncryptOwnerOnly(t *testing.T) {
	m := NewManager(time.Minute)
	ba, bb := &box{}, &box{}
	a, _ := m.Create(bg, pw, "alice", "ka", true, "", proto.E2EEBuild, false, ba)
	b, _ := m.Join(bg, a.Room, pw, "bob", "kb", true, "", proto.E2EEBuild, bb)
	if err := m.Encrypt(a.Room, b.PeerID); err != ErrNotOwner {
		t.Fatalf("bob encrypted: %v", err)
	}
	if e2eeOf(m, a.Room) || encryptedMsgs(ba)+encryptedMsgs(bb) != 0 {
		t.Fatal("a refused encrypt changed the room")
	}
	if err := m.Encrypt(a.Room, a.PeerID); err != nil {
		t.Fatal(err)
	}
	if !e2eeOf(m, a.Room) || encryptedMsgs(ba) != 1 || encryptedMsgs(bb) != 1 {
		t.Fatalf("after encrypt: e2ee %v, alice told %d, bob told %d", e2eeOf(m, a.Room), encryptedMsgs(ba), encryptedMsgs(bb))
	}
	if err := m.Encrypt(a.Room, a.PeerID); err != nil || encryptedMsgs(ba) != 2 || encryptedMsgs(bb) != 1 {
		t.Fatalf("again: %v, alice told %d, bob told %d", err, encryptedMsgs(ba), encryptedMsgs(bb))
	}
	if _, err := m.Join(bg, a.Room, pw, "old", "ko", true, "", proto.E2EEBuild-1, &box{}); err != ErrUpdateRequired {
		t.Fatalf("old build joined an encrypted room: %v", err)
	}
	c, err := m.Join(bg, a.Room, pw, "carol", "kc", true, "", proto.E2EEBuild, &box{})
	if err != nil || !c.E2EE {
		t.Fatalf("join after encrypt: %+v %v", c, err)
	}
	rb, err := m.Resume(a.Room, b.PeerID, b.Resume, bb)
	if err != nil || !rb.E2EE {
		t.Fatalf("resume after encrypt: %+v %v", rb, err)
	}
}

// A member whose build can't encrypt blocks the upgrade, even while its
// slot waits for a resume; the owner learns who.
func TestEncryptBlockedByOldBuild(t *testing.T) {
	m := NewManager(time.Minute)
	ba, bb, bc := &box{}, &box{}, &box{}
	a, _ := m.Create(bg, pw, "alice", "ka", true, "", proto.E2EEBuild, false, ba)
	b, _ := m.Join(bg, a.Room, pw, "bob", "kb", true, "", proto.E2EEBuild-1, bb)
	c, _ := m.Join(bg, a.Room, pw, "carol", "kc", true, "", 0, bc)
	m.Disconnected(a.Room, c.PeerID, bc)
	err := m.Encrypt(a.Room, a.PeerID)
	blocked, ok := err.(*E2EEBlocked)
	if !ok || !slices.Equal(blocked.Peers, []string{b.PeerID, c.PeerID}) || err.Error() != proto.ErrE2EEUnsupported {
		t.Fatalf("encrypt with old builds: %#v", err)
	}
	if e2eeOf(m, a.Room) || encryptedMsgs(ba) != 0 {
		t.Fatal("a blocked encrypt changed the room")
	}
	m.Leave(a.Room, b.PeerID)
	m.Leave(a.Room, c.PeerID)
	if err := m.Encrypt(a.Room, a.PeerID); err != nil || !e2eeOf(m, a.Room) {
		t.Fatalf("encrypt once they left: %v", err)
	}
}

// Encryption survives a snapshot, and an older (plain) snapshot loaded over
// a restored encrypted room doesn't turn it off.
func TestEncryptSnapshot(t *testing.T) {
	src := NewManager(time.Minute)
	a, _ := src.Create(bg, pw, "alice", "ka", true, "", proto.E2EEBuild, false, &box{})
	plain, _ := src.Snapshot()
	if err := src.Encrypt(a.Room, a.PeerID); err != nil {
		t.Fatal(err)
	}
	if !e2eeOf(restoreAll(t, src), a.Room) {
		t.Fatal("encryption lost in a snapshot round trip")
	}
	enc, _ := src.Snapshot()
	dst := NewManager(time.Minute)
	if _, err := dst.Restore(enc); err != nil {
		t.Fatal(err)
	}
	if n, err := dst.Restore(plain); err != nil || n != 1 {
		t.Fatalf("reload: %d %v", n, err)
	}
	if !e2eeOf(dst, a.Room) {
		t.Fatal("an older snapshot turned encryption off")
	}
}
