package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"blite/internal/identity"
	"blite/internal/proto"
	"blite/internal/room"
)

type syncLogBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncLogBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncLogBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncLogBuf) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

func makeProof(key identity.Key, host, op, roomCode string, idTime int64, idKey string) string {
	msg := proto.IDProofMessage(host, op, roomCode, idTime, idKey)
	return base64.StdEncoding.EncodeToString(key.Sign(proto.IDProofPurpose, msg))
}

func TestIDProofVerification(t *testing.T) {
	var logs syncLogBuf
	now := time.Unix(1_700_000_000, 0)
	s := New(Config{
		HostKey: "host-secret",
		Log:     slog.New(slog.NewTextHandler(&logs, nil)),
	})
	s.now = func() time.Time { return now }
	ts := httptest.NewServer(s)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	host := proto.ProofHost(wsURL + "/ws")

	kAlice := identity.Ephemeral()
	kBob := identity.Ephemeral()
	kOther := identity.Ephemeral()

	// 1. Valid proof on Create -> proven.
	a := dial(t, wsURL)
	t0 := now.Unix()
	a.send(proto.Create{
		T: proto.TCreate, Password: pw, Name: "alice",
		IDKey:   kAlice.Public(),
		IDTime:  t0,
		IDProof: makeProof(kAlice, host, proto.TCreate, "", t0, kAlice.Public()),
	})
	wa := a.expect(proto.TWelcome)
	code := wa["room"].(string)
	if !s.Rooms().PeerProven(code, wa["peerId"].(string)) {
		t.Fatal("valid create proof not marked proven")
	}
	if strings.Contains(logs.String(), "idproof") {
		t.Fatalf("unexpected idproof log on valid create: %s", logs.String())
	}

	// 2. Old-style join without proof -> unproven, seated, no idproof log.
	logs.Reset()
	old := dial(t, wsURL)
	old.send(proto.Join{T: proto.TJoin, Room: code, Password: pw, Name: "old", IDKey: kBob.Public()})
	wOld := old.expect(proto.TWelcome)
	if s.Rooms().PeerProven(code, wOld["peerId"].(string)) {
		t.Fatal("old join without proof marked proven")
	}
	if strings.Contains(logs.String(), "idproof") {
		t.Fatalf("unexpected idproof log on missing proof: %s", logs.String())
	}

	// 3. Valid proof on Join -> proven (even with unnormalized room input).
	logs.Reset()
	b := dial(t, wsURL)
	validSig := makeProof(kBob, host, proto.TJoin, code, t0, kBob.Public())
	b.send(proto.Join{
		T: proto.TJoin, Room: strings.ToLower(code[:4] + "-" + code[4:]), Password: pw, Name: "bob",
		IDKey: kBob.Public(), IDTime: t0, IDProof: validSig,
	})
	wb := b.expect(proto.TWelcome)
	if !s.Rooms().PeerProven(code, wb["peerId"].(string)) {
		t.Fatal("valid join proof not marked proven")
	}

	// 4. Replayed proof -> unproven, still seated, logged once without key/sig.
	logs.Reset()
	rep := dial(t, wsURL)
	rep.send(proto.Join{
		T: proto.TJoin, Room: code, Password: pw, Name: "bob-replay",
		IDKey: kBob.Public(), IDTime: t0, IDProof: validSig,
	})
	wRep := rep.expect(proto.TWelcome)
	if s.Rooms().PeerProven(code, wRep["peerId"].(string)) {
		t.Fatal("replayed proof marked proven")
	}
	out := logs.String()
	if !strings.Contains(out, "msg=idproof") || !strings.Contains(out, "replayed") {
		t.Fatalf("expected idproof replay log, got: %s", out)
	}
	if strings.Contains(out, kBob.Public()) || strings.Contains(out, validSig) {
		t.Fatalf("idproof log leaked key or signature: %s", out)
	}

	// 5. Invalid proofs (wrong host, stale past, stale future, wrong key, bad encoding)
	// all seat as unproven and log once at Info without leaking key/sig.
	kCase := identity.Ephemeral()
	badCases := []struct {
		name  string
		idKey string
		idT   int64
		sig   string
	}{
		{"wrong-host", kCase.Public(), t0, makeProof(kCase, "evil.example.com", proto.TJoin, code, t0, kCase.Public())},
		{"stale-past", kCase.Public(), t0 - 301, makeProof(kCase, host, proto.TJoin, code, t0-301, kCase.Public())},
		{"stale-future", kCase.Public(), t0 + 301, makeProof(kCase, host, proto.TJoin, code, t0+301, kCase.Public())},
		{"wrong-key", kCase.Public(), t0, makeProof(kOther, host, proto.TJoin, code, t0, kCase.Public())},
		{"bad-encoding", kCase.Public(), t0, "not-valid-base64!!!"},
	}
	for _, tc := range badCases {
		logs.Reset()
		c := dial(t, wsURL)
		c.send(proto.Join{
			T: proto.TJoin, Room: code, Password: pw, Name: tc.name,
			IDKey: tc.idKey, IDTime: tc.idT, IDProof: tc.sig,
		})
		w := c.expect(proto.TWelcome)
		if s.Rooms().PeerProven(code, w["peerId"].(string)) {
			t.Fatalf("%s: marked proven", tc.name)
		}
		got := logs.String()
		if strings.Count(got, "msg=idproof") != 1 {
			t.Fatalf("%s: expected 1 idproof log, got: %s", tc.name, got)
		}
		if strings.Contains(got, tc.idKey) || strings.Contains(got, tc.sig) {
			t.Fatalf("%s: log leaked key or signature: %s", tc.name, got)
		}
	}

	// 6. Valid proof on failed join (wrong password) does NOT poison the replay cache.
	kRetry := identity.Ephemeral()
	retrySig := makeProof(kRetry, host, proto.TJoin, code, t0, kRetry.Public())
	cBadPw := dial(t, wsURL)
	cBadPw.send(proto.Join{
		T: proto.TJoin, Room: code, Password: "wrong password", Name: "retry",
		IDKey: kRetry.Public(), IDTime: t0, IDProof: retrySig,
	})
	if e := cBadPw.expect(proto.TError); e["code"] != proto.ErrBadPassword {
		t.Fatalf("expected bad_password, got %v", e)
	}
	cGoodPw := dial(t, wsURL)
	cGoodPw.send(proto.Join{
		T: proto.TJoin, Room: code, Password: pw, Name: "retry",
		IDKey: kRetry.Public(), IDTime: t0, IDProof: retrySig,
	})
	wRetry := cGoodPw.expect(proto.TWelcome)
	if !s.Rooms().PeerProven(code, wRetry["peerId"].(string)) {
		t.Fatal("retry after failed password lost proven status")
	}

	// 7. Valid proof on CreateFixed -> proven.
	kRelay := identity.Ephemeral()
	fixedCode := room.NewCode()
	r := dial(t, wsURL)
	r.send(proto.Create{
		T: proto.TCreate, Room: fixedCode, HostKey: "host-secret", Password: pw, Name: "relay",
		IDKey:   kRelay.Public(),
		IDTime:  t0,
		IDProof: makeProof(kRelay, host, proto.TCreate, fixedCode, t0, kRelay.Public()),
		Owners:  []string{kAlice.Public()},
	})
	wr := r.expect(proto.TWelcome)
	if !s.Rooms().PeerProven(fixedCode, wr["peerId"].(string)) {
		t.Fatal("valid CreateFixed proof not marked proven")
	}
}

