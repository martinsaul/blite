package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"blite/internal/proto"
	"blite/internal/ratelimit"
	"blite/internal/room"
)

// Upload speed tests for relay volunteers. The server measures, so a
// modified client can't make itself a bigger relay by claiming a fast
// upload: a volunteer asks over signaling (proto.TSpeedTest), gets a
// one-time token bound to its seat, and uploads for a few seconds to
// proto.SpeedTestPath. The server times what arrives (after a warm-up for
// TCP slow start) and records it on the member for the planner. Limits of
// their own: per member, per address, and a few at once so the server's
// link isn't saturated.
const (
	speedTokenTTL = time.Minute
	speedWarmup   = 500 * time.Millisecond // slow start: not counted
	speedMaxTime  = 6 * time.Second        // reading stops here
	// speedMinTime is the least measured time after the warm-up: a body
	// that arrives faster was buffered on the way (a proxy), not timed.
	speedMinTime  = time.Second
	speedMaxBytes = 64 << 20
	speedAtOnce   = 4
	speedEvery    = 10 * time.Minute // one test per member, and per address, this often
	speedRetry    = "10"             // seconds, when speedAtOnce are running
)

type speedGrant struct {
	room, peer string
	until      time.Time
}

type speedTests struct {
	mu     sync.Mutex
	grants map[string]speedGrant // token -> the seat it measures
	peer   *ratelimit.Window     // grants per member
	ip     *ratelimit.Window     // uploads per address
	sem    chan struct{}         // uploads being read
}

func newSpeedTests() *speedTests {
	return &speedTests{
		grants: map[string]speedGrant{},
		peer:   ratelimit.New(1, speedEvery),
		ip:     ratelimit.New(1, speedEvery),
		sem:    make(chan struct{}, speedAtOnce),
	}
}

// grant issues a token for one test by peer, a volunteer of room.
func (st *speedTests) grant(rooms *room.Manager, code, peer string, now time.Time) (string, string) {
	if !rooms.Volunteering(code, peer) {
		return "", proto.ErrBadRequest
	}
	key := code + "/" + peer
	if st.peer.Blocked(key) {
		return "", proto.ErrRateLimited
	}
	st.peer.Add(key)
	var b [16]byte
	rand.Read(b[:])
	tok := hex.EncodeToString(b[:])
	st.mu.Lock()
	st.grants[tok] = speedGrant{room: code, peer: peer, until: now.Add(speedTokenTTL)}
	st.mu.Unlock()
	return tok, ""
}

// take uses up token.
func (st *speedTests) take(tok string, now time.Time) (speedGrant, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	g, ok := st.grants[tok]
	delete(st.grants, tok)
	return g, ok && now.Before(g.until)
}

// sweep drops expired tokens and idle limits.
func (st *speedTests) sweep(now time.Time) {
	st.mu.Lock()
	for tok, g := range st.grants {
		if !now.Before(g.until) {
			delete(st.grants, tok)
		}
	}
	st.mu.Unlock()
	st.peer.Sweep()
	st.ip.Sweep()
}

func (s *Server) handleSpeedTest(w http.ResponseWriter, r *http.Request) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		http.Error(w, "no token", http.StatusUnauthorized)
		return
	}
	ip := s.clientKey(r)
	if s.speed.ip.Blocked(ip) {
		http.Error(w, "too many tests", http.StatusTooManyRequests)
		return
	}
	select {
	case s.speed.sem <- struct{}{}:
		defer func() { <-s.speed.sem }()
	default:
		w.Header().Set("Retry-After", speedRetry)
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	g, ok := s.speed.take(tok, time.Now())
	if !ok {
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	}
	s.speed.ip.Add(ip)
	start := time.Now()
	http.NewResponseController(w).SetReadDeadline(start.Add(speedMaxTime))
	kbps, ok := measureUpload(r.Body, start)
	if !ok {
		http.Error(w, "upload too short to measure", http.StatusBadRequest)
		return
	}
	if err := s.rooms.SetSpeed(g.room, g.peer, kbps); err != nil {
		http.Error(w, "not in the room", http.StatusGone)
		return
	}
	s.cfg.Log.Info("speed test", "room", g.room, "peer", g.peer, "kbps", kbps)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(proto.SpeedTestResult{Kbps: kbps})
}

// measureUpload reads body until it ends, speedMaxTime after start, or
// speedMaxBytes, and returns the rate in kbit/s of what arrived after
// speedWarmup; false if that was too short to tell.
func measureUpload(body io.Reader, start time.Time) (int, bool) {
	buf := make([]byte, 32<<10)
	warm := start.Add(speedWarmup)
	var total, counted int64
	var last time.Time
	for total < speedMaxBytes {
		n, err := body.Read(buf)
		now := time.Now()
		total += int64(n)
		if n > 0 && now.After(warm) {
			counted += int64(n)
			last = now
		}
		if err != nil || now.Sub(start) >= speedMaxTime {
			break
		}
	}
	span := last.Sub(warm)
	if counted == 0 || span < speedMinTime {
		return 0, false
	}
	return int(float64(counted) * 8 / 1000 / span.Seconds()), true
}
