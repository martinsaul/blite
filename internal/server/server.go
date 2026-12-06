// Package server is blite-signal's HTTP surface: the /ws signaling socket, the
// /j/<code> join landing page and /healthz.
package server

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/time/rate"

	"blite/internal/proto"
	"blite/internal/ratelimit"
	"blite/internal/room"
	"blite/internal/turn"
)

const (
	maxMessage      = 64 << 10
	sendBuffer      = 64
	pingInterval    = 30 * time.Second // some proxies drop idle WebSockets after ~100 s
	idleTimeout     = 75 * time.Second // app-level liveness for clients sending proto.THeartbeat
	writeTimeout    = 10 * time.Second
	firstMsgTimeout = 10 * time.Second
	// A member may send another this many bytes a second (relayBurst at
	// once) through the server; past that its messages are dropped.
	relayRate    = 256 << 10
	relayBurst   = 1 << 20
	relaySenders = 64 // per-sender budgets a connection keeps before pruning idle ones
)

// Config controls a Server.
type Config struct {
	// SiteAliases are other host names of this server whose web pages
	// redirect to the canonical site (lower case).
	SiteAliases []string
	// PublicHosts are extra host names (lower case, optional :port) accepted
	// when verifying Create/Join identity proofs in addition to the request's
	// Host header, for setups where a reverse proxy rewrites Host.
	PublicHosts []string
	ResumeGrace time.Duration
	// TrustProxy makes the server take the client IP from CF-Connecting-IP /
	// X-Forwarded-For. Only enable it behind a reverse proxy that sets them.
	TrustProxy bool
	// TrustedProxies, when set, limits TrustProxy to requests whose TCP peer
	// is in one of these networks; anyone else's headers are ignored. In
	// X-Forwarded-For the client is the last address that isn't a trusted
	// proxy. Empty = trust the headers from every peer (the old behavior).
	TrustedProxies []netip.Prefix
	ICE            turn.Provider
	// MinCompatibleBuild refuses create/join from clients with a lower build
	// number (update_required). IMPORTANT: bump it ONLY for a breaking protocol
	// change; it locks out everyone below it. For anything else bump
	// MinRecommendedBuild: those clients still get in, with an update nudge.
	// 0 = accept any.
	MinCompatibleBuild int
	// MaxPeers caps room size (0 = no cap).
	MaxPeers int
	// MaxRooms caps how many rooms clients can create (0 = no cap).
	MaxRooms int
	// MaxConns caps total concurrent /ws connections (0 = no cap).
	MaxConns int
	// MaxConnsPerIP caps concurrent /ws connections per client IP (0 = no cap).
	MaxConnsPerIP       int
	MinRecommendedBuild int
	// HostKey lets a hosted relay create rooms with a fixed code
	// (proto.Create.Room). Empty = nobody can.
	HostKey string
	// DiscordClientID and DiscordSecret: the Discord app whose OAuth codes
	// POST /v1/discord/token exchanges for clients, so the secret never
	// ships in the app. Empty = the endpoint is off.
	DiscordClientID string
	DiscordSecret   string
	// DiscordPublicKey is the Ed25519 public key (64 hex chars) from the
	// Discord Developer Portal used to verify POST /v1/discord/interactions.
	// Empty = the interactions endpoint is off.
	DiscordPublicKey string
	// DiscordBotToken turns on following linked users' voice channels
	// through a bot on Discord's Gateway (with DiscordClientID and
	// DiscordSecret, for linking). DiscordLinksFile keeps the links
	// (default: discord-links.json next to StateFile; neither = memory
	// only). DiscordLinkRedirect is the OAuth redirect URI registered on
	// the Discord app (default https://bellion.app/v1/discord/linked).
	DiscordBotToken     string
	DiscordLinksFile    string
	DiscordLinkRedirect string
	// ReportDir stores client log reports (POST /v1/report). Empty = the
	// endpoint is off. ReportMaxBytes bounds total report storage on disk
	// (0 = DefaultReportMaxBytes).
	ReportDir      string
	ReportMaxBytes int64
	// UpdateURL and UpdateChannel: where the download page finds the latest
	// builds (molt). Empty UpdateURL = no download page.
	UpdateURL     string
	UpdateChannel string
	// UpdateKeys are the release signing keys the app trusts. The download
	// page only offers builds whose manifest verifies against them (none
	// without keys).
	UpdateKeys []ed25519.PublicKey
	// AndroidManifest is the URL of the Android app's manifest
	// (android.json, written by blite-ops aws/android-publish.sh) the
	// download page offers the APK from. Empty = no Android download.
	AndroidManifest string
	// StateFile keeps the rooms across restarts (LoadState, SaveState).
	// Run saves it every StateEvery (default 30 s). Empty = rooms live in
	// memory only.
	StateFile  string
	StateEvery time.Duration
	// DeferState starts the server deferred (bluegreen.go): no LoadState
	// and no SaveState until Adopt. main sets it from ShouldDefer.
	DeferState bool
	// Standby makes this server the warm standby (standby.go): /ws
	// through the Worker only on a failover or once ActiveFile exists;
	// LiveFile exists while it serves sessions of its own. Both default
	// to files next to StateFile ("active", StateFile+".live").
	// FailoverSecret authenticates FailoverHeader (empty = header ignored).
	Standby        bool
	FailoverSecret string
	ActiveFile     string
	LiveFile       string
	Log            *slog.Logger
}

