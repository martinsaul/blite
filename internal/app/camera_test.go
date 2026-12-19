package app

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"blite/internal/audio"
	"blite/internal/camera"
	"blite/internal/capture"
	"blite/internal/identity"
	"blite/internal/media"
	"blite/internal/server"
	"blite/internal/session"
)

// fakeCameraApp is an App with settings in a temp dir and the
// BLITE_FAKE_CAMERAS test cameras listed.
func fakeCameraApp(t *testing.T, cfg session.Config) *App {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("BLITE_FAKE_CAMERAS", "1")
	camera.Invalidate()
	t.Cleanup(camera.Invalidate)
	media.Init()
	cfg.Name, cfg.View = "alice", "none"
	cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	a := New(cfg, "none")
	t.Cleanup(a.Shutdown)
	return a
}

const (
	fakeCam     = "camera:test-mjpeg720"
	fakeCamName = "Test camera (MJPEG 720p)"
	missingCam  = "camera:0123456789ab"
)

// A camera goes without sound, like a screen: sound that followed a window
// goes off; sound the user turned on stays.
func TestCameraSound(t *testing.T) {
	for _, c := range []struct {
		cur  audio.Selection
		want string
	}{
		{audio.Selection{}, "none"},
		{audio.Selection{Mode: "none"}, "none"},
		{audio.Selection{Mode: "window"}, "none"},
		{audio.Selection{Mode: "system"}, "system"},
	} {
		if got := audioForSource(fakeCam, c.cur); got.Mode != c.want {
			t.Errorf("camera after %q: %q, want %q", c.cur.Mode, got.Mode, c.want)
		}
	}
	if !isCameraSource(fakeCam) || isCameraSource("window:0x1") {
		t.Error("isCameraSource")
	}
}

