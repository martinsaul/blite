package nui

import (
	"strings"
	"testing"

	"fyne.io/fyne/v2/test"

	"blite/internal/i18n"
	"blite/internal/session"
)

// A member who relays shows a Relay marker in the people list, with how
// many people it relays for on hover and in their panel, which also says
// which relay their video comes through.
func TestRelayMarker(t *testing.T) {
	i18n.SetPreference("en")
	defer i18n.SetPreference("")
	fa := test.NewApp()
	defer fa.Quit()
	u := &UI{a: &fakeBackend{}, fa: fa, tips: newTooltips()}
	r := newPeerRow(u, "c", func() {})

	r.update(session.Member{ID: "c", Name: "carol"})
	if r.ident.badge != "" || relayTip(r.m) != "" {
		t.Fatalf("not a relay: badge %q, tip %q", r.ident.badge, relayTip(r.m))
	}
	r.update(session.Member{ID: "c", Name: "carol", Owner: true, Relay: true, RelayFor: 3})
	if !strings.Contains(r.ident.badge, "Relay") || !strings.Contains(r.ident.badge, "(owner)") {
		t.Fatalf("badge %q", r.ident.badge)
	}
	if tip := relayTip(r.m); tip != "Relays video for 3 people" {
		t.Fatalf("tip %q", tip)
	}
	if tip := relayTip(session.Member{Relay: true, RelayFor: 1}); tip != "Relays video for 1 person" {
		t.Fatalf("tip %q", tip)
	}

	p := newPersonPanel(u, func() {})
	p.update(session.Member{ID: "b", Name: "bob", State: "connected", Pair: "via carol", Sharing: true, Via: "carol", ViaCheck: "altering"}, false)
	if got := p.pathLine.Text; !strings.Contains(got, "carol may be altering this video") {
		t.Fatalf("panel path line %q", got)
	}
}

// A volunteer sees its speed test result in the relay line; others don't.
func TestRelayTextUploadTest(t *testing.T) {
	i18n.SetPreference("en")
	defer i18n.SetPreference("")
	s := &session.State{Relay: []session.RelayEntry{{Name: "Sam", Me: true, Children: 6}}, UploadTestKbps: 38_200}
	if got := relayText(s); got != "Relays: You relay for 6 people. Upload test: 38.2 Mbit/s" {
		t.Fatalf("relay: %q", got)
	}
	s = &session.State{Relay: []session.RelayEntry{{Name: "Sam", Children: 6}}, RelayWaiting: []session.RelayEntry{{Me: true}}, UploadTestKbps: 900}
	if got := relayText(s); !strings.HasSuffix(got, "Upload test: 900 kbit/s") {
		t.Fatalf("standing by: %q", got)
	}
	s.RelayWaiting = nil
	if got := relayText(s); strings.Contains(got, "Upload test") {
		t.Fatalf("not volunteering: %q", got)
	}
}
