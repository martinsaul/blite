// Package ui is Blite's local control UI: a small HTTP server on 127.0.0.1 that
// the tray opens in the default browser. Media never goes through it.
//
// Hardening, because any website the user visits can try to talk to localhost:
//   - binds 127.0.0.1 only, on a random port;
//   - rejects any Host header except 127.0.0.1:<port> (defeats DNS rebinding);
//   - the tray opens /?t=<per-launch token>; that is exchanged for an HttpOnly,
//     SameSite=Strict cookie, and every other route needs the cookie;
//   - every POST needs the X-Blite: 1 header, which a cross-site page can't send
//     without a CORS preflight we never answer;
//   - a second `blite` process (a blite:// link) uses the token as a bearer;
//   - GET /discord-done is the one route without the cookie: the browser
//     comes back there from linking Discord, and the app only acts on the
//     link it started.
package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"blite/internal/i18n"
)

//go:embed web
var webFS embed.FS

const cookieName = "blite_ui"

// Backend is what the UI controls (implemented by the app).
type Backend interface {
	State() any
	CheckUpdate(ctx context.Context) error
	InstallUpdate(ctx context.Context) error
	DismissUpdateResult()
	// SetAutostart turns starting at sign-in on or off.
	SetAutostart(on bool) error
	Create(ctx context.Context, password string, e2ee bool) error
	JoinLink(ctx context.Context, link string) error
	// ProbeRecentRooms checks each recent room in the background.
	ProbeRecentRooms()
	// JoinRecentRoom joins a recent room with its stored server and password.
	JoinRecentRoom(ctx context.Context, server, code string) error
	// RemoveRecentRoom removes an entry from recent rooms.
	RemoveRecentRoom(server, code string) error
	Leave()
	SetSource(kind string) error
	// Sources lists monitors and windows that can be shared.
	Sources() any
	// AudioOptions lists apps playing audio and output devices.
	AudioOptions() any
	SetAudio(mode string, apps []string) error
	SetOutput(device string) error
	// SetPeer sets our viewer settings for one peer.
	SetPeer(id, quality string, volume float64, muted bool) error
	// SetResolution sets what we share at: 720p, 1080p or 2160p.
	SetResolution(res string) error
	// SetMode tunes the share for desktop (sharp text) or game (60 fps).
	SetMode(mode string) error
	// SetShareOptions sets outgoing FPS, slow-viewer policy, lowest resolution
	// floor, smaller-copy toggle, keep the chosen resolution, and upload
	// limit (kbit/s, 0 = Automatic).
	SetShareOptions(fps int, slowViewer string, minHeight int, smallerCopy, keepQuality bool, uploadKbps int) error
	// SetRoomSecurity sets pre-call password and E2EE toggles for new rooms.
	SetRoomSecurity(requirePw bool, password string, e2ee bool) error
	// AddQualityPreset keeps a resolution and frame rate to pick on Home;
	// RemoveQualityPreset forgets one.
	AddQualityPreset(res string, fps int) error
	RemoveQualityPreset(res string, fps int) error
	// ToggleWatch toggles the eye on "self" or a peer ID.
	ToggleWatch(id string) error
	// PopOut pops "self" or a peer stream out into its own window, or back in.
	PopOut(id string) error
	// Pin pins or unpins "self" or a peer stream in the main window.
	Pin(id string) error
	// SetAutoWatch sets "Start watching new streams automatically" (kept on disk).
	SetAutoWatch(on bool) error
	// SetOriginalOnly sets "Only accept original video (no re-encoded
	// copies from relays)" (kept on disk).
	SetOriginalOnly(on bool) error
	// SetPlaySounds sets "Play sounds" (kept on disk).
	SetPlaySounds(on bool) error
	// SetVoiceInSystem sets whether whole-system share audio includes
	// voice chat apps (kept on disk).
	SetVoiceInSystem(on bool) error
	// SetHideChangelog sets "Don't show change logs again" (kept on disk).
	SetHideChangelog(on bool) error
	// SetPortMap sets "Open a port on my router automatically" (kept on disk).
	SetPortMap(on bool) error
	// SendLogsNow uploads our recent logs for the developers; anon leaves
	// out names, rooms, servers and this computer's names.
	SendLogsNow(ctx context.Context, anon bool) error
	// OpenLogFolder shows the log folder in the file manager.
	OpenLogFolder() error
	// Diagnostics is a text block for bug reports.
	Diagnostics() string
	// Feedback sends an idea or a problem the user wrote.
	Feedback(ctx context.Context, kind, text string, withDiag bool) error
	// Volunteer joins (on) or leaves the relay queue.
	Volunteer(on bool) error
	// SetName sets our display name (kept; shown as name#tag).
	SetName(name string) error
	// Transfer (room owner) makes member id the owner.
	Transfer(id string) error
	// Kick (room owner) removes member id; ban keeps them out.
	Kick(id string, ban bool) error
	// Encrypt (room owner) turns on end-to-end encryption for everyone,
	// for good.
	Encrypt() error
	// ShowUI brings the native window to the front (a second launch).
	ShowUI()
	// DiscordDone finishes linking Discord with the code the browser
	// brought back; it returns the text for the browser tab and whether
	// the link was ours.
	DiscordDone(ctx context.Context, state, code string) (string, bool)
	// Subscribe returns a channel that receives a value on every state change.
	Subscribe() (<-chan struct{}, func())
}

