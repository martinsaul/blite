package server

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// Site pages get the baseline CSP, the join page and the Discord result page
// their stricter ones; HSTS goes out only on HTTPS.
func TestSecurityHeaders(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	defer up.Close()
	get := func(s *Server, path, remote string, tlsOn bool, proto string) http.Header {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "bellion.app"
		r.RemoteAddr = remote
		if tlsOn {
			r.TLS = &tls.ConnectionState{}
		}
		if proto != "" {
			r.Header.Set("X-Forwarded-Proto", proto)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Header()
	}
	s := New(Config{UpdateURL: up.URL, UpdateChannel: "stable"})
	for _, p := range []string{"/", "/docs", "/terms", "/privacy"} {
		if got := get(s, p, "203.0.113.5:4000", false, "").Get("Content-Security-Policy"); got != siteCSP {
			t.Errorf("%s: CSP %q", p, got)
		}
	}
	if got := get(s, "/j/7k3q-x9md", "203.0.113.5:4000", false, "").Get("Content-Security-Policy"); !strings.HasPrefix(got, "default-src 'none'; script-src 'self'") {
		t.Errorf("/j/: CSP %q", got)
	}
	w := httptest.NewRecorder()
	linkedPage(w, http.StatusOK, "linked")
	if got := w.Header().Get("Content-Security-Policy"); !strings.HasPrefix(got, "default-src 'none'") || strings.Contains(got, "script") {
		t.Errorf("Discord result page: CSP %q", got)
	}

	proxied := New(Config{UpdateURL: up.URL, TrustProxy: true, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")}})
	for _, tc := range []struct {
		name   string
		s      *Server
		remote string
		tls    bool
		proto  string
		want   bool
	}{
		{"plain http", s, "203.0.113.5:4000", false, "", false},
		{"direct TLS", s, "203.0.113.5:4000", true, "", true},
		{"proto header without TrustProxy", s, "203.0.113.5:4000", false, "https", false},
		{"trusted proxy, https", proxied, "172.18.0.3:4000", false, "https", true},
		{"trusted proxy, http", proxied, "172.18.0.3:4000", false, "http", false},
		{"untrusted peer, https", proxied, "203.0.113.5:4000", false, "https", false},
	} {
		got := get(tc.s, "/", tc.remote, tc.tls, tc.proto).Get("Strict-Transport-Security")
		if (got == "max-age=31536000") != tc.want || (got != "" && !tc.want) {
			t.Errorf("%s: HSTS %q", tc.name, got)
		}
	}
}
