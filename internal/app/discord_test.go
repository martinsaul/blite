package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blite/internal/secret"
)

func TestDiscordTokenSealedRoundTripAndMigration(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("APPDATA", cfgDir)

	oldEnabled, oldProtect, oldUnprotect := secret.Enabled, secret.Protect, secret.Unprotect
	t.Cleanup(func() {
		secret.Enabled = oldEnabled
		secret.Protect = oldProtect
		secret.Unprotect = oldUnprotect
	})
	secret.Enabled = true
	goodProtect := func(b []byte) ([]byte, error) {
		out := make([]byte, len(b))
		for i, v := range b {
			out[i] = v ^ 0x5a
		}
		return append([]byte("win:"), out...), nil
	}
	goodUnprotect := func(b []byte) ([]byte, error) {
		rest, ok := strings.CutPrefix(string(b), "win:")
		if !ok {
			return nil, os.ErrPermission
		}
		out := make([]byte, len(rest))
		for i := range len(rest) {
			out[i] = rest[i] ^ 0x5a
		}
		return out, nil
	}
	secret.Protect = goodProtect
	secret.Unprotect = goodUnprotect

	p, err := discordTokenFile()
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// 1. Round trip: save seals on disk, load decrypts back.
	want := &discordToken{Access: "acc-secret-1", Refresh: "ref-secret-1", Expires: exp}
	saveDiscordToken(want)

	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !secret.Sealed(strings.TrimSpace(string(raw))) {
		t.Fatalf("discord.json was not sealed on save: %q", raw)
	}
	if strings.Contains(string(raw), want.Access) || strings.Contains(string(raw), want.Refresh) {
		t.Fatalf("discord.json leaked plaintext token: %q", raw)
	}
	got := loadDiscordToken()
	if got == nil || got.Access != want.Access || got.Refresh != want.Refresh || !got.Expires.Equal(want.Expires) {
		t.Fatalf("round-trip loadDiscordToken = %+v, want %+v", got, want)
	}

	// 2. Migration: old plaintext discord.json loads and is re-saved sealed.
	legacy := &discordToken{Access: "legacy-acc-2", Refresh: "legacy-ref-2", Expires: exp}
	lb, _ := json.Marshal(legacy)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, lb, 0o600); err != nil {
		t.Fatal(err)
	}
	got = loadDiscordToken()
	if got == nil || got.Access != legacy.Access || got.Refresh != legacy.Refresh || !got.Expires.Equal(legacy.Expires) {
		t.Fatalf("migrated loadDiscordToken = %+v, want %+v", got, legacy)
	}
	migratedRaw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !secret.Sealed(strings.TrimSpace(string(migratedRaw))) {
		t.Fatalf("discord.json not re-saved sealed after plaintext load: %q", migratedRaw)
	}
	if strings.Contains(string(migratedRaw), legacy.Access) || strings.Contains(string(migratedRaw), legacy.Refresh) {
		t.Fatalf("migrated discord.json still contains plaintext: %q", migratedRaw)
	}
	got2 := loadDiscordToken()
	if got2 == nil || got2.Access != legacy.Access || got2.Refresh != legacy.Refresh || !got2.Expires.Equal(legacy.Expires) {
		t.Fatalf("reload after migration = %+v, want %+v", got2, legacy)
	}

	// 3. Unreadable sealed token (e.g. copied from another user/machine) returns nil.
	secret.Unprotect = func([]byte) ([]byte, error) { return nil, os.ErrPermission }
	if foreign := loadDiscordToken(); foreign != nil {
		t.Fatalf("foreign sealed token loaded as %+v, want nil", foreign)
	}
	secret.Unprotect = goodUnprotect

	// 4. Seal error does not fall back to plaintext.
	saveDiscordToken(nil)
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("saveDiscordToken(nil) did not remove file: err=%v", err)
	}
	secret.Protect = func([]byte) ([]byte, error) { return nil, os.ErrPermission }
	saveDiscordToken(want)
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("saveDiscordToken wrote file when Seal failed: err=%v", err)
	}
}