// Server is the running UI.
type Server struct {
	Port  int
	Token string

	be  Backend
	log *slog.Logger
	srv *http.Server
	ln  net.Listener
}

// Start listens on 127.0.0.1 (port 0 = random) and serves the UI.
func Start(be Backend, port int, log *slog.Logger) (*Server, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	tok := make([]byte, 24)
	rand.Read(tok)
	s := &Server{Port: ln.Addr().(*net.TCPAddr).Port, Token: base64.RawURLEncoding.EncodeToString(tok), be: be, log: log, ln: ln}

	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	files := http.FileServerFS(static)
	mux.HandleFunc("GET /{$}", s.index(files))
	mux.Handle("GET /static/", s.authed(http.StripPrefix("/static/", files)))
	mux.Handle("GET /api/state", s.authed(http.HandlerFunc(s.state)))
	mux.Handle("GET /api/i18n", s.authed(http.HandlerFunc(s.messages)))
	mux.Handle("GET /api/events", s.authed(http.HandlerFunc(s.events)))
	mux.Handle("POST /api/create", s.authed(s.post(s.create)))
	mux.Handle("POST /api/join", s.authed(s.post(s.join)))
	mux.Handle("POST /api/leave", s.authed(s.post(s.leave)))
	mux.Handle("POST /api/source", s.authed(s.post(s.source)))
	mux.Handle("GET /api/sources", s.authed(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, localized(s.be.Sources()))
	})))
	mux.Handle("GET /api/diagnostics", s.authed(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"text": s.be.Diagnostics()})
	})))
	mux.Handle("GET /api/audio", s.authed(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, localized(s.be.AudioOptions()))
	})))
	mux.Handle("POST /api/audio", s.authed(s.post(s.audio)))
	mux.Handle("POST /api/output", s.authed(s.post(s.output)))
	mux.Handle("POST /api/peer", s.authed(s.post(s.peer)))
	mux.Handle("POST /api/update/check", s.authed(s.post(func(r *http.Request) error { return s.be.CheckUpdate(r.Context()) })))
	mux.Handle("POST /api/update/install", s.authed(s.post(func(r *http.Request) error { return s.be.InstallUpdate(r.Context()) })))
	mux.Handle("POST /api/autostart", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			On bool `json:"on"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetAutostart(b.On)
	})))
	mux.Handle("POST /api/resolution", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			Res string `json:"res"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetResolution(b.Res)
	})))
	mux.Handle("POST /api/feedback", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			Kind        string `json:"kind"`
			Text        string `json:"text"`
			Diagnostics bool   `json:"diagnostics"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.Feedback(r.Context(), b.Kind, b.Text, b.Diagnostics)
	})))
	mux.Handle("POST /api/watch", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			ID string `json:"id"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.ToggleWatch(b.ID)
	})))
	mux.Handle("POST /api/popout", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			ID string `json:"id"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.PopOut(b.ID)
	})))
	mux.Handle("POST /api/pin", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			ID string `json:"id"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.Pin(b.ID)
	})))
	mux.Handle("POST /api/autowatch", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			On bool `json:"on"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetAutoWatch(b.On)
	})))
	mux.Handle("POST /api/originalonly", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			On bool `json:"on"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetOriginalOnly(b.On)
	})))
	mux.Handle("POST /api/sounds", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			On bool `json:"on"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetPlaySounds(b.On)
	})))
	mux.Handle("POST /api/voice-in-system", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			On bool `json:"on"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetVoiceInSystem(b.On)
	})))
	mux.Handle("POST /api/hide-changelog", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			On bool `json:"on"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetHideChangelog(b.On)
	})))
	mux.Handle("POST /api/portmap", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			On bool `json:"on"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetPortMap(b.On)
	})))
	mux.Handle("POST /api/mode", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			Mode string `json:"mode"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetMode(b.Mode)
	})))
	mux.Handle("POST /api/share-options", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			FPS         int    `json:"fps"`
			SlowViewer  string `json:"slowViewer"`
			MinHeight   int    `json:"minHeight"`
			SmallerCopy *bool  `json:"smallerCopy"`
			KeepQuality bool   `json:"keepQuality"`
			UploadKbps  int    `json:"uploadKbps"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		sc := b.SmallerCopy == nil || *b.SmallerCopy
		return s.be.SetShareOptions(b.FPS, b.SlowViewer, b.MinHeight, sc, b.KeepQuality, b.UploadKbps)
	})))
	mux.Handle("POST /api/room-security", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			RequirePassword bool   `json:"requirePassword"`
			Password        string `json:"password"`
			E2EE            *bool  `json:"e2ee"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetRoomSecurity(b.RequirePassword, b.Password, b.E2EE == nil || *b.E2EE)
	})))
	mux.Handle("POST /api/logs/send", s.authed(s.post(func(r *http.Request) error {
		return s.be.SendLogsNow(r.Context(), r.URL.Query().Get("anonymize") == "1")
	})))
	mux.Handle("POST /api/logs/open", s.authed(s.post(func(*http.Request) error { return s.be.OpenLogFolder() })))
	mux.Handle("POST /api/relay", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			On bool `json:"on"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.Volunteer(b.On)
	})))
	mux.Handle("POST /api/name", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			Name string `json:"name"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.SetName(b.Name)
	})))
	mux.Handle("POST /api/transfer", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			ID string `json:"id"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.Transfer(b.ID)
	})))
	mux.Handle("POST /api/kick", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			ID  string `json:"id"`
			Ban bool   `json:"ban"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.Kick(b.ID, b.Ban)
	})))
	mux.Handle("POST /api/encrypt", s.authed(s.post(func(*http.Request) error { return s.be.Encrypt() })))
	mux.HandleFunc("GET /discord-done", s.discordDone)
	mux.Handle("POST /api/show", s.authed(s.post(func(*http.Request) error { s.be.ShowUI(); return nil })))
	mux.Handle("POST /api/update/dismiss", s.authed(s.post(func(*http.Request) error { s.be.DismissUpdateResult(); return nil })))
	mux.Handle("POST /api/recent/probe", s.authed(s.post(func(*http.Request) error { s.be.ProbeRecentRooms(); return nil })))
	mux.Handle("POST /api/recent/join", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			Server string `json:"server"`
			Code   string `json:"code"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.JoinRecentRoom(r.Context(), b.Server, b.Code)
	})))
	mux.Handle("POST /api/recent/remove", s.authed(s.post(func(r *http.Request) error {
		var b struct {
			Server string `json:"server"`
			Code   string `json:"code"`
		}
		if err := decode(r, &b); err != nil {
			return err
		}
		return s.be.RemoveRecentRoom(b.Server, b.Code)
	})))

	s.srv = &http.Server{Handler: s.guard(mux), ReadHeaderTimeout: 5 * time.Second,
		// A handler panic is logged as one record (its stack quoted in it),
		// not as raw lines on stderr, which is our log file: a raw
		// "goroutine N [running]:" there looked like a crash.
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	go s.srv.Serve(ln)
	return s, nil
}

