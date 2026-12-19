package media

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"blite/internal/camera"
	"blite/internal/gst"
)

// fakeCameras lists the BLITE_FAKE_CAMERAS test cameras for one test. The
// camera ID key goes to a temp dir, never the user's config.
func fakeCameras(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("BLITE_FAKE_CAMERAS", "1")
	camera.Invalidate()
	t.Cleanup(camera.Invalidate)
	Init()
}

func yes() *bool { b := true; return &b }

// Both fake cameras (MJPEG decoded, raw YUY2 converted) feed every layer.
func TestCameraSourceLayers(t *testing.T) {
	fakeCameras(t)
	for _, tc := range []struct {
		id   string
		opts LayerOpts
	}{
		{"test-mjpeg720", LayerOpts{Resolution: Res720, FPS: 30, SmallerCopy: yes(), Renditions: []int{540}}},
		{"test-yuy2-1080p60", LayerOpts{Resolution: Res1080, FPS: 60, SmallerCopy: yes(), Renditions: []int{720, 540}}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			var aus [NumLayers]atomic.Int64
			vs, enc, err := StartVideoSourceOpts(SourceKind(camera.Source(tc.id)), tc.opts, "", "", func(layer int, _ AccessUnit) {
				aus[layer].Add(1)
			})
			if err != nil {
				t.Fatal(err)
			}
			defer vs.Stop()
			layers := LayersForOpts(tc.opts)
			deadline := time.Now().Add(10 * time.Second)
			for {
				missing := []int{}
				for i, l := range layers {
					if l.Height > 0 && aus[i].Load() < 5 {
						missing = append(missing, i)
					}
				}
				if len(missing) == 0 {
					break
				}
				select {
				case err := <-vs.Err:
					t.Fatalf("source: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("layers %v had under 5 access units after 10 s (encoder %s)", missing, enc)
				}
				time.Sleep(100 * time.Millisecond)
			}
			t.Logf("encoder %s, high %d, low %d access units", enc, aus[High].Load(), aus[Low].Load())
		})
	}
}

