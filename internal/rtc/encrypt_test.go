package rtc

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"blite/internal/identity"
	"blite/internal/proto"
	"blite/internal/server"
	"blite/internal/sigclient"
)

// An unencrypted room of three upgraded by its owner: everyone exchanges
// keys and then encrypts. During the changeover a sender's plain frames
// still play, until its first encrypted frame arrives (or plainWait runs
// out); after that, plain frames from it are dropped.
func TestEncryptChangeover(t *testing.T) {
	origDelay, origPlain := keySwitchDelay, plainWait
	keySwitchDelay, plainWait = 40*time.Millisecond, 3*time.Second
	defer func() { keySwitchDelay, plainWait = origDelay, origPlain }()

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	ctx := context.Background()
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}

	var upgraded atomic.Int32
	open := func(name string, sig *sigclient.Client, k identity.Key) *Mesh {
		m, err := New(sig, Options{Identity: k, Build: proto.E2EEBuild, Log: quiet, OnEncrypted: func() { upgraded.Add(1) }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return m
	}
	ak := identity.Ephemeral()
	asig, err := sigclient.Create(ctx, ws, proto.Create{Name: "alice", IDKey: ak.Public(), Client: cm}, sigclient.Options{Renew: -1})
	if err != nil {
		t.Fatal(err)
	}
	alice := open("alice", asig, ak)
	join := func(name string) (*Mesh, string) {
		k := identity.Ephemeral()
		sig, err := sigclient.Join(ctx, ws, proto.Join{Room: asig.Welcome.Room, Name: name, IDKey: k.Public(), Client: cm}, sigclient.Options{Renew: -1})
		if err != nil {
			t.Fatal(err)
		}
		return open(name, sig, k), sig.Welcome.PeerID
	}
	bob, bobID := join("bob")
	carol, carolID := join("carol")
	if alice.Encrypted() || bob.Encrypted() {
		t.Fatal("plain room encrypted")
	}
	plainAU := []byte{0, 0, 0, 1, 0x41, 10, 20, 30, 40}
	if !bytes.Equal(bob.encVideo(plainAU), plainAU) {
		t.Fatal("plain room encrypted video")
	}

	if err := alice.Encrypt(); err != nil {
		t.Fatal(err)
	}
	waitMesh(t, "everyone upgraded", 10*time.Second, func() bool { return upgraded.Load() == 3 })
	waitMesh(t, "everyone encrypts", 10*time.Second, func() bool {
		return alice.Sealing() && bob.Sealing() && carol.Sealing()
	})
	waitMesh(t, "alice holds bob's and carol's keys", 10*time.Second, func() bool {
		return alice.crypt.Load().ring.Has(bob.crypt.Load().sender().KID) && alice.crypt.Load().ring.Has(carol.crypt.Load().sender().KID)
	})

	// Before bob's first encrypted frame, his plain frames still play.
	if out, ok := alice.decVideo(bobID, "", plainAU); !ok || !bytes.Equal(out, plainAU) {
		t.Fatal("plain frame from bob dropped during the changeover")
	}
	sealed := bob.encVideo(plainAU)
	if bytes.Equal(sealed, plainAU) {
		t.Fatal("bob still sends plain video after the upgrade")
	}
	if out, ok := alice.decVideo(bobID, "", sealed); !ok || !bytes.Equal(out, plainAU) {
		t.Fatal("alice can't decrypt bob's video after the upgrade")
	}
	// From now on bob's plain frames, video or audio, are dropped.
	if _, ok := alice.decVideo(bobID, "", plainAU); ok {
		t.Fatal("plain video from bob played after his first encrypted frame")
	}
	if _, ok := alice.decAudio(bobID, []byte{1, 2, 3}); ok {
		t.Fatal("plain audio from bob played after his first encrypted frame")
	}
	if out, ok := alice.decAudio(bobID, bob.encAudio([]byte{1, 2, 3})); !ok || !bytes.Equal(out, []byte{1, 2, 3}) {
		t.Fatal("alice can't decrypt bob's audio after the upgrade")
	}
	// Carol hasn't sent anything encrypted yet: hers still play, until
	// plainWait runs out.
	if _, ok := alice.decVideo(carolID, "", plainAU); !ok {
		t.Fatal("plain frame from carol dropped during the changeover")
	}
	waitMesh(t, "changeover ends", 10*time.Second, func() bool {
		_, ok := alice.decVideo(carolID, "", plainAU)
		return !ok
	})
	if out, ok := alice.decVideo(carolID, "", carol.encVideo(plainAU)); !ok || !bytes.Equal(out, plainAU) {
		t.Fatal("alice can't decrypt carol's video after the changeover")
	}
}