// URL is what the tray opens: it carries the per-launch token.
func (s *Server) URL() string {
	return "http://127.0.0.1:" + strconv.Itoa(s.Port) + "/?t=" + s.Token
}

// Close stops the server.
func (s *Server) Close() { s.srv.Close() }

func (s *Server) guard(next http.Handler) http.Handler {
	want := "127.0.0.1:" + strconv.Itoa(s.Port)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != want {
			http.Error(w, "bad host", http.StatusMisdirectedRequest)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) tokenOK(v string) bool {
	return v != "" && subtle.ConstantTimeCompare([]byte(v), []byte(s.Token)) == 1
}

func (s *Server) authed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		bearer := r.Header.Get("Authorization")
		if (err == nil && s.tokenOK(c.Value)) || (len(bearer) > 7 && s.tokenOK(bearer[7:])) {
			next.ServeHTTP(w, r)
			return
		}
		http.Error(w, i18n.L("open Bellion Share from its tray icon"), http.StatusUnauthorized)
	})
}

func (s *Server) index(files http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if t := r.URL.Query().Get("t"); t != "" {
			if !s.tokenOK(t) {
				http.Error(w, i18n.L("stale link: open Bellion Share from its tray icon"), http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.Token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther) // drop the token from the address bar
			return
		}
		s.authed(files).ServeHTTP(w, r)
	}
}

