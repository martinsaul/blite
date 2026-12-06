package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"blite/internal/proto"
)

// paced is an upload body that sends at most rate bytes/s for dur.
type paced struct {
	rate  float64
	dur   time.Duration
	start time.Time
	sent  int64
}

func (p *paced) Read(b []byte) (int, error) {
	if p.start.IsZero() {
		p.start = time.Now()
	}
	for {
		el := time.Since(p.start)
		if el >= p.dur {
			return 0, io.EOF
		}
		if n := min(int64(p.rate*el.Seconds())-p.sent, int64(len(b)), 16<<10); n > 0 {
			p.sent += n
			return int(n), nil
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// speedSeat seats name in room (creating it when room is "") and returns
// its client, room code and peer ID.
func speedSeat(t *testing.T, url, room, name string) (*client, string, string) {
	t.Helper()
	c := dial(t, url)
	cm := &proto.ClientMeta{Platform: "linux", AppVersion: "0.1.0", Build: proto.E2EEBuild}
	if room == "" {
		c.send(proto.Create{T: proto.TCreate, Password: pw, Name: name, Client: cm})
	} else {
		c.send(proto.Join{T: proto.TJoin, Room: room, Password: pw, Name: name, Client: cm})
	}
	w := c.expect(proto.TWelcome)
	return c, w["room"].(string), w["peerId"].(string)
}

// speedToken asks for a test over signaling and returns the token, or the
// error code.
func speedToken(t *testing.T, c *client) (string, string) {
	t.Helper()
	c.send(proto.SpeedTest{T: proto.TSpeedTest})
	for {
		switch m := c.recv(); m["t"] {
		case proto.TSpeedTest:
			return m["token"].(string), ""
		case proto.TError:
			return "", m["code"].(string)
		}
	}
}

func postSpeed(t *testing.T, base, tok string, body io.Reader) (int, proto.SpeedTestResult) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+proto.SpeedTestPath, body)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("X-Upload-Kbps", "900000") // a claim: ignored
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var r proto.SpeedTestResult
	json.NewDecoder(res.Body).Decode(&r)
	return res.StatusCode, r
}

// The server times a throttled upload within 15% and records it on the
// volunteer; what the client claims doesn't count.
func TestSpeedTestMeasures(t *testing.T) {
	s, url := newTestServer(t)
	base := "http" + strings.TrimPrefix(url, "ws")
	a, room, alice := speedSeat(t, url, "", "alice")
	a.send(proto.RelayVolunteer{T: proto.TRelayVolunteer, On: true})
	tok, code := speedToken(t, a)
	if code != "" {
		t.Fatal(code)
	}
	const kbps = 20_000
	st, r := postSpeed(t, base, tok, &paced{rate: kbps * 1000 / 8, dur: 2500 * time.Millisecond})
	if st != http.StatusOK {
		t.Fatalf("status %d", st)
	}
	if r.Kbps < kbps*85/100 || r.Kbps > kbps*115/100 {
		t.Fatalf("measured %d kbit/s, sent %d", r.Kbps, kbps)
	}
	if got := s.rooms.Speed(room, alice); got != r.Kbps {
		t.Fatalf("recorded %d, measured %d", got, r.Kbps)
	}
	t.Logf("sent %d kbit/s, measured %d", kbps, r.Kbps)

	// A claim in caps is refused outright.
	a.send(proto.Caps{T: proto.TCaps, UpKbps: 900_000, UpSource: "speedtest"})
	for {
		if m := a.recv(); m["t"] == proto.TError {
			if m["code"] != proto.ErrBadRequest {
				t.Fatalf("caps claim: %v", m)
			}
			break
		}
	}
	if got := s.rooms.Speed(room, alice); got != r.Kbps {
		t.Fatalf("speed changed by a claim: %d", got)
	}
}

// Tests are bound to a volunteer's seat by a one-time token, limited per
// member, per address and in number at once, and a body that arrives in
// one burst (buffered on the way) isn't taken as a measurement.
func TestSpeedTestLimits(t *testing.T) {
	s, url := newTestServer(t)
	base := "http" + strings.TrimPrefix(url, "ws")
	a, room, alice := speedSeat(t, url, "", "alice")
	b, _, bob := speedSeat(t, url, room, "bob")

	if _, code := speedToken(t, a); code != proto.ErrBadRequest {
		t.Fatalf("non-volunteer got a token: %q", code)
	}
	a.send(proto.RelayVolunteer{T: proto.TRelayVolunteer, On: true})
	b.send(proto.RelayVolunteer{T: proto.TRelayVolunteer, On: true})
	tokA, _ := speedToken(t, a)
	if _, code := speedToken(t, a); code != proto.ErrRateLimited {
		t.Fatalf("second token within the period: %q", code)
	}
	tokB, _ := speedToken(t, b)

	if st, _ := postSpeed(t, base, "", strings.NewReader("x")); st != http.StatusUnauthorized {
		t.Fatalf("no token: %d", st)
	}
	if st, _ := postSpeed(t, base, "nope", strings.NewReader("x")); st != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", st)
	}
	// All slots busy: refused, and the token still good.
	for range speedAtOnce {
		s.speed.sem <- struct{}{}
	}
	if st, _ := postSpeed(t, base, tokA, strings.NewReader("x")); st != http.StatusServiceUnavailable {
		t.Fatalf("over the concurrency cap: %d", st)
	}
	for range speedAtOnce {
		<-s.speed.sem
	}
	// Everything at once: too short to time.
	if st, _ := postSpeed(t, base, tokA, bytes.NewReader(make([]byte, 4<<20))); st != http.StatusBadRequest {
		t.Fatalf("burst: %d", st)
	}
	if s.rooms.Speed(room, alice) != 0 {
		t.Fatal("burst recorded")
	}
	if _, ok := s.speed.take(tokA, time.Now()); ok {
		t.Fatal("token used twice")
	}
	// Bob's own token, from the same address within the period.
	if st, _ := postSpeed(t, base, tokB, strings.NewReader("x")); st != http.StatusTooManyRequests {
		t.Fatalf("second test from one address: %d", st)
	}
	if s.rooms.Speed(room, bob) != 0 {
		t.Fatal("rate-limited test recorded")
	}

	// Tokens expire, and sweeps drop them.
	tok, _ := s.speed.grant(s.rooms, room, bob, time.Now().Add(-2*speedTokenTTL))
	if _, ok := s.speed.take(tok, time.Now()); ok {
		t.Fatal("expired token taken")
	}
	s.speed.grants["old"] = speedGrant{until: time.Now().Add(-time.Second)}
	s.speed.sweep(time.Now())
	if len(s.speed.grants) != 1 { // tokB, unused
		t.Fatalf("grants after sweep: %d", len(s.speed.grants))
	}
}
