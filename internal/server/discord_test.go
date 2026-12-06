package server

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"blite/internal/discordbot"
	"blite/internal/identity"
	"blite/internal/proto"
)

func TestDiscordToken(t *testing.T) {
	var got url.Values
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		got = r.PostForm
		w.Write([]byte(`{"access_token":"at","refresh_token":"rt","expires_in":604800}`))
	}))
	defer fake.Close()
	old := discordTokenURL
	discordTokenURL = fake.URL
	defer func() { discordTokenURL = old }()

	s := New(Config{DiscordClientID: "42", DiscordSecret: "shh"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("POST", "/v1/discord/token", strings.NewReader(`{"code":"c0de"}`)))
	body, _ := io.ReadAll(w.Body)
	if w.Code != 200 || !strings.Contains(string(body), `"access_token":"at"`) {
		t.Fatalf("%d %s", w.Code, body)
	}
	if got.Get("client_secret") != "shh" || got.Get("code") != "c0de" || got.Get("grant_type") != "authorization_code" || got.Get("redirect_uri") != DiscordRedirect {
		t.Fatalf("form %v", got)
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("POST", "/v1/discord/token", strings.NewReader(`{}`)))
	if w.Code != 400 {
		t.Fatalf("empty body: %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/v1/channel/123456789", nil))
	if w.Code != 404 {
		t.Fatalf("no room: %d", w.Code)
	}
}