// discordDone is where the server sends the browser after Discord's
// consent page: the app finishes the link it started, if this is it.
func (s *Server) discordDone(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	msg, ok := s.be.DiscordDone(r.Context(), q.Get("state"), q.Get("code"))
	status := http.StatusOK
	if !ok {
		status = http.StatusBadRequest
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Bellion Share</title></head><body><p>`+html.EscapeString(msg)+`</p></body></html>`)
}

func (s *Server) post(f func(r *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Blite") != "1" {
			http.Error(w, "missing X-Blite header", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := f(r); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": i18n.Msg(err.Error())})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": localized(s.be.State())})
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return errors.New("bad request body")
	}
	return nil
}

func (s *Server) state(w http.ResponseWriter, _ *http.Request) {
	// The page reloads its strings when the app's language changes.
	w.Header().Set("Content-Language", i18n.Current())
	writeJSON(w, http.StatusOK, localized(s.be.State()))
}

// Localizer is a state with text for people that the backend makes in
// English (notes, notices, errors): Localized is a copy in the app's
// language, which the page shows as is.
type Localizer interface {
	Localized() any
}

// localized is v for the page: a Localizer's Localized, or a list's
// "error" translated (i18n.Msg).
func localized(v any) any {
	switch v := v.(type) {
	case Localizer:
		return v.Localized()
	case map[string]any:
		if e, ok := v["error"].(string); ok {
			v = maps.Clone(v)
			v["error"] = i18n.Msg(e)
			return v
		}
	}
	return v
}

// messages is the page's strings: the app's language and its catalog.
func (s *Server) messages(w http.ResponseWriter, _ *http.Request) {
	tag, msgs := i18n.Catalog()
	l, _ := i18n.Lookup(tag)
	writeJSON(w, http.StatusOK, map[string]any{"lang": tag, "rtl": l.RTL, "messages": msgs})
}

// events streams "change" server-sent events so the page refreshes its state.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", http.StatusInternalServerError)
		return
	}
	ch, unsub := s.be.Subscribe()
	defer unsub()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	tick := time.NewTicker(2 * time.Second) // stats refresh even without membership changes
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
		case <-tick.C:
		}
		if _, err := w.Write([]byte("event: change\ndata: {}\n\n")); err != nil {
			return
		}
		fl.Flush()
	}
}

func (s *Server) create(r *http.Request) error {
	var b struct {
		Password string `json:"password"`
		E2EE     *bool  `json:"e2ee"` // nil = on (older pages)
	}
	if err := decode(r, &b); err != nil {
		return err
	}
	return s.be.Create(r.Context(), b.Password, b.E2EE == nil || *b.E2EE)
}

func (s *Server) join(r *http.Request) error {
	var b struct {
		Link string `json:"link"`
	}
	if err := decode(r, &b); err != nil {
		return err
	}
	return s.be.JoinLink(r.Context(), b.Link)
}

func (s *Server) leave(*http.Request) error {
	s.be.Leave()
	return nil
}

func (s *Server) source(r *http.Request) error {
	var b struct {
		Kind string `json:"kind"`
	}
	if err := decode(r, &b); err != nil {
		return err
	}
	// Logged with the page and what the user last did there, to explain
	// source changes nobody remembers making.
	s.log.Info("ui: share source", "kind", b.Kind, "tab", r.Header.Get("X-Blite-Tab"), "via", r.Header.Get("X-Blite-Via"))
	return s.be.SetSource(b.Kind)
}

func (s *Server) audio(r *http.Request) error {
	var b struct {
		Mode string   `json:"mode"`
		Apps []string `json:"apps"`
	}
	if err := decode(r, &b); err != nil {
		return err
	}
	return s.be.SetAudio(b.Mode, b.Apps)
}

func (s *Server) output(r *http.Request) error {
	var b struct {
		Device string `json:"device"`
	}
	if err := decode(r, &b); err != nil {
		return err
	}
	return s.be.SetOutput(b.Device)
}

func (s *Server) peer(r *http.Request) error {
	var b struct {
		ID      string  `json:"id"`
		Quality string  `json:"quality"`
		Volume  float64 `json:"volume"`
		Muted   bool    `json:"muted"`
	}
	if err := decode(r, &b); err != nil {
		return err
	}
	return s.be.SetPeer(b.ID, b.Quality, b.Volume, b.Muted)
}

// Broadcaster fans state-change notifications out to SSE subscribers.
type Broadcaster struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

// Notify wakes every subscriber (non-blocking).
func (b *Broadcaster) Notify() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// Subscribe registers a subscriber.
func (b *Broadcaster) Subscribe() (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	b.mu.Lock()
	if b.subs == nil {
		b.subs = map[chan struct{}]struct{}{}
	}
	b.subs[c] = struct{}{}
	b.mu.Unlock()
	return c, func() {
		b.mu.Lock()
		delete(b.subs, c)
		b.mu.Unlock()
	}
}