// Server serves Blite signaling.
type Server struct {
	cfg             Config
	rooms           *room.Manager
	failIP          *ratelimit.Window
	failRoom        *ratelimit.Window
	createIP        *ratelimit.Window
	reportIP        *ratelimit.Window
	lookIP          *ratelimit.Window
	pwIP            *ratelimit.Window
	proofs          *proofCache
	now             func() time.Time
	mux             *http.ServeMux
	releases        *releases    // the download page (nil = off)
	android         *androidInfo // the Android APK on the download page (nil = off)
	discordPubKey   ed25519.PublicKey
	discord         *discordFollow            // nil = no Discord bot
	channelCheck    func(key, id string) bool // SetChannelCheck
	started         time.Time
	firstMsgTimeout time.Duration
	idleTimeout     time.Duration
	sweepEvery      time.Duration
	connMu          sync.Mutex
	conns           int
	connsIP         map[string]int
	speed           *speedTests
	reportMu        sync.Mutex
	reportSem       chan struct{} // reports being read and stored at once
	saveMu          sync.Mutex    // one SaveState at a time; guards blueGreen's mode changes
	standbyState
	blueGreen
}

// New returns a Server. Call Run to start background sweeps.
func New(cfg Config) *Server {
	if cfg.ResumeGrace == 0 {
		cfg.ResumeGrace = 60 * time.Second
	}
	if cfg.ICE == nil {
		cfg.ICE = turn.DefaultSTUN
	}
	if cfg.StateEvery == 0 {
		cfg.StateEvery = 30 * time.Second
	}
	if cfg.ReportMaxBytes == 0 {
		cfg.ReportMaxBytes = DefaultReportMaxBytes
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Standby && cfg.StateFile != "" {
		if cfg.ActiveFile == "" {
			cfg.ActiveFile = filepath.Join(filepath.Dir(cfg.StateFile), "active")
		}
		if cfg.LiveFile == "" {
			cfg.LiveFile = cfg.StateFile + ".live"
		}
	}
	if !cfg.Standby {
		cfg.ActiveFile, cfg.LiveFile = "", ""
	}
	s := &Server{
		cfg:             cfg,
		rooms:           room.NewManager(cfg.ResumeGrace),
		failIP:          ratelimit.New(5, 10*time.Minute),
		failRoom:        ratelimit.New(20, 10*time.Minute),
		createIP:        ratelimit.New(10, 10*time.Minute),
		reportIP:        ratelimit.New(20, time.Hour),
		lookIP:          ratelimit.New(120, time.Minute),
		pwIP:            ratelimit.New(30, time.Minute),
		proofs:          newProofCache(idProofCacheMax),
		now:             time.Now,
		mux:             http.NewServeMux(),
		started:         time.Now(),
		firstMsgTimeout: firstMsgTimeout,
		idleTimeout:     idleTimeout,
		sweepEvery:      5 * time.Second,
		connsIP:         map[string]int{},
		reportSem:       make(chan struct{}, maxReportsAtOnce),
		speed:           newSpeedTests(),
	}
	s.rooms.MaxPeers = cfg.MaxPeers
	s.rooms.MaxRooms = cfg.MaxRooms
	if cfg.DeferState {
		s.mode.Store(persistDeferred)
	}
	s.mux.HandleFunc("GET /ws", s.handleWS)
	s.mux.HandleFunc("POST "+proto.SpeedTestPath, s.handleSpeedTest)
	s.mux.HandleFunc("GET /j/{code}", s.handleJoinPage)
	s.mux.HandleFunc("GET /static/join.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Write([]byte(joinJS))
	})
	if cfg.ReportDir != "" {
		s.mux.HandleFunc("POST /v1/report", s.handleReport)
	}
	s.mux.HandleFunc("GET /v1/channel/{id}", s.handleChannel)
	if cfg.DiscordClientID != "" && cfg.DiscordSecret != "" {
		s.mux.HandleFunc("POST /v1/discord/token", s.handleDiscordToken)
	}
	if cfg.DiscordBotToken != "" && cfg.DiscordClientID != "" && cfg.DiscordSecret != "" {
		s.discord = newDiscordFollow(s)
		s.mux.HandleFunc("GET /v1/discord/follow", s.handleDiscordFollow)
		s.mux.HandleFunc("GET /v1/discord/linked", s.handleDiscordLinked)
	}
	if cfg.DiscordPublicKey != "" {
		pk, err := hex.DecodeString(strings.TrimSpace(cfg.DiscordPublicKey))
		if err != nil || len(pk) != ed25519.PublicKeySize {
			cfg.Log.Error("bad DiscordPublicKey; interactions endpoint disabled", "err", err, "len", len(pk))
		} else {
			s.discordPubKey = pk
			s.mux.HandleFunc("POST /v1/discord/interactions", s.handleDiscordInteraction)
		}
	}
	s.mux.HandleFunc("GET /terms", s.canonicalHost(staticPage(termsHTML)))
	s.mux.HandleFunc("GET /privacy", s.canonicalHost(staticPage(privacyHTML)))
	s.mux.HandleFunc("GET /.well-known/assetlinks.json", textFile(assetLinksJSON, "application/json"))
	s.mux.HandleFunc("GET /robots.txt", textFile(robotsTxt, "text/plain; charset=utf-8"))
	s.mux.HandleFunc("GET /sitemap.xml", textFile(sitemapXML, "application/xml"))
	s.mux.HandleFunc("GET /favicon.ico", siteFile("favicon.ico", "image/x-icon"))
	s.mux.HandleFunc("GET /apple-touch-icon.png", siteFile("apple-touch-icon.png", "image/png"))
	s.mux.HandleFunc("GET /static/icon-512.png", siteFile("icon-512.png", "image/png"))
	s.mux.HandleFunc("GET /static/og.jpg", siteFile("og.jpg", "image/jpeg"))
	s.mux.HandleFunc("GET /static/site.css", handleSiteCSS)
	for _, n := range siteShots {
		s.mux.HandleFunc("GET /static/shots/"+n, siteFile("shots/"+n, "image/webp"))
	}
	for _, p := range docPages {
		s.mux.HandleFunc("GET "+p.Path, s.canonicalHost(staticPage(docsHTML[p.Path])))
	}
	// /bot: the short link the app gives users to pass on to a Discord
	// server's admin: what the bot sees, and its Add to Discord button.
	s.mux.HandleFunc("GET /bot", s.canonicalHost(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/docs/discord#add-the-bot", http.StatusFound)
	}))
	s.mux.HandleFunc("GET /docs/{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/docs", http.StatusMovedPermanently)
	})
	if cfg.UpdateURL != "" {
		s.releases = &releases{base: cfg.UpdateURL, channel: cfg.UpdateChannel, keys: cfg.UpdateKeys, log: cfg.Log}
		if len(cfg.UpdateKeys) == 0 {
			cfg.Log.Warn("download page: no update signing keys, so no builds are offered")
		}
		if cfg.AndroidManifest != "" {
			s.android = &androidInfo{url: cfg.AndroidManifest}
		}
		s.mux.HandleFunc("GET /{$}", s.canonicalHost(s.handleDownloadPage))
		s.mux.HandleFunc("GET /download", s.canonicalHost(s.handleDownloadPage))
		s.mux.HandleFunc("GET /download/{platform}", s.handleDownload)
		// /android: a short link to the Android app (Google Play beta, or the APK).
		s.mux.HandleFunc("GET /android", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/download#android", http.StatusFound)
		})
	}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// The site pages' baseline; pages with inline parts (/j/) set their own.
	w.Header().Set("Content-Security-Policy", siteCSP)
	if s.isHTTPS(r) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
	}
	s.mux.ServeHTTP(w, r)
}

