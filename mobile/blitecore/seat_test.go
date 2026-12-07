package blitecore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"blite/internal/identity"
	"blite/internal/proto"
	"blite/internal/server"
	"blite/internal/sigclient"
)

type nopListener struct{}

func (nopListener) OnEvent(string)               {}
func (nopListener) OnVideo(string, []byte, bool) {}
func (nopListener) OnAudio(string, []byte)       {}

// firstMessages is a signaling server that keeps the first message of
// each connection and hangs up.
func firstMessages(t *testing.T) (url string, got func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var msgs [][]byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		_, b, err := ws.Read(context.Background())
		if err != nil {
			return
		}
		mu.Lock()
		msgs = append(msgs, b)
		mu.Unlock()
	}))
	t.Cleanup(ts.Close)
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws", func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return msgs
	}
}

// Create and Join prove the identity key: servers don't let an unproven
// key own a room.
func TestSeatProvesIdentity(t *testing.T) {
	url, got := firstMessages(t)
	c, err := NewClient(t.TempDir(), "0.1.0 vc0", "go test", nopListener{})
	if err != nil {
		t.Fatal(err)
	}
	defer identity.SetDir("")
	if c.Join(url, "7K3Q-X9MD", "pw", "phone", false) == nil {
		t.Fatal("joined a server that hung up")
	}
	if c.Create(url, "pw", "phone", false) == nil {
		t.Fatal("created on a server that hung up")
	}
	msgs := got()
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
	for i, want := range []struct{ typ, room string }{{proto.TJoin, "7K3QX9MD"}, {proto.TCreate, ""}} {
		var m struct {
			T, IDKey, IDProof string
			IDTime            int64
		}
		if err := json.Unmarshal(msgs[i], &m); err != nil {
			t.Fatal(err)
		}
		if m.T != want.typ || m.IDKey != c.PublicKey() || m.IDProof == "" {
			t.Fatalf("%s: t=%q idKey=%q proof=%q", want.typ, m.T, m.IDKey, m.IDProof)
		}
		sig, err := base64.StdEncoding.DecodeString(m.IDProof)
		if err != nil {
			t.Fatal(err)
		}
		msg := proto.IDProofMessage(proto.ProofHost(url), want.typ, want.room, m.IDTime, m.IDKey)
		if err := identity.Verify(m.IDKey, proto.IDProofPurpose, msg, sig); err != nil {
			t.Errorf("%s: proof doesn't verify: %v", want.typ, err)
		}
	}
}

// A link that says the room is encrypted isn't joined in a plain room.
func TestJoinRefusesPlainRoomForE2EELink(t *testing.T) {
	s := server.New(server.Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ts := httptest.NewServer(s)
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	k := identity.Ephemeral()
	owner, err := sigclient.Create(context.Background(), url, proto.Create{Password: "correct horse", Name: "desk", IDKey: k.Public()}, sigclient.Options{Identity: k})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Leave()
	if owner.Welcome.E2EE {
		t.Fatal("the room is encrypted")
	}
	c, err := NewClient(t.TempDir(), "0.1.0 vc0", "go test", nopListener{})
	if err != nil {
		t.Fatal(err)
	}
	defer identity.SetDir("")
	if err := c.Join(url, owner.Welcome.Room, "correct horse", "phone", true); !errors.Is(err, errE2EEDowngrade) {
		t.Fatalf("Join of a plain room for an e2ee link = %v, want %v", err, errE2EEDowngrade)
	}
	if err := c.Join(url, owner.Welcome.Room, "correct horse", "phone", false); err != nil {
		t.Fatalf("Join of a plain room for a plain link: %v", err)
	}
	c.Leave()
}