// channelServer is a server with a Discord bot that sees linked users in
// the voice channels of voice (Discord user -> channel).
func channelServer(t *testing.T, voice map[string]string) (*Server, string) {
	t.Helper()
	s := New(Config{DiscordClientID: "42", DiscordSecret: "shh", DiscordBotToken: "bot", Log: quietLog()})
	s.discord.bot.APIURL = "http://127.0.0.1:1" // no guilds: nothing to look up
	s.discord.voice = func(user string) (discordbot.Voice, bool) {
		ch, ok := voice[user]
		return discordbot.Voice{GuildID: "1", ChannelID: ch}, ok
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, "ws" + strings.TrimPrefix(ts.URL, "http")
}

// createIn sends a proven create tied to channel id as k.
func createIn(c *client, wsURL string, k identity.Key, name, id string) {
	t0 := time.Now().Unix()
	c.send(proto.Create{T: proto.TCreate, Name: name, Channel: id, IDKey: k.Public(), IDTime: t0,
		IDProof: makeProof(k, proto.ProofHost(wsURL+"/ws"), proto.TCreate, "", t0, k.Public())})
}

func TestDiscordChannelNeedsPresence(t *testing.T) {
	const chID, otherCh = "123456789", "987654321"
	s, wsURL := channelServer(t, map[string]string{"555": chID})
	linked, unlinked := identity.Ephemeral(), identity.Ephemeral()
	s.discord.links.set(linked.Public(), &discordLink{User: "555", Name: "alice"})

	// Not linked: refused, even with a valid identity proof.
	c := dial(t, wsURL)
	createIn(c, wsURL, unlinked, "mallory", chID)
	if e := c.expect(proto.TError); e["code"] != proto.ErrNotInChannel {
		t.Fatalf("unlinked: %v", e)
	}
	// Linked, but not in that channel.
	c = dial(t, wsURL)
	createIn(c, wsURL, linked, "alice", otherCh)
	if e := c.expect(proto.TError); e["code"] != proto.ErrNotInChannel {
		t.Fatalf("other channel: %v", e)
	}
	// Linked key claimed without its proof.
	c = dial(t, wsURL)
	c.send(proto.Create{T: proto.TCreate, Name: "mallory", Channel: chID, IDKey: linked.Public()})
	if e := c.expect(proto.TError); e["code"] != proto.ErrNotInChannel {
		t.Fatalf("unproven: %v", e)
	}
	if _, ok := s.Rooms().Channel(chID); ok {
		t.Fatal("channel tied by a refused create")
	}

	// Linked and in it: tied.
	c = dial(t, wsURL)
	createIn(c, wsURL, linked, "alice", chID)
	code := c.expect(proto.TWelcome)["room"].(string)
	if cr, ok := s.Rooms().Channel(chID); !ok || cr.Room != code {
		t.Fatalf("not tied: %+v %v", cr, ok)
	}

	// Without a bot nobody can tie a channel.
	_, plain := newTestServer(t)
	c = dial(t, plain)
	createIn(c, plain, linked, "alice", chID)
	if e := c.expect(proto.TError); e["code"] != proto.ErrNotInChannel {
		t.Fatalf("no bot: %v", e)
	}
}

func TestDiscordChannelPublicHasNoNames(t *testing.T) {
	const chID = "123456789"
	s, wsURL := channelServer(t, map[string]string{"555": chID})
	base := "http" + strings.TrimPrefix(wsURL, "ws")
	k := identity.Ephemeral()
	s.discord.links.set(k.Public(), &discordLink{User: "555", Name: "alice"})

	a := dial(t, wsURL)
	createIn(a, wsURL, k, "alice", chID)
	code := a.expect(proto.TWelcome)["room"].(string)
	b := dial(t, wsURL)
	b.send(proto.Join{T: proto.TJoin, Room: code, Name: "bob"})
	b.expect(proto.TWelcome)
	a.expect(proto.TPeerJoined)
	b.send(proto.Sharing{T: proto.TSharing, On: true})
	deadline := time.Now().Add(2 * time.Second)
	for cr, _ := s.Rooms().Channel(chID); len(cr.Sharers) == 0; cr, _ = s.Rooms().Channel(chID) {
		if time.Now().After(deadline) {
			t.Fatal("bob never shared")
		}
		time.Sleep(10 * time.Millisecond)
	}

	res, err := http.Get(base + "/v1/channel/" + chID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var got map[string]any
	if res.StatusCode != 200 || json.Unmarshal(raw, &got) != nil {
		t.Fatalf("channel: %d %s", res.StatusCode, raw)
	}
	if got["room"] != code || got["open"] != true || len(got) != 2 || strings.Contains(string(raw), "alice") || strings.Contains(string(raw), "bob") {
		t.Fatalf("public channel answer: %s", raw)
	}

	// A linked user in the channel gets who is in the room on the follow
	// socket.
	f := dialFollow(t, base, k)
	st := f.until(func(m proto.DiscordMsg) bool { return m.Room != nil })
	if st.Room.Room != code || !slices.Equal(st.Room.Members, []string{"alice", "bob"}) || !slices.Equal(st.Room.Sharers, []string{"bob"}) {
		t.Fatalf("follow room: %+v", st.Room)
	}
	b.send(proto.Leave{T: proto.TLeave})
	a.expect(proto.TPeerLeft)
	f.send(proto.DiscordMsg{T: proto.TDiscordRefresh})
	st = f.until(func(m proto.DiscordMsg) bool { return m.Room != nil && len(m.Room.Members) == 1 })
	if len(st.Room.Sharers) != 0 {
		t.Fatalf("after bob left: %+v", st.Room)
	}
}

func TestDiscordInteraction(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Disabled when DiscordPublicKey is unset.
	off := New(Config{})
	w := httptest.NewRecorder()
	off.ServeHTTP(w, httptest.NewRequest("POST", "/v1/discord/interactions", strings.NewReader(`{"type":1}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when disabled, got %d", w.Code)
	}

	s := New(Config{DiscordPublicKey: hex.EncodeToString(pub)})
	s.now = func() time.Time { return time.Unix(1700000001, 0) }
	signedReq := func(ts, body string, sigHex string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/discord/interactions", strings.NewReader(body))
		if sigHex == "" {
			sig := ed25519.Sign(priv, []byte(ts+body))
			sigHex = hex.EncodeToString(sig)
		}
		req.Header.Set("X-Signature-Timestamp", ts)
		req.Header.Set("X-Signature-Ed25519", sigHex)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}

	// Bad signature -> 401.
	if rec := signedReq("1700000000", `{"type":1}`, strings.Repeat("00", ed25519.SignatureSize)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig: expected 401, got %d", rec.Code)
	}

	// PING -> PONG.
	rec := signedReq("1700000000", `{"type":1}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("ping: %d %s", rec.Code, rec.Body.String())
	}
	var pong struct {
		Type int `json:"type"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pong); err != nil || pong.Type != 1 {
		t.Fatalf("ping body: %s", rec.Body.String())
	}

	// /status slash command -> ephemeral status message.
	rec = signedReq("1700000001", `{"type":2,"data":{"name":"status"}}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Type int `json:"type"`
		Data struct {
			Content string `json:"content"`
			Flags   int    `json:"flags"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if resp.Type != 4 || resp.Data.Flags != 64 || !strings.Contains(resp.Data.Content, "Bellion Share signaling is online") {
		t.Fatalf("unexpected status response: %+v", resp)
	}
}

// TestDiscordInteractionStale: a correctly signed request with a timestamp
// more than 5 s from now (a replay) is refused.
func TestDiscordInteractionStale(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	s := New(Config{DiscordPublicKey: hex.EncodeToString(pub)})
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	for ts, want := range map[string]int{
		"1700000000": 200, "1699999995": 200, "1700000005": 200,
		"1699999994": 401, "1700000006": 401, "1600000000": 401, "soon": 401,
	} {
		body := `{"type":1}`
		req := httptest.NewRequest("POST", "/v1/discord/interactions", strings.NewReader(body))
		req.Header.Set("X-Signature-Timestamp", ts)
		req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(priv, []byte(ts+body))))
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("timestamp %s: %d, want %d", ts, rec.Code, want)
		}
	}
}
