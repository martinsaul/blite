// Package link parses Blite share links and join input and normalizes
// signaling server addresses. Pure Go: shared by the desktop session and the
// Android facade (mobile/blitecore).
package link

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"blite/internal/room"
)

// A link names the signaling server its room is on: https://HOST/j/CODE is
// on wss://HOST/ws, and bshare://join/CODE?server=HOST on wss://HOST/ws.
// bshare:// links without a server (all links before custom servers) are on
// the built-in default server.

// parseURLRedacted wraps url.Parse so malformed share links never echo their
// '#' password fragment in *url.Error messages that callers may log.
func parseURLRedacted(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			if before, _, ok := strings.Cut(ue.URL, "#"); ok {
				ue.URL = before + "#[cut]"
			}
		}
		return nil, err
	}
	return u, nil
}

// ParseLinkServer is ParseLink plus the link's signaling server, normalized
// (wss://host/ws; "" = the link doesn't name one, the built-in default), and
// whether the link marks the room as end-to-end encrypted.
func ParseLinkServer(s string) (server, code, pw string, e2ee bool, err error) {
	code, pw, err = ParseLink(s)
	if err != nil {
		return "", "", "", false, err
	}
	u, err := parseURLRedacted(strings.TrimSpace(s))
	if err != nil {
		return "", "", "", false, err
	}
	q := u.Query()
	e2ee = q.Get("e2ee") == "1"
	switch u.Scheme {
	case "https", "http":
		server = u.Host
		if u.Scheme == "http" { // local test servers
			server = "ws://" + u.Host
		}
	default: // bshare, blite
		server = q.Get("server")
	}
	if server == "" {
		return "", code, pw, e2ee, nil
	}
	if server, err = NormalizeServer(server); err != nil {
		return "", "", "", false, errors.New("the link's server isn't valid: " + err.Error())
	}
	return server, code, pw, e2ee, nil
}

// ParseJoinInput parses either a share link (https://HOST/j/CODE#pw,
// HOST/j/CODE#pw, bshare://join/CODE, blite://join/CODE) or a bare room code
// (e.g. K7PQ-2M4X or a 4-12 character hosted room code like MAMACO, optionally
// followed by #password). When isLink is false, the caller should join on the
// currently selected server rather than the built-in default.
func ParseJoinInput(s string) (server, code, pw string, e2ee, isLink bool, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", "", false, false, errors.New("enter a share link or room code")
	}
	rawCode, frag, hasFrag := strings.Cut(s, "#")
	if strings.Contains(rawCode, "://") {
		server, code, pw, e2ee, err = ParseLinkServer(s)
		return server, code, pw, e2ee, true, err
	}
	if strings.Contains(rawCode, "/j/") {
		server, code, pw, e2ee, err = ParseLinkServer("https://" + s)
		return server, code, pw, e2ee, true, err
	}
	code = room.NormalizeCode(rawCode)
	if code == "" {
		return "", "", "", false, false, errors.New("enter a share link or room code")
	}
	if hasFrag {
		if unesc, uerr := url.PathUnescape(frag); uerr == nil {
			pw = unesc
		} else {
			pw = frag
		}
	}
	return "", code, pw, false, false, nil
}

// ParseLink accepts https://host/j/CODE#password and bshare:// or
// blite://join/CODE#password.
func ParseLink(s string) (code, pw string, err error) {
	u, err := parseURLRedacted(strings.TrimSpace(s))
	if err != nil {
		return "", "", err
	}
	var path string
	switch u.Scheme {
	case "bshare", "blite":
		path = strings.TrimPrefix(u.Host+u.Path, "join")
	case "https", "http":
		path = strings.TrimPrefix(u.Path, "/j")
	default:
		return "", "", fmt.Errorf("unknown link scheme %q", u.Scheme)
	}
	code = strings.Trim(path, "/")
	pw = u.Fragment // already percent-decoded by url.Parse
	if code == "" {
		return "", "", errors.New("link needs a room code")
	}
	return code, pw, nil
}

// AppLink builds the bshare:// link that opens the app on a room. It names
// the server unless that is def, the built-in default, so older builds
// (which ignore unknown parameters) still open links to the default server.
func AppLink(server, def, room, pw string, e2ee bool) string {
	l := "bshare://join/" + url.PathEscape(room)
	var q []string
	if h := ServerHost(server); h != "" && !SameServer(server, def) {
		if strings.HasPrefix(server, "ws://") {
			h = "ws://" + h // local test servers
		}
		q = append(q, "server="+url.QueryEscape(h))
	}
	if e2ee {
		q = append(q, "e2ee=1")
	}
	if len(q) > 0 {
		l += "?" + strings.Join(q, "&")
	}
	if pw != "" {
		l += "#" + url.PathEscape(pw)
	}
	return l
}

// NormalizeServer turns what a user typed or a link carries (a host like
// share.example.com, host:port, or a full wss://host/ws URL) into a
// signaling URL, wss://host/ws. ws:// stays ws:// (local test servers);
// https:// and http:// are taken as wss:// and ws://.
func NormalizeServer(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("enter a server")
	}
	if !strings.Contains(s, "://") {
		s = "wss://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", errors.New("not a server address")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "wss", "https":
		scheme = "wss"
	case "ws", "http":
		scheme = "ws"
	default:
		return "", errors.New("use a host name like share.example.com or a wss:// address")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("use a host name like share.example.com or a wss:// address")
	}
	if p := strings.TrimSuffix(u.Path, "/"); p != "" && p != "/ws" {
		return "", errors.New("the signaling address must end in /ws")
	}
	host := strings.ToLower(u.Host)
	if !validHost(host) {
		return "", errors.New("not a valid host name: " + u.Host)
	}
	return scheme + "://" + host + "/ws", nil
}

// validHost accepts a DNS name with a dot (or localhost) or an IP address,
// with an optional port.
func validHost(h string) bool {
	name, port := h, ""
	if hh, p, err := net.SplitHostPort(h); err == nil {
		name, port = hh, p
	} else if strings.Count(h, ":") == 1 || strings.HasPrefix(h, "[") {
		return false // a bad port, or a bracketed address without one
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	if net.ParseIP(name) != nil {
		return true
	}
	if name == "localhost" {
		return true
	}
	if len(name) > 253 || !strings.Contains(name, ".") {
		return false
	}
	for _, l := range strings.Split(name, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// ServerHost is the host (and port) of a signaling URL; "" if it has none.
func ServerHost(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// SameServer reports whether two signaling URLs are on the same host.
func SameServer(a, b string) bool {
	h := ServerHost(a)
	return h != "" && h == ServerHost(b)
}

// ShareLink builds the https share link for a room on the given signaling server.
func ShareLink(server, room, pw string, e2ee bool) string {
	u, err := url.Parse(server)
	if err != nil {
		return ""
	}
	l := "https://" + u.Host + "/j/" + room
	if e2ee {
		l += "?e2ee=1"
	}
	if pw != "" {
		l += "#" + url.PathEscape(pw)
	}
	return l
}

// DisplayCode formats a room code as XXXX-XXXX.
func DisplayCode(c string) string {
	if len(c) == 8 {
		return c[:4] + "-" + c[4:]
	}
	return c
}

// RandomPassword returns 72 random bits as 12 URL-safe characters.
func RandomPassword() string {
	b := make([]byte, 9)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
