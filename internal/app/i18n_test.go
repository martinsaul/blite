package app

import (
	"net/netip"
	"testing"

	"blite/internal/i18n"
	"blite/internal/portmap"
	"blite/internal/session"
	"blite/internal/update"
)

func useLang(t *testing.T, tag string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	if err := i18n.SetPreference(tag); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { i18n.SetPreference("") })
}

// stateTexts are the texts the backend makes in English for the state's
// error, reachability, update and log lines (the session's notes are
// TestNotesTranslated's).
func stateTexts() []string {
	reach := func(s portmap.State) string {
		_, text := s.Describe()
		return text
	}
	ext := netip.MustParseAddrPort("203.0.113.5:4000")
	texts := []string{
		reach(portmap.State{Trying: true}),
		reach(portmap.State{Method: "UPnP", External: ext}),
		reach(portmap.State{Public: true}),
		reach(portmap.State{Method: "UPnP", Err: "no reply"}),
		reach(portmap.State{}),
		// update.Updater: the outcome of the last update, and problems.
		"Updated to build 12.",
		"The update to build 12 didn't start properly, so Bellion Share went back to build 11.",
		"The update to build 12 failed: health check timed out",
		"The update server sent an update that failed its signature check, so it was ignored.",
		"Installing the update failed: disk full",
		// The log box (cmd/blite's logInfo).
		"running",
		"sent 15:04",
		"could not send: timeout",
		"no log files in /tmp/logs",
		"no log folder: no such file",
		// App errors.
		"could not start sharing: not sharing",
		"rejoined, but could not restore the audio: no such device",
		session.ErrE2EEDowngrade.Error(),
	}
	for _, m := range serverMessages {
		texts = append(texts, m,
			"lost the connection to the room, and could not rejoin: "+m,
			"could not rejoin the call after the update: "+m)
	}
	return texts
}

// TestStateTextsTranslated: each of them is in the catalog.
func TestStateTextsTranslated(t *testing.T) {
	useLang(t, "de")
	for _, s := range stateTexts() {
		if i18n.Msg(s) == s {
			t.Errorf("not in the catalog: %q", s)
		}
	}
}

type testLogs struct{ Report string }

func (l testLogs) Localized() any { return testLogs{i18n.Msg(l.Report)} }

// TestStateLocalized: the page's copy of the state has the backend's
// English text in the app's language; the state itself stays English.
func TestStateLocalized(t *testing.T) {
	useLang(t, "de")
	hint := "Some loss: the link is close to full."
	notice := "You can't see Bob's stream: its quality is too high for your connection or computer right now."
	st := UIState{
		Error:  "could not start sharing: not sharing",
		Reach:  &Reach{Text: "Checking whether others can reach you...", OK: true},
		Update: &update.Info{Channel: "stable", Result: "Updated to build 12.", Problem: "Installing the update failed: disk full"},
		Logs:   testLogs{"sent 15:04"},
		Session: &session.State{
			Room:           "abc",
			SourceNote:     "Sharing stopped: the window you shared was closed.",
			ResolutionNote: "Your computer can't encode 4K fast enough (27 fps); sharing at 1080p.",
			ShareNotice:    "Bob started sharing",
			Members:        []session.Member{{Name: "Bob", Notice: notice, Hint: hint}},
		},
	}
	got, ok := st.Localized().(UIState)
	if !ok {
		t.Fatalf("Localized() = %T", st.Localized())
	}
	m := got.Session.Members[0]
	for _, c := range []struct{ got, en string }{
		{got.Error, st.Error},
		{got.Reach.Text, st.Reach.Text},
		{got.Update.Result, st.Update.Result},
		{got.Update.Problem, st.Update.Problem},
		{got.Logs.(testLogs).Report, st.Logs.(testLogs).Report},
		{got.Session.SourceNote, st.Session.SourceNote},
		{got.Session.ResolutionNote, st.Session.ResolutionNote},
		{got.Session.ShareNotice, st.Session.ShareNotice},
		{m.Notice, notice},
		{m.Hint, hint},
	} {
		if c.got == c.en || c.got != i18n.Msg(c.en) {
			t.Errorf("%q: got %q, want %q", c.en, c.got, i18n.Msg(c.en))
		}
	}
	if !got.Reach.OK || got.Update.Channel != "stable" || got.Session.Room != "abc" || m.Name != "Bob" {
		t.Errorf("other fields changed: %+v", got)
	}
	if st.Session.Members[0].Notice != notice || st.Update.Result != "Updated to build 12." || st.Reach.Text != "Checking whether others can reach you..." {
		t.Error("Localized changed the state itself")
	}
}
