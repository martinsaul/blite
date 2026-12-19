package session

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"blite/internal/camera"
	"blite/internal/media"
	"blite/internal/proto"
	"blite/internal/server"
)

// cameraSession is a call sharing nothing yet, with the BLITE_FAKE_CAMERAS
// test cameras listed (the camera ID key in a temp dir).
func cameraSession(t *testing.T) *Session {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("BLITE_FAKE_CAMERAS", "1")
	camera.Invalidate()
	t.Cleanup(camera.Invalidate)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	t.Cleanup(ts.Close)
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	s, err := Create(context.Background(), Config{Server: ws, Name: "cam", View: "none", NoPlayback: true, Log: quiet}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.mu.Lock()
	s.neverIdle = true // nobody watches here, and a paused camera sends nothing
	s.mu.Unlock()
	return s
}

const (
	camMJPEG720 = media.SourceKind(camera.SourcePrefix + "test-mjpeg720")
	camCard     = media.SourceKind(camera.SourcePrefix + "test-yuy2-1080p60")
	camFail     = media.SourceKind(camera.SourcePrefix + "test-fail")
)

// SlowAuto on a camera keeps the frame rate and lowers the resolution, like
// game mode; an explicit choice is kept; screens follow the frame rate.
func TestCameraSlowViewerAuto(t *testing.T) {
	auto30 := NormalizeShareOptions(ShareOptions{FPS: 30})
	for _, c := range []struct {
		o    ShareOptions
		kind media.SourceKind
		want string
	}{
		{auto30, camMJPEG720, SlowResolution},
		{auto30, "camera:0123456789ab", SlowResolution},
		{auto30, media.SourceScreen, SlowFPS},
		{auto30, "window:0x42", SlowFPS},
		{auto30, "", SlowFPS},
		{NormalizeShareOptions(ShareOptions{FPS: 30, SlowViewer: SlowFPS}), camMJPEG720, SlowFPS},
		{NormalizeShareOptions(ShareOptions{FPS: 60}), media.SourceScreen, SlowResolution},
	} {
		if got := c.o.EffectiveSlowViewerFor(c.kind); got != c.want {
			t.Errorf("%+v on %s: %s, want %s", c.o, c.kind, got, c.want)
		}
	}
	if modeForOptions(auto30, camMJPEG720) != media.ModeGame || modeForOptions(auto30, media.SourceScreen) != media.ModeDesktop {
		t.Error("modeForOptions ignores the camera rule")
	}
	// cpuStep: a camera at 30 fps with SlowAuto lowers the size, not the rate.
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Session{cfg: Config{Log: quiet}, shareOpts: auto30, srcKind: camMJPEG720}
	if s.cpuStep(media.Res1080, nil, 20) || s.cpuFPS != 0 {
		t.Errorf("cpuStep stepped a camera's frame rate: cpuFPS %d", s.cpuFPS)
	}
}

// A camera shares at what it gives (the top layer clamped to its mode, the
// slow-viewer rule for cameras); s.res stays the choice, so a screen after
// it shares at the chosen size again.
func TestCameraFitAndBackToScreen(t *testing.T) {
	s := cameraSession(t)
	s.mu.Lock()
	s.noEncodeCheck = true // steps down only by hand below
	s.mu.Unlock()
	if err := s.SetResolution(media.Res1080); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSource(camMJPEG720); err != nil {
		t.Fatal(err)
	}
	st := s.State()
	if st.Resolution != "1080p" || st.HighFPS != 30 || st.EffectiveSlow != SlowResolution || !strings.Contains(st.ResolutionNote, "at most 720p") {
		t.Fatalf("camera: res %s highFPS %d slow %s note %q", st.Resolution, st.HighFPS, st.EffectiveSlow, st.ResolutionNote)
	}
	s.mu.Lock()
	res, fps := s.effectiveLocked()
	s.mu.Unlock()
	if res != media.Res720 || fps != 30 {
		t.Fatalf("effective %s at %d, want 720p at 30", res, fps)
	}
	if top, mfps, steps := s.mesh.ShareConfig(); top != 720 || mfps != 30 || steps {
		t.Fatalf("mesh share config top %d fps %d fpsSteps %v, want 720, 30, false", top, mfps, steps)
	}

	// A capture card at 4K60 asked: 1080p60, the frame rate kept.
	if err := s.SetShareOptions(ShareOptions{FPS: 60, MinHeight: 360, SmallerCopy: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetResolution(media.Res2160); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSource(camCard); err != nil {
		t.Fatal(err)
	}
	if top, mfps, _ := s.mesh.ShareConfig(); top != 1080 || mfps != 60 || s.HighFPS() != 60 {
		t.Fatalf("card: top %d fps %d highFPS %d, want 1080p60", top, mfps, s.HighFPS())
	}
	if st := s.State(); st.Resolution != "2160p" || !strings.Contains(st.ResolutionNote, "at most 1080p") {
		t.Fatalf("card: res %s note %q", st.Resolution, st.ResolutionNote)
	}

	// The encoder can't keep up with the card at 1080p: it steps down to
	// 720p like a screen, and the choice (4K) is what a retry goes back to.
	s.mu.Lock()
	src, eff := s.src, s.srcRes
	s.mu.Unlock()
	if eff != media.Res1080 {
		t.Fatalf("card at 4K chosen: %s", eff)
	}
	s.mu.Lock()
	s.resHelped = true // an earlier step down helped: below 1080p is allowed
	s.mu.Unlock()
	if lower := s.slowEncoder(src, media.Res1080, 25); lower != media.Res720 {
		t.Fatalf("slowEncoder: %q, want 720p", lower)
	}
	s.mu.Lock()
	choice, want := s.res, s.resWant
	s.mu.Unlock()
	if choice != media.Res720 || want != media.Res2160 {
		t.Fatalf("after the step down: res %s, resWant %s", choice, want)
	}
	if err := s.SetSource(camCard); err != nil {
		t.Fatal(err)
	}
	if top, _, _ := s.mesh.ShareConfig(); top != 720 {
		t.Fatalf("top after the step down: %d", top)
	}
	if err := s.SetResolution(media.Res1080); err != nil { // a size picked: no retry pending
		t.Fatal(err)
	}
	if top, _, _ := s.mesh.ShareConfig(); top != 1080 {
		t.Fatalf("the camera at 1080p chosen again: top %d", top)
	}

	// Back to a screen at 720p30 chosen: the choice again, the camera's note gone.
	if err := s.SetShareOptions(ShareOptions{FPS: 30, MinHeight: 360, SmallerCopy: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetResolution(media.Res720); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSource(camMJPEG720); err != nil {
		t.Fatal(err)
	}
	if st := s.State(); st.ResolutionNote != "" {
		t.Fatalf("a camera that gives what is asked has a note: %q", st.ResolutionNote)
	}
	if err := s.SetResolution(media.Res1080); err != nil { // restarts the camera: 720p again
		t.Fatal(err)
	}
	if st := s.State(); !strings.Contains(st.ResolutionNote, "at most 720p") {
		t.Fatalf("no note at 1080p: %q", st.ResolutionNote)
	}
	if err := s.SetSource(media.SourceTest); err != nil {
		t.Fatal(err)
	}
	st = s.State()
	if top, _, steps := s.mesh.ShareConfig(); top != 1080 || !steps || st.Resolution != "1080p" || st.ResolutionNote != "" || st.EffectiveSlow != SlowFPS {
		t.Fatalf("screen after camera: top %d fpsSteps %v res %s note %q slow %s", top, steps, st.Resolution, st.ResolutionNote, st.EffectiveSlow)
	}
	if err := s.SetSource(camMJPEG720); err != nil {
		t.Fatal(err)
	}
	if m := s.State().Mode; m != string(media.ModeGame) {
		t.Fatalf("camera mode %s, want game", m)
	}
	if err := s.SetSource("none"); err != nil {
		t.Fatal(err)
	}
	if top, _, _ := s.mesh.ShareConfig(); top != 0 || media.LiveVideoSources() != 0 {
		t.Fatalf("after stopping: top %d, %d sources live", top, media.LiveVideoSources())
	}
	if st := s.State(); st.Mode != string(media.ModeDesktop) || st.EffectiveSlow != SlowFPS || st.ResolutionNote != "" {
		t.Fatalf("after the camera stopped: mode %s slow %s note %q", st.Mode, st.EffectiveSlow, st.ResolutionNote)
	}
}

// A camera whose stream ends (test-fail: unplugged) stops sharing with the
// disconnected note.
func TestCameraDisconnectedNote(t *testing.T) {
	s := cameraSession(t)
	if err := s.SetSource(camFail); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the disconnected note", 10*time.Second, func() bool { return s.State().SourceNote != "" })
	if st := s.State(); st.SourceNote != noteCameraGone || st.Source != "" {
		t.Fatalf("note %q source %q", st.SourceNote, st.Source)
	}
}

// A camera that sent frames and stops counts as lost; one that hasn't sent
// its first yet gets the start-up grace; a screen that sends none (a still
// window) is never lost, however often it is looked at.
func TestCameraStallWatchdog(t *testing.T) {
	s := cameraSession(t)
	var looks atomic.Int64
	frames := atomic.Int64{}
	frames.Store(7)
	s.mu.Lock()
	s.watchEvery, s.stallAfter, s.firstFrame = 50*time.Millisecond, 300*time.Millisecond, 1500*time.Millisecond
	s.offeredHook = func(*media.VideoSource) int { looks.Add(1); return int(frames.Load()) }
	s.noEncodeCheck = true
	s.mu.Unlock()

	if err := s.SetSource(media.SourceTest); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // > 3x stallAfter, with the count frozen
	if st := s.State(); st.Source != string(media.SourceTest) || st.SourceNote != "" || looks.Load() < 10 {
		t.Fatalf("a still screen: source %q note %q, looked %d times", st.Source, st.SourceNote, looks.Load())
	}

	// No first frame yet: the grace, then lost.
	frames.Store(0)
	start := time.Now()
	if err := s.SetSource(camMJPEG720); err != nil {
		t.Fatal(err)
	}
	time.Sleep(800 * time.Millisecond)
	if st := s.State(); st.Source != string(camMJPEG720) || st.SourceNote != "" {
		t.Fatalf("lost before the first-frame grace: source %q note %q", st.Source, st.SourceNote)
	}
	waitFor(t, "the first-frame grace to end", 5*time.Second, func() bool { return s.State().SourceNote != "" })
	if d := time.Since(start); d < 1500*time.Millisecond {
		t.Fatalf("lost after %v, before the grace", d)
	}
	if st := s.State(); st.SourceNote != noteCameraGone || st.Source != "" {
		t.Fatalf("note %q source %q", st.SourceNote, st.Source)
	}

	// Frames flow, then stop: lost stallAfter later.
	frames.Store(1)
	if err := s.SetSource(camMJPEG720); err != nil {
		t.Fatal(err)
	}
	for range 10 { // flowing for a while
		frames.Add(5)
		time.Sleep(50 * time.Millisecond)
	}
	if st := s.State(); st.Source != string(camMJPEG720) {
		t.Fatalf("a flowing camera stopped: %q", st.SourceNote)
	}
	stopped := time.Now()
	waitFor(t, "the stall watchdog", 5*time.Second, func() bool { return s.State().SourceNote != "" })
	if d := time.Since(stopped); d < 300*time.Millisecond || d > 3*time.Second { // a loaded machine's late tick restarts the clock
		t.Fatalf("stall seen after %v, want about 300 ms", d)
	}
	if st := s.State(); st.SourceNote != noteCameraGone || st.Source != "" {
		t.Fatalf("note %q source %q", st.SourceNote, st.Source)
	}
}

// The watchdog's clock: 10 s for the first frame, 3 s once frames flowed,
// and a sleep (a long gap between looks) starts it again.
func TestStallWatch(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	sec := time.Second

	w := newStallWatch(0, t0, 2*sec, cameraFirstFrame, cameraStall)
	for _, d := range []time.Duration{2, 4, 6, 8} {
		if _, lost := w.tick(at(d*sec), 0); lost {
			t.Fatalf("no first frame after %ds: lost before the grace", d)
		}
	}
	if _, lost := w.tick(at(10*sec), 0); !lost {
		t.Fatal("no first frame after 10 s: not lost")
	}

	w = newStallWatch(0, t0, 2*sec, cameraFirstFrame, cameraStall)
	w.tick(at(2*sec), 30) // frames flow
	w.tick(at(4*sec), 90)
	if _, lost := w.tick(at(6*sec), 90); lost {
		t.Fatal("lost 2 s after the last frame")
	}
	if d, lost := w.tick(at(8*sec), 90); !lost || d != 4*sec {
		t.Fatalf("4 s without frames: lost %v after %v", lost, d)
	}

	// Asleep for an hour between two looks: the clock starts again.
	w = newStallWatch(50, t0, 2*sec, cameraFirstFrame, cameraStall)
	if _, lost := w.tick(at(time.Hour), 50); lost {
		t.Fatal("lost on waking up")
	}
	if _, lost := w.tick(at(time.Hour+2*sec), 50); lost {
		t.Fatal("lost 2 s after waking up")
	}
	if _, lost := w.tick(at(time.Hour+4*sec), 50); !lost {
		t.Fatal("not lost 4 s after waking up without frames")
	}

	// Paused for nobody watching, then resumed: the first-frame grace
	// again, then the short limit once frames flow.
	w = newStallWatch(0, t0, 2*sec, cameraFirstFrame, cameraStall)
	w.tick(at(2*sec), 60)
	for _, d := range []time.Duration{4, 30, 60} {
		w.paused(at(d*sec), 60)
	}
	if _, lost := w.tick(at(66*sec), 60); lost {
		t.Fatal("lost 6 s after resuming: before the grace")
	}
	if _, lost := w.tick(at(70*sec), 60); !lost {
		t.Fatal("not lost 10 s after resuming without frames")
	}
	w.paused(at(80*sec), 60)
	w.tick(at(82*sec), 70) // frames again
	if _, lost := w.tick(at(86*sec), 70); !lost {
		t.Fatal("not lost 4 s after frames stopped once resumed")
	}
}

func TestCameraLostNotes(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{nil, noteCameraGone},
		{camera.ErrNotFound, noteCameraGone},
		{errFake("Device or resource busy"), noteCameraBusy},
		{errFake("Permission denied"), noteCameraDenied},
	} {
		if got := cameraLostNote(camMJPEG720, c.err); got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
}

type errFake string

func (e errFake) Error() string { return string(e) }

// End to end: alice shares a fake MJPEG camera in an encrypted room and
// bob decodes it, at the camera's 720p; when the camera goes (test-fail)
// alice's sharing stops with the note and no capture is left running.
func TestCameraShareEndToEnd(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("BLITE_FAKE_CAMERAS", "1")
	camera.Invalidate()
	t.Cleanup(camera.Invalidate)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(server.New(server.Config{Log: quiet}))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	cm := &proto.ClientMeta{AppVersion: "0.1.0", Build: proto.E2EEBuild}
	cfg := func(n string) Config {
		return Config{Server: ws, Name: n, View: media.ViewCount, Client: cm, E2EE: true, Log: quiet}
	}
	ctx := context.Background()
	a, err := Create(ctx, cfg("alice"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.SetResolution(media.Res1080); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSource(camMJPEG720); err != nil {
		t.Fatal(err)
	}
	b, err := Join(ctx, cfg("bob"), a.sig.Welcome.Room, a.pw)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	framesGrow(t, "bob decodes alice's camera", b, "alice")
	if top, _, _ := a.mesh.ShareConfig(); top != 720 {
		t.Fatalf("alice shares the 720p camera at top %d", top)
	}
	if st := a.State(); st.Source != string(camMJPEG720) || st.Resolution != "1080p" || !strings.Contains(st.ResolutionNote, "at most 720p") {
		t.Fatalf("alice: source %q res %s note %q", st.Source, st.Resolution, st.ResolutionNote)
	}

	// The camera goes: sharing stops on its own, with the note.
	if err := a.SetSource(camFail); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the disconnected note", 20*time.Second, func() bool { return a.State().SourceNote != "" })
	if st := a.State(); st.SourceNote != noteCameraGone || st.Source != "" || media.LiveVideoSources() != 0 {
		t.Fatalf("after the camera went: note %q source %q, %d sources running", st.SourceNote, st.Source, media.LiveVideoSources())
	}
}