func TestIDProofPublicHostsAndPorts(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(Config{
		PublicHosts: []string{"Bellion.App", "share.example.com:8443"},
		Log:         slog.New(slog.NewTextHandler(&syncLogBuf{}, nil)),
	})
	s.now = func() time.Time { return now }
	ts := httptest.NewServer(s)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Client signs "bellion.app" (configured PublicHosts) while hitting 127.0.0.1:<port>.
	k1 := identity.Ephemeral()
	c1 := dial(t, wsURL)
	t0 := now.Unix()
	c1.send(proto.Create{
		T: proto.TCreate, Password: pw, Name: "alice",
		IDKey: k1.Public(), IDTime: t0,
		IDProof: makeProof(k1, "bellion.app", proto.TCreate, "", t0, k1.Public()),
	})
	w1 := c1.expect(proto.TWelcome)
	code := w1["room"].(string)
	if !s.Rooms().PeerProven(code, w1["peerId"].(string)) {
		t.Fatal("PublicHosts bellion.app not accepted")
	}

	// Client signs "share.example.com:8443" (configured PublicHosts with non-default port).
	k2 := identity.Ephemeral()
	c2 := dial(t, wsURL)
	c2.send(proto.Join{
		T: proto.TJoin, Room: code, Password: pw, Name: "bob",
		IDKey: k2.Public(), IDTime: t0,
		IDProof: makeProof(k2, "share.example.com:8443", proto.TJoin, code, t0, k2.Public()),
	})
	w2 := c2.expect(proto.TWelcome)
	if !s.Rooms().PeerProven(code, w2["peerId"].(string)) {
		t.Fatal("PublicHosts share.example.com:8443 not accepted")
	}

	// Request Host header with :443 also accepts proof signed without :443.
	k3 := identity.Ephemeral()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, wsURL+"/ws", &websocket.DialOptions{
		Host: "Example.ORG:443",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	c3 := &client{t: t, ws: ws}
	c3.send(proto.Join{
		T: proto.TJoin, Room: code, Password: pw, Name: "carol",
		IDKey: k3.Public(), IDTime: t0,
		IDProof: makeProof(k3, "example.org", proto.TJoin, code, t0, k3.Public()),
	})
	w3 := c3.expect(proto.TWelcome)
	if !s.Rooms().PeerProven(code, w3["peerId"].(string)) {
		t.Fatal("Host header with :443 did not accept portless proof")
	}
}

func TestIDProofOwnershipEndToEnd(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(Config{
		HostKey: "host-secret",
		Log:     slog.New(slog.NewTextHandler(&syncLogBuf{}, nil)),
	})
	s.now = func() time.Time { return now }
	ts := httptest.NewServer(s)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	host := proto.ProofHost(wsURL + "/ws")
	t0 := now.Unix()

	kAlice := identity.Ephemeral()
	kBob := identity.Ephemeral()

	// Owner return window: imposter claiming alice's key without proof cannot reclaim.
	a := dial(t, wsURL)
	a.send(proto.Create{
		T: proto.TCreate, Password: pw, Name: "alice",
		IDKey: kAlice.Public(), IDTime: t0,
		IDProof: makeProof(kAlice, host, proto.TCreate, "", t0, kAlice.Public()),
	})
	wa := a.expect(proto.TWelcome)
	code := wa["room"].(string)

	b := dial(t, wsURL)
	b.send(proto.Join{
		T: proto.TJoin, Room: code, Password: pw, Name: "bob",
		IDKey: kBob.Public(), IDTime: t0,
		IDProof: makeProof(kBob, host, proto.TJoin, code, t0, kBob.Public()),
	})
	b.expect(proto.TWelcome)

	a.send(proto.Leave{T: proto.TLeave, Reason: proto.LeaveUpdate})
	b.expect(proto.TPeerLeft)

	// Imposter joins claiming alice's key without proof.
	imp := dial(t, wsURL)
	imp.send(proto.Join{T: proto.TJoin, Room: code, Password: pw, Name: "eve", IDKey: kAlice.Public()})
	wImp := imp.expect(proto.TWelcome)
	if wImp["owner"] == wImp["peerId"] {
		t.Fatal("unproven imposter reclaimed ownership")
	}

	// Real alice joins with valid proof -> reclaims ownership.
	a2 := dial(t, wsURL)
	a2.send(proto.Join{
		T: proto.TJoin, Room: code, Password: pw, Name: "alice",
		IDKey: kAlice.Public(), IDTime: t0 + 1,
		IDProof: makeProof(kAlice, host, proto.TJoin, code, t0+1, kAlice.Public()),
	})
	wA2 := a2.expect(proto.TWelcome)
	if wA2["owner"] != wA2["peerId"] {
		t.Fatalf("proven alice did not reclaim ownership: owner=%v self=%v", wA2["owner"], wA2["peerId"])
	}

	// Hosted room: imposter claiming listed owner key without proof does not take ownership.
	kRelay := identity.Ephemeral()
	fixed := room.NewCode()
	relay := dial(t, wsURL)
	relay.send(proto.Create{
		T: proto.TCreate, Room: fixed, HostKey: "host-secret", Password: pw, Name: "relay",
		IDKey: kRelay.Public(), IDTime: t0,
		IDProof: makeProof(kRelay, host, proto.TCreate, fixed, t0, kRelay.Public()),
		Owners:  []string{kAlice.Public()},
	})
	wRelay := relay.expect(proto.TWelcome)

	imp2 := dial(t, wsURL)
	imp2.send(proto.Join{T: proto.TJoin, Room: fixed, Password: pw, Name: "eve", IDKey: kAlice.Public()})
	wImp2 := imp2.expect(proto.TWelcome)
	if wImp2["owner"] != wRelay["peerId"] {
		t.Fatalf("unproven imposter took hosted ownership: owner=%v, want relay %v", wImp2["owner"], wRelay["peerId"])
	}

	realOwner := dial(t, wsURL)
	realOwner.send(proto.Join{
		T: proto.TJoin, Room: fixed, Password: pw, Name: "alice",
		IDKey: kAlice.Public(), IDTime: t0,
		IDProof: makeProof(kAlice, host, proto.TJoin, fixed, t0, kAlice.Public()),
	})
	wOwner := realOwner.expect(proto.TWelcome)
	if wOwner["owner"] != wOwner["peerId"] {
		t.Fatalf("proven listed owner did not take hosted ownership: owner=%v self=%v", wOwner["owner"], wOwner["peerId"])
	}
}

func TestProofCacheCapAndSweep(t *testing.T) {
	c := newProofCache(3)
	k1 := proofKey{idKey: "k1", idTime: 100, room: "R1"}
	k2 := proofKey{idKey: "k2", idTime: 100, room: "R1"}
	k3 := proofKey{idKey: "k3", idTime: 100, room: "R1"}
	k4 := proofKey{idKey: "k4", idTime: 100, room: "R1"}

	if !c.Add(k1, 200, 100) || !c.Add(k2, 200, 100) || !c.Add(k3, 200, 100) {
		t.Fatal("initial adds failed")
	}
	if c.Add(k1, 200, 150) {
		t.Fatal("duplicate add within window succeeded")
	}
	// Adding k4 when at cap evicts oldest (k1).
	if !c.Add(k4, 300, 150) {
		t.Fatal("add at cap failed")
	}
	if len(c.entries) != 3 {
		t.Fatalf("cache grew past cap: %d", len(c.entries))
	}
	// Sweep at 250 expires k2 and k3, keeps k4.
	c.Sweep(250)
	if len(c.entries) != 1 {
		t.Fatalf("after sweep: %d entries, want 1", len(c.entries))
	}
	if c.Add(k4, 300, 250) {
		t.Fatal("k4 should still be live")
	}
	// After k4 expires, it can be re-added (timestamp check rejects old proofs on server).
	if !c.Add(k4, 400, 301) {
		t.Fatal("expired entry blocked re-add")
	}
}