// siteCSP is the Content-Security-Policy of the site pages.
const siteCSP = "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'"

// isHTTPS reports whether the client reached us over HTTPS: directly, or
// through a trusted reverse proxy that says so in X-Forwarded-Proto.
func (s *Server) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !s.cfg.TrustProxy {
		return false
	}
	if len(s.cfg.TrustedProxies) > 0 {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if !s.trustedProxy(host) {
			return false
		}
	}
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// Run sweeps expired resume slots and rate-limit state, and saves the
// StateFile, until ctx ends.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(s.sweepEvery)
	defer t.Stop()
	if s.cfg.LiveFile != "" {
		// Kept across a restart (statesync must not overwrite the state
		// saved at shutdown meanwhile); the first sweep removes it if
		// nobody is back.
		_, err := os.Stat(s.cfg.LiveFile)
		s.live.Store(err == nil)
	}
	if s.discord != nil {
		go s.discord.bot.Run(ctx)
	}
	if s.cfg.StateFile != "" {
		go func() {
			st := time.NewTicker(s.cfg.StateEvery)
			defer st.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-st.C:
					if err := s.SaveState(); err != nil {
						s.cfg.Log.Error("save state", "err", err)
					}
				}
			}
		}()
	}
	if s.cfg.ReportDir != "" {
		go func() {
			for {
				s.pruneReports()
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Hour):
				}
			}
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.rooms.Sweep()
			s.syncLiveFile()
			s.failIP.Sweep()
			s.failRoom.Sweep()
			s.createIP.Sweep()
			s.reportIP.Sweep()
			s.lookIP.Sweep()
			s.pwIP.Sweep()
			s.speed.sweep(time.Now())
			s.proofs.Sweep(s.nowTime().Unix())
			if s.discord != nil {
				s.discord.sweepPending()
			}
		}
	}
}

