package blitecore

import (
	"encoding/json"
	"testing"
)

func TestParseJoin(t *testing.T) {
	for _, c := range []struct{ in, server, wantServer, room, pw string }{
		{"https://bellion.app/j/K7PQ2M4X#s3cret", "", "wss://bellion.app/ws", "K7PQ2M4X", "s3cret"},
		{"bshare://join/K7PQ2M4X#pw", "", DefaultServer, "K7PQ2M4X", "pw"},
		{"bshare://join/K7PQ2M4X?server=ws%3A%2F%2F10.0.2.2%3A8099#pw", "", "ws://10.0.2.2:8099/ws", "K7PQ2M4X", "pw"},
		{"K7PQ-2M4X#pw", "ws://10.0.2.2:8099/ws", "ws://10.0.2.2:8099/ws", "K7PQ2M4X", "pw"},
		{"k7pq-2m4x", "", DefaultServer, "K7PQ2M4X", ""},
	} {
		s, err := ParseJoin(c.in, c.server)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		var got struct{ Server, Room, Password string }
		json.Unmarshal([]byte(s), &got)
		if got.Server != c.wantServer || got.Room != c.room || got.Password != c.pw {
			t.Errorf("%s: got %+v", c.in, got)
		}
	}
	if _, err := ParseJoin("ftp://x/j/AB", ""); err == nil {
		t.Error("bad scheme accepted")
	}
}
