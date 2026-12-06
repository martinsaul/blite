package nui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"

	"blite/internal/app"
	"blite/internal/i18n"
	"blite/internal/session"
)

type encryptBackend struct {
	fakeBackend
	encrypts int
	err      error
}

func (e *encryptBackend) Encrypt() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.encrypts++
	if e.err == nil {
		e.st.Session.Encrypted = true
	}
	return e.err
}

func (e *encryptBackend) setSession(owner, encrypted bool) {
	e.mu.Lock()
	e.st = app.UIState{Name: "Tin", Session: &session.State{Room: "ABCD-1234", IsOwner: owner, Encrypted: encrypted}}
	e.mu.Unlock()
}

// The padlock in the call's bottom-right corner: grey, open or closed, for
// members; white and open for the owner of an unencrypted session, whose
// tap asks and then turns encryption on; grey and closed, without action,
// once encrypted. An unencrypted session warns; a refusal shows a toast.
func TestPadlock(t *testing.T) {
	i18n.SetPreference("en")
	defer i18n.SetPreference("")
	fa := test.NewApp()
	defer fa.Quit()
	fa.Settings().SetTheme(themeFor())

	be := &encryptBackend{}
	be.setSession(false, false)
	u := &UI{a: be, fa: fa, tips: newTooltips()}
	u.win = fa.NewWindow("Bellion Share")
	defer u.win.Close()
	u.view = fyne.NewContainer()
	u.toasts = container.New(&cornerLayout{w: 400, pad: 16})
	u.win.SetContent(container.NewStack(u.view, u.toasts))
	u.win.Resize(fyne.NewSize(1100, 760))
	u.refresh()

	p := u.call.padlock
	warns := func() string {
		if !u.call.warn.Visible() {
			return ""
		}
		return u.call.warn.Text
	}
	for _, tc := range []struct {
		owner, encrypted bool
		res              fyne.Resource
		tap, warn        bool
	}{
		{false, false, padlockOpenGreyRes, false, true},
		{false, true, padlockGreyRes, false, false},
		{true, true, padlockGreyRes, false, false},
		{true, false, padlockOpenRes, true, true},
	} {
		be.setSession(tc.owner, tc.encrypted)
		u.refresh()
		if p.res != tc.res || (p.onTap != nil) != tc.tap || p.meaning == "" {
			t.Fatalf("owner %v encrypted %v: icon %s, tappable %v, tooltip %q", tc.owner, tc.encrypted, p.res.Name(), p.onTap != nil, p.meaning)
		}
		if got := strings.Contains(warns(), "Unencrypted connection"); got != tc.warn {
			t.Fatalf("owner %v encrypted %v: warning %q", tc.owner, tc.encrypted, warns())
		}
	}
	if !strings.Contains(warns(), "padlock") {
		t.Fatalf("the owner isn't told about the padlock: %q", warns())
	}

	// Refused: nothing changes, and a toast says who keeps it off.
	be.mu.Lock()
	be.err = &session.EncryptBlocked{Names: []string{"Alex"}}
	be.mu.Unlock()
	test.Tap(p)
	confirm := func() {
		t.Helper()
		top := u.win.Canvas().Overlays().Top()
		if top == nil || !slices.Contains(collectLabels(top), "This can't be turned off.") {
			t.Fatal("no confirmation before turning encryption on")
		}
		b := findButton(top, "Turn on encryption")
		if b == nil {
			t.Fatal("no Turn on encryption button")
		}
		test.Tap(b)
		u.bg.Wait()
	}
	confirm()
	waitToasts := func(n int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); len(u.toasts.Objects) != n; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d toasts, want %d", len(u.toasts.Objects), n)
			}
		}
	}
	waitToasts(1)
	if l := strings.Join(collectLabels(u.toasts), " "); !strings.Contains(l, "Alex") {
		t.Fatalf("toast doesn't name who blocks: %q", l)
	}

	// Cancelling does nothing; confirming turns it on.
	be.mu.Lock()
	be.err = nil
	be.mu.Unlock()
	test.Tap(p)
	test.Tap(findButton(u.win.Canvas().Overlays().Top(), "Cancel"))
	if be.encrypts != 1 {
		t.Fatalf("cancel encrypted: %d calls", be.encrypts)
	}
	test.Tap(p)
	confirm()
	u.refresh()
	if be.encrypts != 2 || p.res != padlockGreyRes || p.onTap != nil || strings.Contains(warns(), "Unencrypted") {
		t.Fatalf("after turning on: %d calls, icon %s, warn %q", be.encrypts, p.res.Name(), warns())
	}
	waitToasts(1) // no new toast

	// The share sheet can't turn a live encrypted session's encryption off.
	u.showShareSheet()
	if !u.sheet.e2eeSw.checked || !u.sheet.e2eeSw.disabled {
		t.Fatalf("share options in an encrypted call: checked %v disabled %v", u.sheet.e2eeSw.checked, u.sheet.e2eeSw.disabled)
	}
	be.setSession(true, false)
	u.refresh()
	u.sheet.update(u.st)
	if u.sheet.e2eeSw.disabled {
		t.Fatal("share options locked in an unencrypted call")
	}
}
