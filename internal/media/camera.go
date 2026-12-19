package media

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"blite/internal/camera"
	"blite/internal/gst"
)

// ErrCameraNotFound is what starting a "camera:<id>" source returns (wrapped)
// when the camera isn't connected any more; camera.Classify gives Gone.
var ErrCameraNotFound = camera.ErrNotFound

// camSrcName names the camera's source element: the configure func sets
// the device on it, and an error it posts is the camera's, not the encoder's.
const camSrcName = "camsrc"

// srcSetup is what a source needs beyond its launch string. The zero value
// (screens, windows, the test pattern) needs nothing.
type srcSetup struct {
	// configure runs after launch, before PLAYING: it sets what can't go
	// in a gst-launch string (Windows device paths have backslashes).
	configure func(*Pipeline) error
	// scrub rewrites errors so they never carry a device path.
	scrub func(error) error
	// mirror flips the self-preview like a mirror; viewers get the real image.
	mirror bool
}

// cameraElements opens camera id (looked up now, never in ValidSource) in
// the mode camera.Fit picks for the HIGH layer hi, decoded to raw video for
// the convert/scale/rate chain.
func cameraElements(id string, hi Layer) (string, srcSetup, error) {
	cam, err := camera.Lookup(id)
	if err != nil {
		if errors.Is(err, camera.ErrNotFound) {
			return "", srcSetup{}, fmt.Errorf("camera %s: %w", id, ErrCameraNotFound)
		}
		return "", srcSetup{}, fmt.Errorf("camera %s: %w", id, err)
	}
	fit := camera.Fit(cam, hi.Height, hi.FPS)
	desc, prop, err := cameraDesc(cam, fit.Mode)
	if err != nil {
		return "", srcSetup{}, err
	}
	Log.Info("camera mode", "source", camera.Source(cam.ID), "backend", cam.Backend, "mode", fit.Mode.String(), "share", fmt.Sprintf("%dp%d", fit.Height, fit.FPS))
	return desc, srcSetup{configure: cameraConfigure(prop, cam.Path), scrub: pathScrubber(cam), mirror: true}, nil
}

// Fit is what a source can give of the layer options asked for.
type Fit struct {
	Opts LayerOpts // the options to encode with: those asked for, or less
	Note string    // why it is less than asked ("" when it isn't)
}

// FitSource fits o to source kind: screens and windows take o as it is; a
// camera shares at most its mode's height (720p, 1080p or 4K) and whole
// frame rate (camera.Fit). A camera that isn't connected gets o too:
// starting it reports that.
func FitSource(kind SourceKind, o LayerOpts) Fit {
	id, ok := camera.ParseSource(string(kind))
	if !ok {
		return Fit{Opts: o}
	}
	cam, err := camera.Lookup(id)
	if err != nil {
		return Fit{Opts: o}
	}
	fps := o.FPS
	if fps <= 0 {
		fps = 30
	}
	f := camera.Fit(cam, TopHeight(o.Resolution), fps)
	o.Resolution, o.FPS = ResolutionFor(f.Height), f.FPS
	return Fit{Opts: o, Note: f.Note}
}

// cameraSource is the source element for a backend and the property that
// takes the camera's Path ("" when there is none to set).
func cameraSource(cam camera.Camera, m camera.Mode) (src, prop string, err error) {
	switch cam.Backend {
	case camera.BackendMF:
		return "mfvideosrc name=" + camSrcName, "device-path", nil
	case camera.BackendDShow:
		return "dshowvideosrc name=" + camSrcName, "device", nil
	case camera.BackendV4L2:
		return "v4l2src name=" + camSrcName, "device", nil
	case camera.BackendPipeWire:
		return "pipewiresrc name=" + camSrcName, "target-object", nil
	case camera.BackendTest:
		src = "videotestsrc name=" + camSrcName + " is-live=true pattern=smpte"
		if cam.Path == "test-fail" {
			// A camera unplugged mid-share: a few buffers, then end of stream
			// (after the startup check, like a real one).
			src += " num-buffers=20"
		}
		switch {
		case m.JPEG():
			src += " ! " + rawCaps("", m) + " ! jpegenc"
		case m == (camera.Mode{}) && strings.Contains(cam.Path, "mjpeg"):
			src += " ! jpegenc" // a modeless MJPEG camera (tests)
		}
		return src, "", nil
	}
	return "", "", fmt.Errorf("camera backend %q isn't supported", cam.Backend)
}