// Rooms exposes the room manager (tests).
func (s *Server) Rooms() *room.Manager { return s.rooms }

func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !s.cfg.TrustProxy {
		return host
	}
	if len(s.cfg.TrustedProxies) == 0 {
		if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
			return ip
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			return strings.TrimSpace(strings.Split(xff, ",")[0])
		}
		return host
	}
	if !s.trustedProxy(host) {
		return host
	}
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}
	hops := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if hop == "" {
			continue
		}
		if !s.trustedProxy(hop) {
			return hop
		}
		host = hop
	}
	return host
}

// clientKey is the client's key for per-IP limits: its IPv4 address, or the
// /64 of its IPv6 address, as one host usually gets a whole /64.
func (s *Server) clientKey(r *http.Request) string {
	return ipKey(s.clientIP(r))
}

func ipKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	return netip.PrefixFrom(a.WithZone(""), 64).Masked().String()
}

// trustedProxy reports whether ip is in Config.TrustedProxies.
func (s *Server) trustedProxy(ip string) bool {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range s.cfg.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// conn is one WebSocket client. It implements room.Outbox.
type conn struct {
	ws     *websocket.Conn
	out    chan []byte
	closed chan struct{}
	once   sync.Once
	addr   string // client IP (clientIP), for room bans; never sent or logged

	relayMu sync.Mutex
	relayIn map[string]*rate.Limiter // byte budget per sending member
}

// Addr is the client's IP address (room.addressed).
func (c *conn) Addr() string { return c.addr }

func (c *conn) Send(msg any) bool {
	b, err := json.Marshal(msg)
	if err != nil {
		return false
	}
	select {
	case c.out <- b:
		return true
	case <-c.closed:
		return false
	default:
		// A peer that can't keep up with a few KB of signaling is gone; drop it.
		c.close(websocket.StatusPolicyViolation, "slow consumer")
		return false
	}
}

// SendFrom queues a message another member sent (a relayed signal). Unlike
// Send it never closes this connection: it drops the message and reports
// false when the queue is over half full or the sender has used up its byte
// budget toward this connection, so one member can't get another dropped.
func (c *conn) SendFrom(from string, msg any) bool {
	b, err := json.Marshal(msg)
	if err != nil {
		return false
	}
	if len(c.out) > cap(c.out)/2 || !c.relayAllow(from, len(b)) {
		return false
	}
	select {
	case c.out <- b:
		return true
	default:
		return false
	}
}

func (c *conn) relayAllow(from string, n int) bool {
	c.relayMu.Lock()
	defer c.relayMu.Unlock()
	if c.relayIn == nil {
		c.relayIn = map[string]*rate.Limiter{}
	}
	lim := c.relayIn[from]
	if lim == nil {
		if len(c.relayIn) >= relaySenders {
			for k, l := range c.relayIn {
				if l.Tokens() >= relayBurst {
					delete(c.relayIn, k) // idle: a new one starts just as full
				}
			}
		}
		lim = rate.NewLimiter(relayRate, relayBurst)
		c.relayIn[from] = lim
	}
	return lim.AllowN(time.Now(), n)
}

// CloseSoon closes the connection after a moment, so messages already
// queued (a kick notice) get out first.
func (c *conn) CloseSoon() {
	time.AfterFunc(500*time.Millisecond, func() { c.close(websocket.StatusPolicyViolation, "kicked") })
}

// CloseWhenSent closes the connection once the messages already queued are
// written: a resume moved the peer to another connection, and the client
// reads this one to its end before switching. A full queue is a slow
// consumer, closed at once as in Send.
func (c *conn) CloseWhenSent() {
	select {
	case c.out <- nil: // writeLoop closes when it gets here
	default:
		c.close(websocket.StatusGoingAway, "replaced")
	}
}

func (c *conn) close(code websocket.StatusCode, reason string) {
	c.once.Do(func() {
		close(c.closed)
		go c.ws.Close(code, reason)
	})
}

func (c *conn) writeLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closed:
			return
		case b := <-c.out:
			if b == nil {
				c.close(websocket.StatusNormalClosure, "replaced")
				return
			}
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.ws.Write(wctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				c.close(websocket.StatusGoingAway, "write failed")
				return
			}
		}
	}
}

