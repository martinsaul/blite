package nui

import (
	"errors"
	"strings"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"blite/internal/app"
	"blite/internal/i18n"
	"blite/internal/session"
)

type kickCall struct {
	id  string
	ban bool
}

type kickBackend struct {
	fakeBackend
	kicks   []kickCall
	kickErr error
}

func (k *kickBackend) Kick(id string, ban bool) error {
	k.mu.Lock()
	k.kicks = append(k.kicks, kickCall{id: id, ban: ban})
	err := k.kickErr
	k.mu.Unlock()
	return err
}

func findButton(o fyne.CanvasObject, label string) *widget.Button {
	if b, ok := o.(*widget.Button); ok && b.Text == label {
		return b
	}
	if c, ok := o.(*fyne.Container); ok {
		for _, ch := range c.Objects {
			if b := findButton(ch, label); b != nil {
				return b
			}
		}
	}
	if w, ok := o.(fyne.Widget); ok {
		for _, ch := range test.WidgetRenderer(w).Objects() {
			if b := findButton(ch, label); b != nil {
				return b
			}
		}
	}
	return nil
}

func collectLabels(o fyne.CanvasObject) []string {
	var out []string
	if l, ok := o.(*widget.Label); ok && l.Text != "" {
		out = append(out, l.Text)
	}
	if c, ok := o.(*fyne.Container); ok {
		for _, ch := range c.Objects {
			out = append(out, collectLabels(ch)...)
		}
	}
	if w, ok := o.(fyne.Widget); ok {
		for _, ch := range test.WidgetRenderer(w).Objects() {
			out = append(out, collectLabels(ch)...)
		}
	}
	return out
}

// TestPanelKickConfirmAndError verifies that every confirmed Disconnect/Ban
// click in the person panel calls Backend.Kick, surfaces errors in a dialog,
// and removes the member and hides the panel once the member leaves state.
func TestPanelKickConfirmAndError(t *testing.T) {
	i18n.SetPreference("en")
	defer i18n.SetPreference("")

	fa := test.NewApp()
	defer fa.Quit()
	fa.Settings().SetTheme(themeFor())

	be := &kickBackend{}
	be.st = app.UIState{
		Name: "Tin",
		Session: &session.State{
			Room:    "ABCD-1234",
			IsOwner: true,
			Members: []session.Member{
				{ID: "old-alex", Name: "Alex", State: "unreachable"},
			},
		},
	}

	u := &UI{a: be, fa: fa, tips: newTooltips()}
	u.win = fa.NewWindow("Bellion Share")
	defer u.win.Close()
	u.view = fyne.NewContainer()
	u.win.SetContent(u.view)
	u.win.Resize(fyne.NewSize(1100, 760))
	u.refresh()

	u.call.selectPeer("old-alex")
	if !u.call.panel.root.Visible() {
		t.Fatal("person panel did not open for unreachable member")
	}
	if u.call.panel.kickBtn.Disabled() || u.call.panel.banBtn.Disabled() {
		t.Fatal("Disconnect/Ban buttons should be enabled for an unreachable member")
	}
	if !u.call.panel.makeOwn.Disabled() {
		t.Fatal("Make owner button should be disabled for an unreachable member")
	}

	// Confirm Disconnect twice: every confirmed click must invoke Kick.
	for want := 1; want <= 2; want++ {
		test.Tap(u.call.panel.kickBtn)
		top := u.win.Canvas().Overlays().Top()
		if top == nil {
			t.Fatalf("attempt %d: confirm dialog did not open", want)
		}
		confirmBtn := findButton(top, "Disconnect")
		if confirmBtn == nil {
			t.Fatalf("attempt %d: Disconnect button not found in confirm dialog", want)
		}
		test.Tap(confirmBtn)
		u.bg.Wait()

		be.mu.Lock()
		n := len(be.kicks)
		last := be.kicks[n-1]
		be.mu.Unlock()
		if n != want || last != (kickCall{id: "old-alex", ban: false}) {
			t.Fatalf("attempt %d: kicks=%d last=%+v", want, n, last)
		}
	}

	// When Kick fails, an error dialog must surface to the user.
	be.mu.Lock()
	be.kickErr = errors.New("only the room's owner can do that")
	be.mu.Unlock()

	test.Tap(u.call.panel.banBtn)
	top := u.win.Canvas().Overlays().Top()
	if top == nil {
		t.Fatal("ban confirm dialog did not open")
	}
	banConfirm := findButton(top, "Ban")
	if banConfirm == nil {
		t.Fatal("Ban button not found in confirm dialog")
	}
	test.Tap(banConfirm)
	u.bg.Wait()

	be.mu.Lock()
	last := be.kicks[len(be.kicks)-1]
	be.mu.Unlock()
	if last != (kickCall{id: "old-alex", ban: true}) {
		t.Fatalf("ban kick call = %+v", last)
	}
	errOverlay := u.win.Canvas().Overlays().Top()
	if errOverlay == nil {
		t.Fatal("expected error dialog after failed kick")
	}
	labels := strings.Join(collectLabels(errOverlay), " | ")
	if !strings.Contains(labels, "Only the room's owner can do that") {
		t.Fatalf("error dialog text = %q, want owner error", labels)
	}
	if okBtn := findButton(errOverlay, "OK"); okBtn != nil {
		test.Tap(okBtn)
	}

	// Once the kicked member leaves state, the row and panel must disappear.
	be.mu.Lock()
	be.st.Session.Members = nil
	be.mu.Unlock()
	u.refresh()

	if len(u.call.people) != 0 {
		t.Fatalf("people rows remaining after kick: %d", len(u.call.people))
	}
	if u.call.panel.root.Visible() {
		t.Fatal("person panel stayed visible after member vanished")
	}
}
