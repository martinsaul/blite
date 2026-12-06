package room

import (
	"strings"
	"testing"
	"time"

	"blite/internal/proto"
)

// addrBox is a box whose client comes from addr (addressed).
type addrBox struct {
	box
	addr string
}

func (b *addrBox) Addr() string { return b.addr }

func from(addr string) *addrBox { return &addrBox{addr: addr} }

// A ban also bars the banned member's IPv4 address, whatever key comes back
// from it, and members already in the room on it can't resume.
func TestBanBarsIPv4(t *testing.T) {
	m := NewManager(time.Minute)
	a, _ := m.Create(bg, pw, "alice", "ka", true, "", 0, false, from("192.0.2.1"))
	b, _ := m.Join(bg, a.Room, pw, "bob", "kb", true, "", 0, from("198.51.100.7"))
	dc := from("198.51.100.7")
	d, _ := m.Join(bg, a.Room, pw, "dave", "kd", true, "", 0, dc)
	if err := m.Kick(a.Room, a.PeerID, b.PeerID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Join(bg, a.Room, pw, "bob2", "kfresh", true, "", 0, from("198.51.100.7")); err != ErrBanned {
		t.Fatalf("fresh key from the banned address: %v", err)
	}
	if _, err := m.Join(bg, a.Room, pw, "bob3", "", false, "", 0, from("::ffff:198.51.100.7")); err != ErrBanned {
		t.Fatalf("no key, mapped address: %v", err)
	}
	// Claiming the owner's key without proving it doesn't get around it.
	if _, err := m.Join(bg, a.Room, pw, "alice?", "ka", false, "", 0, from("198.51.100.7")); err != ErrBanned {
		t.Fatalf("unproven owner key from the banned address: %v", err)
	}
	if _, err := m.Join(bg, a.Room, pw, "carol", "kc", true, "", 0, from("198.51.100.8")); err != nil {
		t.Fatalf("another address: %v", err)
	}
	m.Disconnected(a.Room, d.PeerID, dc)
	if _, err := m.Resume(a.Room, d.PeerID, d.Resume, from("198.51.100.7")); err != ErrResumeFailed {
		t.Fatalf("resume from the banned address: %v", err)
	}
	if _, err := m.Resume(a.Room, d.PeerID, d.Resume, from("203.0.113.9")); err != nil {
		t.Fatalf("resume from another address: %v", err)
	}
}

// For IPv6 a ban bars the whole /64.
func TestBanBarsIPv6Slash64(t *testing.T) {
	m := NewManager(time.Minute)
	a, _ := m.Create(bg, pw, "alice", "ka", true, "", 0, false, from("2001:db8:9::1"))
	b, _ := m.Join(bg, a.Room, pw, "bob", "kb", true, "", 0, from("2001:db8:1:2::5"))
	if err := m.Kick(a.Room, a.PeerID, b.PeerID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Join(bg, a.Room, pw, "bob2", "kb2", true, "", 0, from("2001:db8:1:2:ffff:1:2:3")); err != ErrBanned {
		t.Fatalf("same /64: %v", err)
	}
	if _, err := m.Join(bg, a.Room, pw, "bob3", "kb3", true, "", 0, from("2001:db8:1:3::5")); err != nil {
		t.Fatalf("another /64: %v", err)
	}
}

// The owner behind the same NAT as a banned member is never locked out:
// resuming, rejoining with its proven key or replacing its slot, and
// coming back to a held room. The hosted relay rejoining isn't either.
func TestBanIPSparesOwner(t *testing.T) {
	m := NewManager(time.Minute)
	nat := "198.51.100.7"
	ba := from(nat)
	a, _ := m.Create(bg, pw, "alice", "ka", true, "", 0, false, ba)
	b, _ := m.Join(bg, a.Room, pw, "bob", "kb", true, "", 0, from(nat))
	if err := m.Kick(a.Room, a.PeerID, b.PeerID, true); err != nil {
		t.Fatal(err)
	}
	m.Disconnected(a.Room, a.PeerID, ba)
	a2, err := m.Resume(a.Room, a.PeerID, a.Resume, from(nat))
	if err != nil || a2.Owner != a.PeerID {
		t.Fatalf("owner resume: %v (owner %q)", err, a2.Owner)
	}
	if _, err := m.Join(bg, a.Room, pw, "alice", "ka", true, "", 0, from(nat)); err != nil {
		t.Fatalf("owner's second window: %v", err)
	}
	if _, err := m.Join(bg, a.Room, pw, "alice", "", false, "", 0, from(nat)); err != ErrBanned {
		t.Fatalf("keyless joiner on the owner's NAT: %v", err)
	}
	a3, err := m.JoinReplacing(bg, a.Room, pw, "alice", "ka", true, "", 0, &proto.ReplaceSeat{PeerID: a.PeerID, Token: a.Resume}, from(nat))
	if err != nil || a3.Owner != a3.PeerID {
		t.Fatalf("owner replacing its slot: %v (owner %q)", err, a3.Owner)
	}
	m.LeaveForUpdate(a.Room, a3.PeerID)
	if s, err := m.Join(bg, a.Room, pw, "alice", "ka", true, "", 0, from(nat)); err != nil || s.Owner != s.PeerID {
		t.Fatalf("owner back from an update: %v", err)
	}

	// A keyless owner comes back by replacing its slot.
	z, _ := m.Create(bg, pw, "zed", "", false, "", 0, false, from(nat))
	y, _ := m.Join(bg, z.Room, pw, "yan", "ky", true, "", 0, from(nat))
	m.Kick(z.Room, z.PeerID, y.PeerID, true)
	if s, err := m.JoinReplacing(bg, z.Room, pw, "zed", "", false, "", 0, &proto.ReplaceSeat{PeerID: z.PeerID, Token: z.Resume}, from(nat)); err != nil || s.Owner != s.PeerID {
		t.Fatalf("keyless owner replacing its slot: %v", err)
	}

	// Hosted room: the relay and the members who take ownership from it.
	h, _ := m.CreateFixed(bg, "7K3QX9MD", pw, "relay", "kr", true, "", 0, false, []string{"ko"}, from("192.0.2.50"))
	c, _ := m.Join(bg, h.Room, pw, "carol", "kc", true, "", 0, from(nat))
	if err := m.Kick(h.Room, h.PeerID, c.PeerID, true); err != nil {
		t.Fatal(err)
	}
	m.Leave(h.Room, h.PeerID)
	if _, err := m.CreateFixed(bg, "7K3QX9MD", pw, "relay", "kr", true, "", 0, false, []string{"ko"}, from(nat)); err != nil {
		t.Fatalf("host rejoining from the banned address: %v", err)
	}
	if _, err := m.Join(bg, h.Room, pw, "olga", "ko", true, "", 0, from(nat)); err != nil {
		t.Fatalf("listed owner from the banned address: %v", err)
	}
}

// The IP ban survives a restart, and the snapshot holds no address.
func TestSnapshotKeepsIPBan(t *testing.T) {
	m := NewManager(time.Minute)
	a, _ := m.Create(bg, pw, "alice", "ka", true, "", 0, false, from("192.0.2.1"))
	b, _ := m.Join(bg, a.Room, pw, "bob", "kb", true, "", 0, from("198.51.100.7"))
	c, _ := m.Join(bg, a.Room, pw, "carol", "kc", true, "", 0, from("2001:db8:1:2::5"))
	m.Kick(a.Room, a.PeerID, b.PeerID, true)
	m.Kick(a.Room, a.PeerID, c.PeerID, true)
	data, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, ip := range []string{"192.0.2.1", "198.51.100.7", "198.51.100", "2001:db8", "2001:0db8"} {
		if strings.Contains(string(data), ip) {
			t.Fatalf("snapshot holds %s: %s", ip, data)
		}
	}
	m2 := restoreAll(t, m)
	if _, err := m2.Join(bg, a.Room, pw, "bob2", "kfresh", true, "", 0, from("198.51.100.7")); err != ErrBanned {
		t.Fatalf("IPv4 ban lost: %v", err)
	}
	if _, err := m2.Join(bg, a.Room, pw, "carol2", "kfresh2", true, "", 0, from("2001:db8:1:2::9")); err != ErrBanned {
		t.Fatalf("IPv6 ban lost: %v", err)
	}
	if _, err := m2.Join(bg, a.Room, pw, "dave", "kd", true, "", 0, from("198.51.100.8")); err != nil {
		t.Fatalf("another address: %v", err)
	}
	// An older snapshot without IP bans still loads.
	old := strings.NewReplacer(`"bannedNets"`, `"x1"`, `"netKey"`, `"x2"`).Replace(string(data))
	if n, err := NewManager(time.Minute).Restore([]byte(old)); err != nil || n != 1 {
		t.Fatalf("old snapshot: %d %v", n, err)
	}
}