func (c *conn) pingLoop(ctx context.Context) {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closed:
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				c.close(websocket.StatusGoingAway, "ping timeout")
				return
			}
		}
	}
}

func (s *Server) acquireConn(ip string) int {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.cfg.MaxConnsPerIP > 0 && s.connsIP[ip] >= s.cfg.MaxConnsPerIP {
		return http.StatusTooManyRequests
	}
	if s.cfg.MaxConns > 0 && s.conns >= s.cfg.MaxConns {
		return http.StatusServiceUnavailable
	}
	s.conns++
	s.connsIP[ip]++
	return 0
}

func (s *Server) releaseConn(ip string) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	s.conns--
	if n := s.connsIP[ip] - 1; n <= 0 {
		delete(s.connsIP, ip)
	} else {
		s.connsIP[ip] = n
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if s.draining.Load() {
		s.refuseDrained(w)
		return
	}
	if s.standbyRefuses(r) {
		s.refuseStandby(w)
		return
	}
	ip := s.clientKey(r)
	if status := s.acquireConn(ip); status != 0 {
		http.Error(w, "too many connections", status)
		return
	}
	defer s.releaseConn(ip)

	ws, err := websocket.Accept(w, r, nil) // default Origin check: same host or no Origin (native client)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxMessage)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	c := &conn{ws: ws, out: make(chan []byte, sendBuffer), closed: make(chan struct{}), addr: s.clientIP(r)}
	go c.writeLoop(ctx)
	go c.pingLoop(ctx)

	var seat room.Seat
	left, updating := false, false
	lim := rate.NewLimiter(50, 100)
	seatCtx, seatCancel := context.WithTimeout(ctx, s.firstMsgTimeout)
	defer seatCancel()

	defer func() {
		if seat.PeerID != "" {
			if updating {
				s.rooms.LeaveForUpdate(seat.Room, seat.PeerID)
			} else if left {
				s.rooms.Leave(seat.Room, seat.PeerID)
			} else {
				s.rooms.Disconnected(seat.Room, seat.PeerID, c)
			}
		}
		c.close(websocket.StatusNormalClosure, "")
	}()

	var (
		hasHB      bool
		lastMsg    atomic.Int64
		idleClosed atomic.Bool
		idleMu     sync.Mutex
		idleTimer  *time.Timer
		idleDone   bool
	)
	defer func() {
		idleMu.Lock()
		idleDone = true
		if idleTimer != nil {
			idleTimer.Stop()
		}
		idleMu.Unlock()
	}()

	for {
		rctx := ctx
		if seat.PeerID == "" {
			rctx = seatCtx
		}
		_, data, err := ws.Read(rctx)
		if err != nil {
			if seat.PeerID != "" && !left && !updating && ctx.Err() == nil && !idleClosed.Load() {
				s.cfg.Log.Info("dropped", "status", websocket.CloseStatus(err), "err", err)
			}
			return
		}
		if !lim.Allow() {
			c.close(websocket.StatusPolicyViolation, "too many messages")
			return
		}
		var env proto.Envelope
		if json.Unmarshal(data, &env) != nil {
			c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
			continue
		}
		if seat.PeerID == "" {
			// Upgraded before a drain, first message after it: refuse
			// (the client retries, by then on the new instance) rather
			// than seat it after the final save (bluegreen.go).
			s.enterMu.RLock()
			if s.draining.Load() {
				s.enterMu.RUnlock()
				c.close(websocket.StatusTryAgainLater, "draining: try again")
				return
			}
			seat = s.enter(seatCtx, env.T, data, ip, r.Host, c)
			s.enterMu.RUnlock()
			if seat.PeerID != "" {
				seatCancel()
				lastMsg.Store(time.Now().UnixNano())
			}
			continue
		}
		lastMsg.Store(time.Now().UnixNano())
		if env.T == proto.THeartbeat {
			hasHB = true
		}
		if hasHB && s.idleTimeout > 0 {
			idleMu.Lock()
			if !idleDone {
				if idleTimer == nil {
					idleTimer = time.AfterFunc(s.idleTimeout, func() {
						idleMu.Lock()
						if idleDone {
							idleMu.Unlock()
							return
						}
						if rem := s.idleTimeout - time.Since(time.Unix(0, lastMsg.Load())); rem > 0 {
							idleTimer.Reset(rem)
							idleMu.Unlock()
							return
						}
						idleMu.Unlock()
						idleClosed.Store(true)
						s.cfg.Log.Info("dropped", "reason", "idle")
						c.close(websocket.StatusGoingAway, "idle")
					})
				} else {
					idleTimer.Reset(s.idleTimeout)
				}
			}
			idleMu.Unlock()
		}
		switch env.T {
		case proto.THeartbeat:
			// Liveness already recorded above.
		case proto.TSignal:
			var m proto.Signal
			if json.Unmarshal(data, &m) != nil || m.To == "" || len(m.Data) == 0 {
				c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
				continue
			}
			fwd := proto.Signal{T: proto.TSignal, From: seat.PeerID, Data: m.Data}
			if err := s.rooms.Relay(seat.Room, seat.PeerID, m.To, fwd); err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			}
		case proto.TRelayVolunteer:
			var m proto.RelayVolunteer
			if json.Unmarshal(data, &m) != nil {
				c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
				continue
			}
			if err := s.rooms.Volunteer(seat.Room, seat.PeerID, m.On); err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			}
		case proto.TCaps:
			var m proto.Caps
			if json.Unmarshal(data, &m) != nil {
				c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
				continue
			}
			if err := s.rooms.SetCaps(seat.Room, seat.PeerID, m); err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			}
		case proto.TRelayAvoid:
			var m proto.RelayAvoid
			if json.Unmarshal(data, &m) != nil {
				c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
				continue
			}
			if err := s.rooms.AvoidRelay(seat.Room, seat.PeerID, m.Relay); err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			}
		case proto.TSpeedTest:
			tok, code := s.speed.grant(s.rooms, seat.Room, seat.PeerID, time.Now())
			if code != "" {
				c.Send(proto.Error{T: proto.TError, Code: code})
				continue
			}
			c.Send(proto.SpeedTest{T: proto.TSpeedTest, Token: tok})
		case proto.TRename:
			var m proto.Rename
			if json.Unmarshal(data, &m) != nil {
				c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
				continue
			}
			if err := s.rooms.Rename(seat.Room, seat.PeerID, m.Name); err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			}
		case proto.TSharing:
			var m proto.Sharing
			if json.Unmarshal(data, &m) != nil {
				c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
				continue
			}
			if err := s.rooms.SetSharing(seat.Room, seat.PeerID, m.On); err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			}
		case proto.TTransfer:
			var m proto.Transfer
			if json.Unmarshal(data, &m) != nil {
				c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
				continue
			}
			if err := s.rooms.Transfer(seat.Room, seat.PeerID, m.PeerID); err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			}
		case proto.TKick:
			var m proto.Kick
			if json.Unmarshal(data, &m) != nil {
				c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
				continue
			}
			if err := s.rooms.Kick(seat.Room, seat.PeerID, m.PeerID, m.Ban); err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			} else {
				s.cfg.Log.Info("kicked", "ban", m.Ban)
			}
		case proto.TEncrypt:
			var blocked *room.E2EEBlocked
			if err := s.rooms.Encrypt(seat.Room, seat.PeerID); errors.As(err, &blocked) {
				c.Send(proto.Error{T: proto.TError, Code: err.Error(), Peers: blocked.Peers})
			} else if err != nil {
				c.Send(proto.Error{T: proto.TError, Code: err.Error()})
			} else {
				s.cfg.Log.Info("encrypted")
			}
		case proto.TLeave:
			var m proto.Leave
			json.Unmarshal(data, &m)
			left, updating = true, m.Reason == proto.LeaveUpdate
			return
		default:
			c.Send(proto.Error{T: proto.TError, Code: proto.ErrBadRequest})
		}
	}
}