// Before a call: a camera is named by its friendly name, never its ID; a
// missing one is an error and changes nothing.
func TestCameraSourcePreCall(t *testing.T) {
	a := fakeCameraApp(t, session.Config{})
	if err := a.SetSource("window:0x307a2"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSource(fakeCam); err != nil {
		t.Fatal(err)
	}
	sh := a.State().(UIState).Share
	if sh.Source != fakeCam || sh.SourceName != fakeCamName || sh.Audio.Mode != "none" || sh.EffectiveSlow != session.SlowResolution {
		t.Fatalf("camera picked: source %q name %q audio %q slow %q", sh.Source, sh.SourceName, sh.Audio.Mode, sh.EffectiveSlow)
	}
	err := a.SetSource(missingCam)
	if err == nil || !strings.Contains(err.Error(), "isn't connected") || strings.Contains(err.Error(), "0123456789ab") {
		t.Fatalf("missing camera: %v", err)
	}
	if sh := a.State().(UIState).Share; sh.Source != fakeCam || sh.SourceName != fakeCamName {
		t.Fatalf("a missing camera changed the pick: %q %q", sh.Source, sh.SourceName)
	}

	src := a.Sources().(map[string]any)
	var found bool
	for _, tg := range src["targets"].([]capture.Target) {
		if tg.Kind == "camera" {
			if tg.Source == fakeCam && tg.Name == fakeCamName {
				found = true
			}
			if strings.Contains(tg.Name, "test-") {
				t.Errorf("a camera named by its ID: %+v", tg)
			}
		}
	}
	if !found {
		t.Fatalf("Sources lists no fake camera: %+v", src)
	}
}

// In a call: sharing a camera names it; a missing one is an error and
// keeps what was shared.
func TestCameraSourceInCall(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	a := fakeCameraApp(t, session.Config{Server: "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws", NoPlayback: true})
	if err := a.Create(context.Background(), "", false); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSource(fakeCam); err != nil {
		t.Fatal(err)
	}
	st := a.State().(UIState)
	if st.Session == nil || st.Session.Source != fakeCam || st.Share.SourceName != fakeCamName || st.Share.Audio.Mode != "none" {
		t.Fatalf("sharing a camera: %+v name %q", st.Session, st.Share.SourceName)
	}
	if err := a.SetSource(missingCam); err == nil || !strings.Contains(err.Error(), "isn't connected") {
		t.Fatalf("missing camera: %v", err)
	}
	if st := a.State().(UIState); st.Session.Source != fakeCam {
		t.Fatalf("a missing camera stopped the share: %q", st.Session.Source)
	}
	// A pick that fails to start (no X display for this window here) keeps
	// the last pick on Home: source, name and sound.
	fakeWindowPIDs(t, 4242)
	windowSrc := "window:0x307a2"
	if os.Getenv("DISPLAY") != "" {
		windowSrc = "window:0x7ffffff1" // no such window
	}
	if err := a.SetSource(windowSrc); err == nil {
		t.Skip("the window started sharing here")
	}
	a.mu.Lock()
	home, info, snd := a.homeSource, a.srcInfo, a.audio
	a.mu.Unlock()
	if home != fakeCam || info.src != fakeCam || info.name != fakeCamName || snd.Mode != "none" {
		t.Fatalf("after a failed pick: home %q info %+v audio %q", home, info, snd.Mode)
	}
}

// A camera that moved to another USB port has another ID: a source with
// the old one finds it by the name it had, and shares it under the new ID.
func TestCameraFoundByName(t *testing.T) {
	a := fakeCameraApp(t, session.Config{})
	t.Setenv("BLITE_FAKE_CAMERAS", "moved")
	camera.Invalidate()
	camera.Remember("test-mjpeg720", fakeCamName) // as a resume does after a restart
	if err := a.SetSource(fakeCam); err != nil {
		t.Fatal(err)
	}
	if sh := a.State().(UIState).Share; sh.Source != fakeCam+"-moved" || sh.SourceName != fakeCamName {
		t.Fatalf("moved camera: source %q name %q", sh.Source, sh.SourceName)
	}
}

// A resume carries the camera and its name; a camera that is gone after the
// restart shows the error and shares nothing.
func TestCameraResume(t *testing.T) {
	f := tempResume(t)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	key := identity.Ephemeral()
	a := fakeCameraApp(t, session.Config{Server: ws, NoPlayback: true, Identity: key})
	ctx := context.Background()
	if err := a.Create(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSource(fakeCam); err != nil {
		t.Fatal(err)
	}
	if !a.leaveForUpdate() {
		t.Fatal("not in a call")
	}
	r, ok := readResume(time.Now())
	if !ok || r.Source != fakeCam || r.SourceName != fakeCamName {
		t.Fatalf("resume file: %+v %v", r, ok)
	}

	a2 := New(session.Config{Server: ws, Name: "alice", View: "none", NoPlayback: true, Log: quiet, Identity: key}, "none")
	defer a2.Shutdown()
	if ok, err := a2.Resume(ctx); !ok || err != nil {
		t.Fatalf("resume: %v %v", ok, err)
	}
	if st := a2.State().(UIState); st.Session == nil || st.Session.Source != fakeCam || st.Share.SourceName != fakeCamName {
		t.Fatalf("resumed: %+v name %q", st.Session, st.Share.SourceName)
	}
	room := a2.State().(UIState).Session.Room
	if !a2.leaveForUpdate() {
		t.Fatal("not in a call")
	}

	// The camera is gone by the next start.
	r, _ = readResume(time.Now())
	r.Source, r.SourceName = missingCam, "Desk Cam"
	if err := writeResume(r, time.Now()); err != nil {
		t.Fatal(err)
	}
	a3 := New(session.Config{Server: ws, Name: "alice", View: "none", NoPlayback: true, Log: quiet, Identity: key}, "none")
	defer a3.Shutdown()
	if ok, err := a3.Resume(ctx); !ok || err != nil {
		t.Fatalf("resume without the camera: %v %v", ok, err)
	}
	st := a3.State().(UIState)
	if st.Session == nil || st.Session.Room != room || st.Session.Source != "" || !strings.Contains(st.Error, "isn't connected") {
		t.Fatalf("resumed without the camera: %+v err %q", st.Session, st.Error)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatalf("resume file kept: %v", err)
	}
}