// grabPreview returns one I420 PreviewW x PreviewH frame from an intervideo
// channel, taken after frames have flowed for a moment.
func grabPreview(t *testing.T, ch string) []byte {
	t.Helper()
	view, err := launch(fmt.Sprintf("intervideosrc channel=%s %s ! videoconvert ! "+
		"video/x-raw,format=I420,width=%d,height=%d ! appsink name=out sync=false max-buffers=1 drop=true", ch, interHold, PreviewW, PreviewH))
	if err != nil {
		t.Fatal(err)
	}
	defer view.Stop()
	out, err := view.element("out")
	if err != nil {
		t.Fatal(err)
	}
	if err := view.start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	data, _, err := out.Pull(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The SMPTE bars run white (left) to blue (right) along the top: a
// mirrored self-preview has blue on the left.
func TestCameraPreviewMirrored(t *testing.T) {
	fakeCameras(t)
	ref, err := launch(fmt.Sprintf("videotestsrc pattern=smpte num-buffers=1 ! video/x-raw,format=I420,width=%d,height=%d ! appsink name=out sync=false", PreviewW, PreviewH))
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Stop()
	out, err := ref.element("out")
	if err != nil {
		t.Fatal(err)
	}
	if err := ref.start(); err != nil {
		t.Fatal(err)
	}
	plain, _, err := out.Pull(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	const row = 20 * PreviewW // top bars
	left, right := int(plain[row+4]), int(plain[row+PreviewW-5])
	if left-right < 80 {
		t.Fatalf("reference bars: left Y %d, right Y %d; want white left, blue right", left, right)
	}

	for _, src := range []SourceKind{SourceKind(camera.Source("test-yuy2-1080p60")), SourceKind(camera.Source("test-mjpeg720"))} {
		ch := NewPreviewChannel()
		vs, _, err := StartVideoSourceOpts(src, LayerOpts{Resolution: Res720, FPS: 30}, "", ch, func(int, AccessUnit) {})
		if err != nil {
			t.Fatal(err)
		}
		vs.SetPreview(true)
		got := grabPreview(t, ch)
		vs.Stop()
		// Both edges: a black frame (no preview at all, Y 16) is close
		// to the blue bar too.
		gl, gr := int(got[row+4]), int(got[row+PreviewW-5])
		if abs(gl-right) > 25 || abs(gr-left) > 25 || gr-gl < 80 {
			t.Errorf("%s: preview edges Y %d (left), %d (right); want %d, %d (mirrored bars)", src, gl, gr, right, left)
		}
	}
}

func abs(x int) int { return max(x, -x) }

// Stop leaves no camera source running and no access units coming.
func TestCameraStopLeavesNothing(t *testing.T) {
	fakeCameras(t)
	before := LiveVideoSources()
	var n atomic.Int64
	vs, _, err := StartVideoSourceOpts(SourceKind(camera.Source("test-mjpeg720")), LayerOpts{Resolution: Res720, FPS: 30}, "", NewPreviewChannel(), func(int, AccessUnit) { n.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	vs.SetPreview(true)
	time.Sleep(time.Second)
	if LiveVideoSources() != before+1 || n.Load() == 0 {
		t.Fatalf("running: %d live sources (before %d), %d access units", LiveVideoSources(), before, n.Load())
	}
	vs.Stop()
	vs.Stop() // twice is fine
	if got := LiveVideoSources(); got != before {
		t.Fatalf("%d live sources after Stop, want %d", got, before)
	}
	at := n.Load()
	time.Sleep(500 * time.Millisecond)
	if d := n.Load() - at; d != 0 {
		t.Fatalf("%d access units after Stop", d)
	}
	select {
	case <-vs.Done():
	default:
		t.Fatal("Done not closed after Stop")
	}
}

// test-fail ends after a few buffers; the caller sees it on Err (or from
// the start if it came that quickly), even with the preview valve closed.
func TestCameraFailEnds(t *testing.T) {
	fakeCameras(t)
	before := LiveVideoSources()
	vs, _, err := StartVideoSourceOpts(SourceKind(camera.Source("test-fail")), LayerOpts{Resolution: Res720, FPS: 30}, "", NewPreviewChannel(), func(int, AccessUnit) {})
	if err == nil {
		select {
		case err = <-vs.Err:
		case <-time.After(5 * time.Second):
			vs.Stop()
			t.Fatal("test-fail ran for 5 s without an error or end of stream")
		}
		vs.Stop()
	}
	var be *gst.BusError
	if !errors.Is(err, gst.ErrEOS) && !errors.As(err, &be) {
		t.Fatalf("test-fail: %v, want end of stream or a bus error", err)
	}
	if got := LiveVideoSources(); got != before {
		t.Fatalf("%d live sources after the failure, want %d", got, before)
	}
	t.Logf("test-fail: %v", err)
}

// A camera that isn't connected fails at start with ErrCameraNotFound
// (Classify: Gone), before any pipeline is built or encoder tried.
func TestCameraMissing(t *testing.T) {
	fakeCameras(t)
	_, _, err := StartVideoSourceOpts(SourceKind(camera.Source("0123456789ab")), LayerOpts{Resolution: Res720}, "", "", func(int, AccessUnit) {})
	if !errors.Is(err, ErrCameraNotFound) || camera.Classify(err) != camera.Gone {
		t.Fatalf("missing camera: %v (%v)", err, camera.Classify(err))
	}
	if want := "camera 0123456789ab: camera isn't connected"; err.Error() != want {
		t.Errorf("missing camera: %q, want %q (no encoder fallback)", err, want)
	}
}

const winPath = `\\?\usb#vid_046d&pid_085c&mi_00#7&2b0a1f3&0&0000#{e5323777-f976-4f5b-9b55-b94699c46e44}\global`

// The device path never goes through gst_parse_launch; set as a property,
// its backslashes arrive as they are.
func TestCameraConfigureBackslashes(t *testing.T) {
	Init()
	tried := 0
	for _, tc := range []struct{ backend, factory, prop string }{
		{camera.BackendMF, "mfvideosrc", "device-path"},
		{camera.BackendDShow, "dshowvideosrc", "device"},
		{camera.BackendV4L2, "v4l2src", "device"},
		{camera.BackendPipeWire, "pipewiresrc", "target-object"},
	} {
		if !gst.HasFactory(tc.factory) {
			continue
		}
		tried++
		cam := camera.Camera{ID: "0123456789ab", Name: "Desk cam", Backend: tc.backend, Path: winPath}
		desc, prop, err := cameraDesc(cam, camera.Mode{Media: camera.MediaJPEG, W: 1280, H: 720, FPSNum: 30, FPSDen: 1})
		if err != nil {
			t.Fatal(err)
		}
		if prop != tc.prop || !strings.HasPrefix(desc, tc.factory+" name=camsrc") || strings.Contains(desc, "usb#") {
			t.Fatalf("%s: prop %q, desc %q", tc.backend, prop, desc)
		}
		p, err := launch(desc + " ! fakesink")
		if err != nil {
			t.Fatal(err)
		}
		if err := cameraConfigure(prop, cam.Path)(p); err != nil {
			p.Stop()
			t.Fatalf("%s: %v", tc.backend, err)
		}
		e, err := p.element(camSrcName)
		if err != nil {
			p.Stop()
			t.Fatal(err)
		}
		got := e.GetString(prop)
		p.Stop() // never PLAYING: nothing was opened
		if got != winPath {
			t.Errorf("%s %s = %q, want %q", tc.factory, prop, got, winPath)
		}
	}
	if tried == 0 {
		t.Skip("no camera source element installed")
	}
	// An element without the property must fail, not open the default camera.
	p, err := launch("videotestsrc name=camsrc ! fakesink")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if err := cameraConfigure("device-path", winPath)(p); err == nil {
		t.Error("configure on an element without the property succeeded")
	}
	// The fake cameras have nothing to set.
	if _, prop, _ := cameraDesc(camera.Fakes()[0], camera.Fakes()[0].Modes[0]); prop != "" || cameraConfigure(prop, "x") != nil {
		t.Errorf("fake camera prop %q", prop)
	}
}

func TestCameraDesc(t *testing.T) {
	Init()
	cam := camera.Camera{ID: "0123456789ab", Name: "Cap", Backend: camera.BackendV4L2, Path: "/dev/video9",
		Modes: []camera.Mode{{Media: camera.MediaRaw, Format: "NV12", W: 2, H: 2, MaxW: 8192, MaxH: 8192, FPSNum: 1, FPSDen: 1, MaxFPSNum: 120, MaxFPSDen: 1}}}
	f := camera.Fit(cam, 1080, 60)
	desc, _, err := cameraDesc(cam, f.Mode)
	if err != nil {
		t.Fatal(err)
	}
	if want := "v4l2src name=camsrc ! video/x-raw,format=NV12,width=1920,height=1080,framerate=60/1 ! queue max-size-buffers=2 leaky=downstream"; desc != want {
		t.Errorf("range mode:\n got %s\nwant %s", desc, want)
	}
	desc, _, _ = cameraDesc(cam, camera.Mode{Media: camera.MediaJPEG, W: 1280, H: 720, FPSNum: 30000, FPSDen: 1001})
	if !strings.Contains(desc, "image/jpeg,width=1280,height=720,framerate=30000/1001 ! queue") ||
		!(strings.HasSuffix(desc, "! jpegdec max-errors=-1") || strings.HasSuffix(desc, "! avdec_mjpeg max-errors=-1")) {
		t.Errorf("mjpeg: %s", desc)
	}
	if desc, _, _ := cameraDesc(cam, camera.Mode{}); desc != "v4l2src name=camsrc ! queue max-size-buffers=2 leaky=downstream ! decodebin ! videoconvert ! video/x-raw" {
		t.Errorf("no mode: %s", desc)
	}
	if _, _, err := cameraDesc(camera.Camera{Backend: "avfoundation"}, camera.Mode{}); err == nil {
		t.Error("unknown backend accepted")
	}
	fake := camera.Fakes()[0]
	if desc, _, _ := cameraDesc(fake, fake.Modes[0]); !strings.HasPrefix(desc, "videotestsrc name=camsrc is-live=true pattern=smpte ! video/x-raw,width=1280,height=720,framerate=30/1 ! jpegenc ! image/jpeg") {
		t.Errorf("fake mjpeg: %s", desc)
	}
}

// Bus errors keep their domain and code (Classify) but lose the device path.
func TestCameraScrub(t *testing.T) {
	scrub := pathScrubber(camera.Camera{Name: "Desk cam", Backend: camera.BackendMF, Path: winPath})
	in := &gst.BusError{Src: camSrcName, Domain: gst.DomainResource, Code: gst.ResourceBusy,
		Msg:   "Failed to open " + strings.ToUpper(winPath),
		Debug: `device-path="` + strings.ReplaceAll(winPath, `\`, `\\`) + `" hr 0xc00d3704`}
	err := scrub(in)
	var be *gst.BusError
	if !errors.As(err, &be) || be.Domain != in.Domain || be.Code != in.Code || be.Src != camSrcName {
		t.Fatalf("scrubbed %#v", err)
	}
	if s := strings.ToLower(err.Error()); strings.Contains(s, "usb#") || strings.Contains(s, "vid_046d") || !strings.Contains(err.Error(), "Desk cam") {
		t.Errorf("scrubbed text %q", err.Error())
	}
	if camera.Classify(err) != camera.Busy {
		t.Errorf("classify %v", camera.Classify(err))
	}
	if in.Msg == be.Msg {
		t.Error("scrub changed the original in place or not at all")
	}
	if got := scrub(errors.New("open " + winPath + " failed")); strings.Contains(got.Error(), "usb#") {
		t.Errorf("plain error %q", got)
	}
	if scrub(nil) != nil || scrub(gst.ErrEOS) != gst.ErrEOS {
		t.Error("nil or EOS changed")
	}
}

// ValidSource parses camera sources only; it never looks for the device.
func TestValidSourceCamera(t *testing.T) {
	t.Setenv("BLITE_FAKE_CAMERAS", "")
	camera.Invalidate()
	for src, want := range map[string]bool{
		"camera:test-mjpeg720":       true, // valid without the fakes listed
		"camera:test-fail":           true,
		"camera:3f9a0b1c2d3e":        true, // not connected: fails at start, not here
		"camera:":                    false,
		"camera":                     false,
		"camera:3F9A0B1C2D3E":        false,
		"camera:3f9a0b1c2d3":         false,
		"camera:3f9a0b1c2d3e0":       false,
		"camera:/dev/video0":         false,
		`camera:\\?\usb#vid_046d`:    false,
		"camera:test-x y":            false,
		"camera:test-mjpeg720 ! foo": false,
		"cam:3f9a0b1c2d3e":           false,
	} {
		if got := ValidSource(SourceKind(src)); got != want {
			t.Errorf("ValidSource(%q) = %v, want %v", src, got, want)
		}
	}
}

// A camera that listed no modes is decoded by decodebin, MJPEG or raw.
func TestCameraNoModes(t *testing.T) {
	Init()
	for _, path := range []string{"test-nomodes-raw", "test-nomodes-mjpeg"} {
		cam := camera.Camera{ID: path, Name: "No modes", Backend: camera.BackendTest, Path: path}
		desc, _, err := cameraDesc(cam, camera.Fit(cam, 720, 30).Mode)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(path, "mjpeg") != strings.Contains(desc, "jpegenc") {
			t.Fatalf("%s: %s", path, desc)
		}
		p, err := launch(desc + " ! videoconvert ! videoscale ! video/x-raw,format=I420,width=320,height=180 ! appsink name=out sync=false max-buffers=2 drop=true")
		if err != nil {
			t.Fatal(err)
		}
		out, err := p.element("out")
		if err != nil {
			p.Stop()
			t.Fatal(err)
		}
		if err := p.start(); err != nil {
			p.Stop()
			t.Fatal(err)
		}
		_, _, err = out.Pull(3 * time.Second)
		select {
		case berr := <-p.Err:
			err = errors.Join(err, berr)
		default:
		}
		p.Stop()
		if err != nil {
			t.Errorf("%s: %v (%s)", path, err, desc)
		}
	}
}

// Only a camera's own failures skip the encoder fallback.
func TestCameraSourceErr(t *testing.T) {
	cam := SourceKind(camera.Source("test-fail"))
	busy := &gst.BusError{Src: camSrcName, Domain: gst.DomainResource, Code: gst.ResourceBusy}
	encErr := &gst.BusError{Src: "enc0", Domain: gst.DomainLibrary}
	for _, tc := range []struct {
		kind SourceKind
		err  error
		want bool
	}{
		{cam, gst.ErrEOS, true},
		{cam, busy, true},
		{cam, fmt.Errorf("camera x: %w", ErrCameraNotFound), true},
		{cam, encErr, false},
		{SourceTest, gst.ErrEOS, false},
		{SourceScreen, busy, false},
		{"window:0x1234", gst.ErrEOS, false},
	} {
		if got := cameraSourceErr(tc.kind, tc.err); got != tc.want {
			t.Errorf("cameraSourceErr(%s, %v) = %v, want %v", tc.kind, tc.err, got, tc.want)
		}
	}
}

// FitSource leaves screens alone and fits cameras to what they give.
func TestFitSource(t *testing.T) {
	fakeCameras(t)
	o := LayerOpts{Resolution: Res2160, FPS: 60, MinHeight: 540, SmallerCopy: yes()}
	for _, tc := range []struct {
		kind    SourceKind
		res     Resolution
		fps     int
		hasNote bool
	}{
		{SourceScreen, Res2160, 60, false},
		{"window:0x1234", Res2160, 60, false},
		{SourceKind(camera.Source("test-yuy2-1080p60")), Res1080, 60, true},
		{SourceKind(camera.Source("test-mjpeg720")), Res720, 30, true},
		{SourceKind(camera.Source("0123456789ab")), Res2160, 60, false}, // not connected: starting says so
	} {
		f := FitSource(tc.kind, o)
		if f.Opts.Resolution != tc.res || f.Opts.FPS != tc.fps || (f.Note != "") != tc.hasNote {
			t.Errorf("%s: %+v, want %s at %d fps (note %v)", tc.kind, f, tc.res, tc.fps, tc.hasNote)
		}
		if f.Opts.MinHeight != 540 || f.Opts.SmallerCopy != o.SmallerCopy {
			t.Errorf("%s: other options changed: %+v", tc.kind, f.Opts)
		}
	}
	if f := FitSource(SourceKind(camera.Source("test-yuy2-1080p60")), LayerOpts{Resolution: Res1080, FPS: 30}); f.Opts.Resolution != Res1080 || f.Opts.FPS != 30 || f.Note != "" {
		t.Errorf("a camera that gives what is asked: %+v", f)
	}
	for h, r := range map[int]Resolution{720: Res720, 1080: Res1080, 2160: Res2160, 480: Res720} {
		if got := ResolutionFor(h); got != r {
			t.Errorf("ResolutionFor(%d) = %s, want %s", h, got, r)
		}
	}
}
