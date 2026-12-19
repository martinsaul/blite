package session

import (
	"testing"

	"blite/internal/i18n"
	"blite/internal/media"
)

// TestNotesTranslated: the notes, hints and reasons the session makes in
// English for people (the window and the web page show them through
// i18n.Msg) are in the catalog.
func TestNotesTranslated(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	if err := i18n.SetPreference("de"); err != nil {
		t.Fatal(err)
	}
	defer i18n.SetPreference("")

	var notes []string
	for _, m := range []Member{
		{State: "unreachable"},
		{State: "connected", Loss: 0.05},
		{State: "connected", Loss: 0.01},
		{State: "connected", RTTms: 300},
		{State: "connected", Pair: "relay"},
		{State: "connected", Limit: "cpu"},
	} {
		notes = append(notes, linkHint(m))
	}
	for _, c := range [][2]int{{60, 30}, {30, 20}, {45, 30}} {
		notes = append(notes, fpsDropNote(media.Res2160, c[0], 27, c[1]))
	}
	notes = append(notes, kickedReason("Bob", false), kickedReason("Bob", true), ErrE2EEDowngrade.Error(),
		// Made inline: the source notes, the step down, a member's notice,
		// a share notice, a lost seat.
		"Sharing stopped: the window you shared was closed.",
		"Sharing stopped: Bellion Share lost what you were sharing. Pick it again, or something else. If it keeps happening, send your logs.",
		"Your computer can't encode 4K fast enough (27 fps); sharing at 1080p.",
		"You can't see Bob's stream: its quality is too high for your connection or computer right now.",
		"Bob started sharing",
		"The server lost your place in the room (it restarted). Join again with the link.",
		// A camera's: why it stopped, and what it gives (camera.Fit).
		noteCameraGone, noteCameraBusy, noteCameraDenied, noteCameraOther,
		"Your camera gives at most 720p at 29.97 fps; sharing at that.",
		"Your camera gives at most 480p at 30 fps; sharing at 720p at 30 fps.",
	)
	for _, s := range notes {
		if i18n.Msg(s) == s {
			t.Errorf("not in the catalog: %q", s)
		}
	}
}
