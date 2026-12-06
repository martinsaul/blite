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
