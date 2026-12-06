package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"blite/internal/proto"
)

// Discord is the voice channel the user is in on Discord and the session
// tied to it, for one-click watch or go live.
type Discord struct {
	// Status: "login" (the user hasn't linked their Discord account yet),
	// "linking" (approving in the browser), "ready". Our server's Discord
	// bot follows the channel; User is the linked account's name.
	Status string `json:"status"`
	User   string `json:"user,omitempty"`
	// BotURL: the server's page for adding its bot to a Discord server.
	// The bot only sees voice channels in servers it's in.
	BotURL    string `json:"botUrl,omitempty"`
	Error     string `json:"error,omitempty"`
	ChannelID string `json:"channelId,omitempty"` // "" = not in a voice channel
	Channel   string `json:"channel,omitempty"`
	Guild     string `json:"guild,omitempty"`
	// The session tied to the channel, if any.
	Room    string   `json:"room,omitempty"`
	Open    bool     `json:"open,omitempty"`
	People  int      `json:"people,omitempty"`
	Sharers []string `json:"sharers,omitempty"`
	Members []string `json:"members,omitempty"`
}

// removeOldDiscordToken deletes the token older versions kept for
// Discord's local RPC; the bot link doesn't use it.
func removeOldDiscordToken() {
	d, err := os.UserConfigDir()
	if err != nil {
		return
	}
	os.Remove(filepath.Join(d, "blite", "discord.json"))
}

// httpBase turns the signaling URL (wss://host/ws) into https://host.
func httpBase(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return ""
	}
	scheme := "https"
	if u.Scheme == "ws" {
		scheme = "http"
	}
	return scheme + "://" + u.Host
}

// discordServer is the server that exchanges Discord tokens and ties
// sessions to voice channels. For now that is always the built-in one:
// Discord isn't available on the user's own servers yet (they would need
// their own Discord app, configured on the server).
func (a *App) discordServer() string { return a.builtIn() }

// discordReadyLocked reports whether the server picked for new sessions is the
// Discord server; a.mu is held.
func (a *App) discordReadyLocked() bool { return a.selectedLocked() == a.cfg.Server }

// lookupChannel asks the server which session is tied to a voice channel.
func (a *App) lookupChannel(ctx context.Context, id string) proto.ChannelRoom {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, httpBase(a.discordServer())+"/v1/channel/"+url.PathEscape(id), nil)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return proto.ChannelRoom{}
	}
	defer res.Body.Close()
	var r proto.ChannelRoom
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&r) != nil {
		return proto.ChannelRoom{}
	}
	return r
}

func (a *App) setDiscord(f func(d *Discord)) {
	a.mu.Lock()
	f(&a.discord)
	a.mu.Unlock()
	a.bc.Notify()
}

// DiscordLogin starts linking the user's Discord account (Connect Discord).
func (a *App) DiscordLogin() {
	select {
	case a.discordAuth <- struct{}{}:
	default:
	}
}

// RunDiscord follows the user's Discord voice channel through our
// server's bot until ctx ends. A server without the bot leaves Discord off.
func (a *App) RunDiscord(ctx context.Context) {
	removeOldDiscordToken()
	if err := a.runFollow(ctx); errors.Is(err, errNoFollow) {
		a.log.Info("discord: the server has no bot")
	}
}

// GoLiveInChannel starts or joins the session tied to the user's Discord voice
// channel.
func (a *App) GoLiveInChannel(ctx context.Context, password string, e2ee bool) error {
	a.mu.Lock()
	id, code, ok := a.discord.ChannelID, a.discord.Room, a.discordReadyLocked()
	a.mu.Unlock()
	if id == "" {
		return errors.New("you're not in a Discord voice channel")
	}
	if !ok {
		return ErrDiscordServer
	}
	if code != "" {
		err := a.joinRaw(ctx, a.discordServer(), code, password, false, a.DefaultSource)
		if err == nil {
			return nil
		}
		if !isProtoErr(err, proto.ErrNoRoom) {
			return friendly(err)
		}
	}
	err := a.createRaw(ctx, password, e2ee, id, a.DefaultSource)
	if isProtoErr(err, proto.ErrChannelBusy) {
		if cr := a.lookupChannel(ctx, id); cr.Room != "" {
			return friendly(a.joinRaw(ctx, a.discordServer(), cr.Room, password, false, a.DefaultSource))
		}
	}
	return friendly(err)
}

// EnterChannel creates or joins the session tied to the user's Discord voice
// channel without sharing ("none").
func (a *App) EnterChannel(ctx context.Context, password string, e2ee bool) error {
	a.mu.Lock()
	id, code, ok := a.discord.ChannelID, a.discord.Room, a.discordReadyLocked()
	a.mu.Unlock()
	if id == "" {
		return errors.New("you're not in a Discord voice channel")
	}
	if !ok {
		return ErrDiscordServer
	}
	if code != "" {
		err := a.joinRaw(ctx, a.discordServer(), code, password, false, "none")
		if err == nil {
			return nil
		}
		if !isProtoErr(err, proto.ErrNoRoom) {
			return friendly(err)
		}
	}
	err := a.createRaw(ctx, password, e2ee, id, "none")
	if isProtoErr(err, proto.ErrChannelBusy) {
		if cr := a.lookupChannel(ctx, id); cr.Room != "" {
			return friendly(a.joinRaw(ctx, a.discordServer(), cr.Room, password, false, "none"))
		}
	}
	return friendly(err)
}

// JoinChannel joins the session tied to the user's Discord voice channel.
func (a *App) JoinChannel(ctx context.Context, password string) error {
	a.mu.Lock()
	code, ok := a.discord.Room, a.discordReadyLocked()
	a.mu.Unlock()
	if code == "" {
		return errors.New("nobody shares in this Discord channel yet")
	}
	if !ok {
		return ErrDiscordServer
	}
	return a.join(ctx, a.discordServer(), code, password, false)
}

// ErrDiscordServer: Discord voice channels work on the built-in server
// only, for now.
var ErrDiscordServer = errors.New("Discord works on the Bellion Share server only for now: pick it at the bottom right")
