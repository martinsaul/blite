package session

import "blite/internal/link"

// The share-link helpers live in internal/link (pure Go, shared with the
// Android facade); these names keep the session API unchanged.

// ParseLink accepts https://host/j/CODE#password and bshare:// or
// blite://join/CODE#password.
func ParseLink(s string) (code, pw string, err error) { return link.ParseLink(s) }

// ParseLinkServer is ParseLink plus the link's signaling server, normalized
// (wss://host/ws; "" = the link doesn't name one, the built-in default), and
// whether the link marks the room as end-to-end encrypted.
func ParseLinkServer(s string) (server, code, pw string, e2ee bool, err error) {
	return link.ParseLinkServer(s)
}

// ParseJoinInput parses a share link or a bare room code (see
// link.ParseJoinInput).
func ParseJoinInput(s string) (server, code, pw string, e2ee, isLink bool, err error) {
	return link.ParseJoinInput(s)
}

// AppLink builds the bshare:// link that opens the app on a room.
func AppLink(server, def, room, pw string, e2ee bool) string {
	return link.AppLink(server, def, room, pw, e2ee)
}

// NormalizeServer turns a host or address into a signaling URL, wss://host/ws.
func NormalizeServer(s string) (string, error) { return link.NormalizeServer(s) }

// ServerHost is the host (and port) of a signaling URL; "" if it has none.
func ServerHost(server string) string { return link.ServerHost(server) }

// SameServer reports whether two signaling URLs are on the same host.
func SameServer(a, b string) bool { return link.SameServer(a, b) }

// ShareLink builds the https share link for a room on the given signaling server.
func ShareLink(server, room, pw string, e2ee bool) string {
	return link.ShareLink(server, room, pw, e2ee)
}

// DisplayCode formats a room code as XXXX-XXXX.
func DisplayCode(c string) string { return link.DisplayCode(c) }

// RandomPassword returns 72 random bits as 12 URL-safe characters.
func RandomPassword() string { return link.RandomPassword() }