// cameraDesc is the launch string up to raw video: source ! mode caps !
// queue [! MJPEG decoder]. prop is the device property to set afterwards.
func cameraDesc(cam camera.Camera, m camera.Mode) (desc, prop string, err error) {
	src, prop, err := cameraSource(cam, m)
	if err != nil {
		return "", "", err
	}
	const queue = " ! queue max-size-buffers=2 leaky=downstream"
	if m == (camera.Mode{}) {
		// The camera listed no modes: take what it offers, MJPEG or raw,
		// and decode it to raw video in system memory.
		return src + queue + " ! decodebin ! videoconvert ! video/x-raw", prop, nil
	}
	desc = src + " ! " + modeCaps(m) + queue
	if m.JPEG() {
		desc += " ! " + mjpegDecoder()
	}
	return desc, prop, nil
}

// modeCaps is the caps filter for a camera mode. Ranges are clamped by
// camera.Fit already; a range left over is clamped to its low end here.
func modeCaps(m camera.Mode) string {
	if m.JPEG() {
		return sizeRate(camera.MediaJPEG, m)
	}
	return rawCaps(m.Format, m)
}

func rawCaps(format string, m camera.Mode) string {
	media := camera.MediaRaw
	if format != "" {
		media += ",format=" + format
	}
	return sizeRate(media, m)
}

func sizeRate(media string, m camera.Mode) string {
	s := fmt.Sprintf("%s,width=%d,height=%d", media, m.W, m.H)
	if m.FPSDen > 0 {
		s += fmt.Sprintf(",framerate=%d/%d", m.FPSNum, m.FPSDen)
	}
	return s
}

// mjpegDecoder: jpegdec (libjpeg-turbo) if installed, else libav's.
// max-errors=-1 keeps one corrupt frame from a cheap capture card from
// ending the share.
func mjpegDecoder() string {
	if gst.HasFactory("jpegdec") {
		return "jpegdec max-errors=-1"
	}
	return "avdec_mjpeg max-errors=-1"
}

// cameraConfigure sets the device property on the camera source after
// launch, and reads it back: a property that didn't take would open the
// default camera instead of the chosen one.
func cameraConfigure(prop, path string) func(*Pipeline) error {
	if prop == "" {
		return nil
	}
	return func(p *Pipeline) error {
		e, err := p.element(camSrcName)
		if err != nil {
			return err
		}
		if !e.HasStringProperty(prop) {
			return fmt.Errorf("camera source has no writable string property %s", prop)
		}
		e.SetString(prop, path)
		if e.GetString(prop) != path {
			return fmt.Errorf("camera source didn't take %s", prop)
		}
		return nil
	}
}

// pathScrubber replaces the camera's device path (and, for v4l2, the node
// it links to) in error text with the camera's name.
func pathScrubber(cam camera.Camera) func(error) error {
	var forms []string
	add := func(s string) {
		if s != "" && len(s) > 3 {
			forms = append(forms, regexp.QuoteMeta(s))
			if strings.Contains(s, `\`) { // as printed escaped
				forms = append(forms, regexp.QuoteMeta(strings.ReplaceAll(s, `\`, `\\`)))
			}
		}
	}
	add(cam.Path)
	if cam.Backend == camera.BackendV4L2 {
		if real, err := filepath.EvalSymlinks(cam.Path); err == nil && real != cam.Path {
			add(real)
		}
	}
	if len(forms) == 0 {
		return nil
	}
	// Longest first, so the escaped form goes before its plain prefix.
	slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
	re := regexp.MustCompile("(?i)" + strings.Join(forms, "|"))
	name := cam.Name
	if name == "" {
		name = "camera"
	}
	clean := func(s string) string { return re.ReplaceAllLiteralString(s, name) }
	return func(err error) error {
		var be *gst.BusError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &be):
			c := *be
			c.Src, c.Msg, c.Debug = clean(c.Src), clean(c.Msg), clean(c.Debug)
			return &c
		case re.MatchString(err.Error()):
			return errors.New(clean(err.Error()))
		}
		return err
	}
}

// cameraEncodeWait is how long a camera share's start waits for its first
// encoded frame, so an encoder failing at that frame falls back to the next.
// mfvideosrc can take seconds to deliver its first.
const cameraEncodeWait = 10 * time.Second

// cameraSourceErr reports an error from camera source kind itself (the
// camera missing, busy, denied or unplugged; its stream ended): another
// encoder wouldn't help. Other sources always get the encoder fallback.
func cameraSourceErr(kind SourceKind, err error) bool {
	if !strings.HasPrefix(string(kind), camera.SourcePrefix) {
		return false
	}
	var be *gst.BusError
	return errors.Is(err, ErrCameraNotFound) || errors.Is(err, gst.ErrEOS) || (errors.As(err, &be) && be.Src == camSrcName)
}
