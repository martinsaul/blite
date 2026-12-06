package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blite/internal/identity"
	"blite/internal/media"
	"blite/internal/session"
)

// An old install's RPC token neither selects Discord's local RPC nor stays
// on disk: without the server's bot, Discord stays off.
func TestRunDiscordDropsOldRPCToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	tok := filepath.Join(cfg, "blite", "discord.json")
	if err := os.MkdirAll(filepath.Dir(tok), 0o700); err != nil {
		t.Fatal(err)
	}
	old := `{"access_token":"a","refresh_token":"r","expires":"2099-01-01T00:00:00Z"}`
	if err := os.WriteFile(tok, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	fake := httptest.NewServer(http.NotFoundHandler()) // a server without the bot
	defer fake.Close()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := New(session.Config{Server: "ws" + strings.TrimPrefix(fake.URL, "http") + "/ws", Name: "alice", Identity: identity.Ephemeral(), View: media.ViewCount, Log: quiet}, "none")
	defer a.Shutdown()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		a.RunDiscord(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunDiscord kept running without the server's bot")
	}
	if _, err := os.Stat(tok); !os.IsNotExist(err) {
		t.Fatalf("old discord.json still there: err=%v", err)
	}
	a.mu.Lock()
	d := a.discord
	a.mu.Unlock()
	if d.Status != "" {
		t.Fatalf("discord state %+v, want off", d)
	}
}
