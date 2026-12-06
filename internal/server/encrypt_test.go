package server

import (
	"testing"

	"blite/internal/proto"
)

// Over the wire: a non-owner's encrypt is refused, an old build blocks it
// by name, and the owner's encrypt reaches every member.
func TestEncryptMessage(t *testing.T) {
	_, url := newTestServer(t)
	meta := func(b int) *proto.ClientMeta { return &proto.ClientMeta{AppVersion: "0.1.0", Build: b} }
	a := dial(t, url)
	a.send(proto.Create{T: proto.TCreate, Password: pw, Name: "alice", IDKey: "ka", Client: meta(proto.E2EEBuild)})
	wa := a.expect(proto.TWelcome)
	room := wa["room"].(string)
	if wa["e2ee"] != nil {
		t.Fatalf("plain room welcomed as encrypted: %v", wa)
	}
	b := dial(t, url)
	b.send(proto.Join{T: proto.TJoin, Room: room, Password: pw, Name: "bob", IDKey: "kb", Client: meta(proto.E2EEBuild)})
	b.expect(proto.TWelcome)
	a.expect(proto.TPeerJoined)
	old := dial(t, url)
	old.send(proto.Join{T: proto.TJoin, Room: room, Password: pw, Name: "old", IDKey: "ko", Client: meta(proto.E2EEBuild - 1)})
	wo := old.expect(proto.TWelcome)
	a.expect(proto.TPeerJoined)
	b.expect(proto.TPeerJoined)

	b.send(proto.Encrypt{T: proto.TEncrypt})
	if e := b.expect(proto.TError); e["code"] != proto.ErrNotOwner {
		t.Fatalf("bob's encrypt: %v", e)
	}
	a.send(proto.Encrypt{T: proto.TEncrypt})
	e := a.expect(proto.TError)
	if peers, _ := e["peers"].([]any); e["code"] != proto.ErrE2EEUnsupported || len(peers) != 1 || peers[0] != wo["peerId"] {
		t.Fatalf("encrypt with an old build in the room: %v", e)
	}
	old.send(proto.Leave{T: proto.TLeave})
	a.expect(proto.TPeerLeft)
	b.expect(proto.TPeerLeft)
	a.send(proto.Encrypt{T: proto.TEncrypt})
	a.expect(proto.TEncrypted)
	b.expect(proto.TEncrypted)

	c := dial(t, url)
	c.send(proto.Join{T: proto.TJoin, Room: room, Password: pw, Name: "carol", IDKey: "kc", Client: meta(proto.E2EEBuild)})
	if wc := c.expect(proto.TWelcome); wc["e2ee"] != true {
		t.Fatalf("joined an upgraded room unencrypted: %v", wc)
	}
}