// inChannel reports whether a room may be tied to Discord voice channel
// id: the creator proved its identity key, that install is linked, and the
// bot sees its Discord user in that channel.
func (s *Server) inChannel(key string, proven bool, id string) bool {
	if !proven {
		return false
	}
	if f := s.channelCheck; f != nil {
		return f(key, id)
	}
	return s.discord != nil && s.discord.inChannel(key, id)
}

// SetChannelCheck replaces the check that key's linked Discord user is in
// voice channel id (tests, which have no bot). The identity proof is still
// needed.
func (s *Server) SetChannelCheck(f func(key, id string) bool) { s.channelCheck = f }

func build(c *proto.ClientMeta) int {
	if c == nil {
		return 0 // clients from before version reporting
	}
	return c.Build
}

func osOf(c *proto.ClientMeta) string {
	if c == nil {
		return ""
	}
	return c.OSVersion
}

// enter handles the first message on a connection: create, join or resume.
// It returns the seat, or a zero Seat after sending an error.
func (s *Server) enter(ctx context.Context, t string, data []byte, ip, reqHost string, c *conn) room.Seat {
	fail := func(code string) room.Seat {
		c.Send(proto.Error{T: proto.TError, Code: code})
		return room.Seat{}
	}
	var (
		seat          room.Seat
		err           error
		cm            *proto.ClientMeta
		proven        bool
		proofK        proofKey
		proofRecorded bool
		proofErr      error
	)
	switch t {
	case proto.TCreate:
		var m proto.Create
		if json.Unmarshal(data, &m) != nil {
			return fail(proto.ErrBadRequest)
		}
		if s.createIP.Blocked(ip) || (m.Password != "" && s.pwIP.Blocked(ip)) {
			return fail(proto.ErrRateLimited)
		}
		if cm = m.Client; build(cm) < s.cfg.MinCompatibleBuild {
			return fail(proto.ErrUpdateRequired)
		}
		s.createIP.Add(ip)
		if m.Room == "" {
			if m.Channel != "" {
				if _, busy := s.rooms.Channel(m.Channel); busy {
					return fail(proto.ErrChannelBusy)
				}
			}
			if m.Password != "" {
				s.pwIP.Add(ip)
			}
			proven, proofK, proofRecorded, proofErr = s.verifyIDProof(reqHost, proto.TCreate, "", m.IDKey, m.IDProof, m.IDTime)
			if m.Channel != "" && !s.inChannel(m.IDKey, proven, m.Channel) {
				if proofRecorded {
					s.proofs.Delete(proofK)
				}
				return fail(proto.ErrNotInChannel)
			}
			seat, err = s.rooms.Create(ctx, m.Password, m.Name, m.IDKey, proven, cm.Label(), build(cm), m.E2EE, c)
			if err == nil && m.Channel != "" {
				if terr := s.rooms.TieChannel(seat.Room, m.Channel); terr != nil {
					s.cfg.Log.Warn("tie channel", "room", seat.Room, "err", terr)
				}
			}
			break
		}
		if s.cfg.HostKey == "" || subtle.ConstantTimeCompare([]byte(m.HostKey), []byte(s.cfg.HostKey)) != 1 {
			s.failIP.Add(ip)
			return fail(proto.ErrBadRequest)
		}
		code := room.NormalizeCode(m.Room)
		if code == "" {
			return fail(proto.ErrBadRequest)
		}
		if m.Password != "" {
			s.pwIP.Add(ip)
		}
		proven, proofK, proofRecorded, proofErr = s.verifyIDProof(reqHost, proto.TCreate, code, m.IDKey, m.IDProof, m.IDTime)
		seat, err = s.rooms.CreateFixed(ctx, code, m.Password, m.Name, m.IDKey, proven, cm.Label(), build(cm), m.E2EE, m.Owners, c)
	case proto.TJoin:
		var m proto.Join
		if json.Unmarshal(data, &m) != nil {
			return fail(proto.ErrBadRequest)
		}
		if cm = m.Client; build(cm) < s.cfg.MinCompatibleBuild {
			return fail(proto.ErrUpdateRequired)
		}
		code := room.NormalizeCode(m.Room)
		if code == "" {
			return fail(proto.ErrNoRoom)
		}
		if s.failIP.Blocked(ip) || s.pwIP.Blocked(ip) || s.failRoom.Blocked(code) {
			return fail(proto.ErrRateLimited)
		}
		s.pwIP.Add(ip)
		proven, proofK, proofRecorded, proofErr = s.verifyIDProof(reqHost, proto.TJoin, code, m.IDKey, m.IDProof, m.IDTime)
		seat, err = s.rooms.JoinReplacing(ctx, code, m.Password, m.Name, m.IDKey, proven, cm.Label(), build(cm), m.Replaces, c)
		if errors.Is(err, room.ErrBadPassword) || errors.Is(err, room.ErrNoRoom) {
			s.failIP.Add(ip)
			s.failRoom.Add(code)
		}
	case proto.TResume:
		var m proto.Resume
		if json.Unmarshal(data, &m) != nil {
			return fail(proto.ErrBadRequest)
		}
		if s.failIP.Blocked(ip) {
			return fail(proto.ErrRateLimited)
		}
		seat, err = s.rooms.Resume(room.NormalizeCode(m.Room), m.PeerID, m.Token, c)
		if err != nil {
			s.failIP.Add(ip)
		}
	case proto.TProbe:
		var m proto.Probe
		if json.Unmarshal(data, &m) != nil {
			return fail(proto.ErrBadRequest)
		}
		code := room.NormalizeCode(m.Room)
		if s.failIP.Blocked(ip) || s.pwIP.Blocked(ip) || (code != "" && s.failRoom.Blocked(code)) {
			return fail(proto.ErrRateLimited)
		}
		var exists bool
		if code != "" {
			s.pwIP.Add(ip)
			exists, err = s.rooms.ProbeContext(ctx, code, m.Password)
			if err != nil {
				return fail(err.Error())
			}
		}
		if !exists {
			s.failIP.Add(ip)
			if code != "" {
				s.failRoom.Add(code)
			}
		}
		c.Send(proto.ProbeResult{T: proto.TProbeResult, Exists: exists})
		return room.Seat{}
	default:
		return fail(proto.ErrBadRequest)
	}
	if err != nil {
		if proofRecorded {
			s.proofs.Delete(proofK)
		}
		return fail(err.Error())
	}
	if proofErr != nil {
		s.cfg.Log.Info("idproof", "op", t, "err", proofErr)
	}
	c.Send(proto.Welcome{
		T: proto.TWelcome, V: proto.Version,
		Room: seat.Room, PeerID: seat.PeerID, Resume: seat.Resume,
		ICEServers:  s.cfg.ICE.ICEServers(seat.PeerID),
		Peers:       seat.Others,
		RelayQueue:  seat.RelayQueue,
		RelayPaused: seat.RelayPaused, RelayWaiting: seat.RelayWaiting,
		Owner:     seat.Owner,
		Plan:      seat.Plan,
		E2EE:      seat.E2EE,
		Heartbeat: true,
		// Resume carries no ClientMeta; the nudge was given on create/join.
		UpdateRecommended: t != proto.TResume && build(cm) < s.cfg.MinRecommendedBuild,
	})
	s.cfg.Log.Info("seated", "op", t, "client", cm.Label(), "os", osOf(cm), "rooms", s.rooms.Count())
	return seat
}

//go:embed join.html
var joinHTML string

//go:embed join.js
var joinJS string

var joinTmpl = template.Must(template.New("join").Parse(joinHTML))

// handleJoinPage serves the share-link landing page. It never checks whether the
// room exists (no enumeration oracle) and never sees the password, which lives
// in the URL fragment.
func (s *Server) handleJoinPage(w http.ResponseWriter, r *http.Request) {
	code := room.NormalizeCode(r.PathValue("code"))
	if code == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "User-Agent")
	// On Android, the Android app (a viewer) comes first.
	android := strings.Contains(r.UserAgent(), "Android")
	joinTmpl.Execute(w, map[string]any{"Code": code, "Display": room.Display(code), "Android": android})
}
