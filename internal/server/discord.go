package server

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"blite/internal/proto"
)

// handleChannel tells people in a Discord voice channel which room is tied
// to it and whether it needs a password: 404 when none. Anyone can ask, so
// it says nothing about who is in it (a linked user in the channel gets
// that on the follow socket).
func (s *Server) handleChannel(w http.ResponseWriter, r *http.Request) {
	ip := s.clientKey(r)
	if s.lookIP.Blocked(ip) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}
	s.lookIP.Add(ip)
	cr, ok := s.rooms.Channel(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(proto.ChannelRoom{Room: cr.Room, Open: cr.Open})
}

// discordTokenURL is Discord's OAuth2 token endpoint (a var for tests).
var discordTokenURL = "https://discord.com/api/oauth2/token"

// DiscordRedirect is the redirect URI registered on the Discord app; RPC
// authorization codes are exchanged with it.
const DiscordRedirect = "http://127.0.0.1"

// handleDiscordToken exchanges a Discord RPC authorization code, or a
// refresh token, for an access token with our client secret, which stays
// on the server. Body: {"code": "..."} or {"refresh": "..."}. The answer is
// Discord's token JSON, passed through.
func (s *Server) handleDiscordToken(w http.ResponseWriter, r *http.Request) {
	ip := s.clientKey(r)
	if s.lookIP.Blocked(ip) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}
	s.lookIP.Add(ip)
	var in struct{ Code, Refresh string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil || (in.Code == "") == (in.Refresh == "") {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f := url.Values{"client_id": {s.cfg.DiscordClientID}, "client_secret": {s.cfg.DiscordSecret}}
	if in.Code != "" {
		f.Set("grant_type", "authorization_code")
		f.Set("code", in.Code)
		f.Set("redirect_uri", DiscordRedirect)
	} else {
		f.Set("grant_type", "refresh_token")
		f.Set("refresh_token", in.Refresh)
	}
	c := http.Client{Timeout: 15 * time.Second}
	res, err := c.Post(discordTokenURL, "application/x-www-form-urlencoded", strings.NewReader(f.Encode()))
	if err != nil {
		s.cfg.Log.Warn("discord token", "err", err)
		http.Error(w, "discord unreachable", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		s.cfg.Log.Warn("discord token", "status", res.StatusCode)
		http.Error(w, "discord refused", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	io.Copy(w, io.LimitReader(res.Body, 16384))
}

const (
	discordInteractionPing       = 1
	discordInteractionAppCommand = 2
	discordResponsePong          = 1
	discordResponseChannelMsg    = 4
	discordFlagEphemeral         = 1 << 6
)

// maxInteractionSkew is how far an interaction's timestamp may be from now
// (replays of an old signed request are refused).
const maxInteractionSkew = 5 * time.Second

// freshTimestamp reports whether ts (Unix seconds) is within
// maxInteractionSkew of now.
func freshTimestamp(ts string, now time.Time) bool {
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	d := now.Sub(time.Unix(sec, 0))
	return d <= maxInteractionSkew && d >= -maxInteractionSkew
}

// handleDiscordInteraction serves Discord HTTP Interactions (slash commands)
// without a Gateway bot, verifying Ed25519 signatures against s.discordPubKey.
func (s *Server) handleDiscordInteraction(w http.ResponseWriter, r *http.Request) {
	if len(s.discordPubKey) != ed25519.PublicKeySize {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	sig, err := hex.DecodeString(r.Header.Get("X-Signature-Ed25519"))
	ts := r.Header.Get("X-Signature-Timestamp")
	if ts == "" || err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(s.discordPubKey, append([]byte(ts), body...), sig) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	if !freshTimestamp(ts, s.nowTime()) {
		http.Error(w, "stale timestamp", http.StatusUnauthorized)
		return
	}

	var ix struct {
		Type int `json:"type"`
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ix); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	switch ix.Type {
	case discordInteractionPing:
		json.NewEncoder(w).Encode(map[string]int{"type": discordResponsePong})
	case discordInteractionAppCommand:
		msg := "Unknown command."
		if ix.Data.Name == "status" {
			msg = fmt.Sprintf("Bellion Share signaling is online (uptime: %s).", time.Since(s.started).Truncate(time.Second))
		}
		json.NewEncoder(w).Encode(map[string]any{
			"type": discordResponseChannelMsg,
			"data": map[string]any{
				"content": msg,
				"flags":   discordFlagEphemeral,
			},
		})
	default:
		http.Error(w, "unsupported interaction type", http.StatusBadRequest)
	}
}
