package server

import (
	"crypto/ed25519"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	molt "moltclient"
)

// signedManifest is an update server's linux-amd64 manifest for build,
// signed by key; edit changes the payload before signing.
func signedManifest(t *testing.T, key ed25519.PrivateKey, build int64, edit func(*molt.Payload)) []byte {
	p := molt.Payload{Schema: molt.SchemaVersion, Package: "blite", Channel: "stable", Platform: "linux-amd64",
		Build: build, Filename: "blite.deb", SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Size: 30e6, URL: "https://updates.example/blite.deb", ReleasedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	if edit != nil {
		edit(&p)
	}
	raw, _ := json.Marshal(p)
	b, err := json.Marshal(molt.Sign(raw, key))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The download page offers only builds whose manifest verifies against the
// app's keys, and keeps the last verified one when a new one doesn't.
func TestDownloadVerifiesManifest(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	_, other, _ := ed25519.GenerateKey(nil)
	var linux atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/manifest/blite/stable/linux-amd64" {
			http.NotFound(w, r)
			return
		}
		w.Write(linux.Load().([]byte))
	}))
	defer up.Close()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	location := func(s *Server) string {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "/download/linux", nil))
		if w.Code != http.StatusFound {
			return ""
		}
		return w.Header().Get("Location")
	}

	bad := map[string][]byte{
		"wrong key":      signedManifest(t, other, 300, nil),
		"other platform": signedManifest(t, key, 300, func(p *molt.Payload) { p.Platform = "windows-amd64" }),
		"expired":        signedManifest(t, key, 300, func(p *molt.Payload) { p.ExpiresAt = time.Now().Add(-time.Minute) }),
		"not https":      signedManifest(t, key, 300, func(p *molt.Payload) { p.URL = "http://updates.example/blite.deb" }),
		"unsigned":       []byte(`{"payload":"e30=","signatures":[]}`),
	}
	for name, b := range bad {
		linux.Store(b)
		s := New(Config{UpdateURL: up.URL, UpdateChannel: "stable", UpdateKeys: []ed25519.PublicKey{pub}, Log: quiet})
		if loc := location(s); loc != "" {
			t.Errorf("%s: offered %q", name, loc)
		}
	}
	// No keys: nothing verifies.
	linux.Store(signedManifest(t, key, 300, nil))
	if loc := location(New(Config{UpdateURL: up.URL, UpdateChannel: "stable", Log: quiet})); loc != "" {
		t.Errorf("no keys: offered %q", loc)
	}

	s := New(Config{UpdateURL: up.URL, UpdateChannel: "stable", UpdateKeys: []ed25519.PublicKey{pub}, Log: quiet})
	if loc := location(s); loc != "https://updates.example/blite.deb" {
		t.Fatalf("verified manifest: offered %q", loc)
	}
	linux.Store(signedManifest(t, other, 301, func(p *molt.Payload) { p.URL = "https://evil.example/blite.deb" }))
	s.releases.at = time.Now().Add(-6 * time.Minute)
	if loc := location(s); loc != "https://updates.example/blite.deb" {
		t.Fatalf("after a forged manifest: offered %q, want the last verified build", loc)
	}
}

// /download/windows sends the installer from the current build's GitHub
// release, and the update server's installer (or the zip) for builds whose
// release has none.
func TestDownloadWindowsInstallerFromGitHub(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	var build atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/manifest/blite/beta/windows-amd64":
			w.Write(signedManifest(t, key, build.Load(), func(p *molt.Payload) {
				p.Channel, p.Platform, p.URL = "beta", "windows-amd64", "https://updates.example/blite.zip"
			}))
		case "/v1/manifest/blite-setup/stable/windows-amd64":
			w.Write(signedManifest(t, key, 7, func(p *molt.Payload) {
				p.Package, p.Platform, p.URL = "blite-setup", "windows-amd64", "https://updates.example/setup.exe"
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	var heads atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heads.Add(1)
		switch r.URL.Path {
		case "/b2240/BellionShare-Setup.exe", "/b2251-stable/BellionShare-Setup.exe":
			http.Redirect(w, r, "https://objects.example/setup", http.StatusFound)
		case "/b2260/BellionShare-Setup.exe":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()
	defer func(old string) { githubReleases = old }(githubReleases)
	githubReleases = gh.URL

	s := New(Config{UpdateURL: up.URL, UpdateChannel: "beta", UpdateKeys: []ed25519.PublicKey{pub},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	location := func(b int64) string {
		build.Store(b)
		s.releases.mu.Lock()
		s.releases.at = time.Time{}
		s.releases.mu.Unlock()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "/download/windows", nil))
		if w.Code != http.StatusFound {
			t.Fatalf("build %d: /download/windows: %d", b, w.Code)
		}
		return w.Header().Get("Location")
	}
	for _, c := range []struct {
		build int64
		want  string
	}{
		{2240, gh.URL + "/b2240/BellionShare-Setup.exe"},
		{2251, gh.URL + "/b2251-stable/BellionShare-Setup.exe"},
		{2230, "https://updates.example/setup.exe"}, // released before the installer moved
		{2260, "https://updates.example/setup.exe"}, // GitHub can't say right now
	} {
		if got := location(c.build); got != c.want {
			t.Errorf("build %d: /download/windows -> %q, want %q", c.build, got, c.want)
		}
	}
	// A known answer isn't asked again; a failed check is.
	n := heads.Load()
	location(2260)
	if heads.Load() != n+1 {
		t.Errorf("a failed check was not retried")
	}
	location(2240)
	location(2240)
	if heads.Load() != n+2 {
		t.Errorf("the installer check for one build ran %d times, want once", heads.Load()-n-1)
	}
}
