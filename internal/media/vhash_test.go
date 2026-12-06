package media

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"blite/internal/vhash"
	"blite/internal/vhash/vhashtest"
)

// A screen through real x264 at a low bitrate, decoded and scaled down as a
// transcoding relay would, keeps its fingerprint within vhash.Match; other
// screens' fingerprints mostly don't match it.
func TestFingerprintSurvivesX264(t *testing.T) {
	if _, err := PickEncoder("x264enc"); err != nil {
		t.Skip(err)
	}
	const w, h, n = 640, 360, 12
	p, err := launch(fmt.Sprintf("appsrc name=feed is-live=true format=time do-timestamp=true "+
		"caps=video/x-raw,format=I420,width=%d,height=%d,framerate=10/1 ! "+
		"x264enc bitrate=150 key-int-max=5 bframes=0 tune=zerolatency speed-preset=ultrafast ! "+
		"avdec_h264 ! videoscale ! video/x-raw,width=320,height=180 ! videoconvert ! video/x-raw,format=I420 ! "+
		"appsink name=got sync=false max-buffers=100 drop=false", w, h))
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	feed, err := p.element("feed")
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.element("got")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.start(); err != nil {
		t.Fatal(err)
	}
	var orig [n]uint64
	worst, close := 0, 0
	for i := range n {
		img := vhashtest.Screen(w, h, uint64(i))
		orig[i] = vhash.Image(img)
		f := vhashtest.I420(img)
		// a few frames of each screen, as a still screen sends; look at
		// the last
		var data []byte
		for range 5 {
			feed.PushDur(f, 100*time.Millisecond)
			if data, _, err = got.Pull(5 * time.Second); err != nil {
				t.Fatal(err)
			}
		}
		d := vhash.Distance(orig[i], vhash.Luma(data, 320, 180, 320))
		worst = max(worst, d)
		for j := range i {
			if vhash.Distance(orig[j], vhash.Luma(data, 320, 180, 320)) <= vhash.Match {
				close++
			}
		}
	}
	t.Logf("x264: same screen at most %d bits apart; %d close pairs of different screens", worst, close)
	if worst > vhash.Match {
		t.Errorf("re-encoded screen %d bits apart, Match is %d", worst, vhash.Match)
	}
	if close > 2 {
		t.Errorf("%d different screens matched", close)
	}
}

// A share fingerprints what it sends and a player what it decodes, and the
// two match.
func TestPrintsSourceAndPlayer(t *testing.T) {
	Init()
	pl, err := StartPlayer(ViewCount)
	if err != nil {
		t.Fatal(err)
	}
	defer pl.Stop()
	var mu sync.Mutex
	var sent []uint64
	matched, seen := 0, 0
	pl.SetOnPrint(func(h uint64) {
		mu.Lock()
		defer mu.Unlock()
		if len(sent) == 0 {
			return // decoded before the source's hook was set
		}
		seen++
		for _, s := range sent[max(0, len(sent)-12):] {
			if vhash.Distance(s, h) <= vhash.Match {
				matched++
				return
			}
		}
	})
	src, _, err := StartVideoSource(SourceTest, "", "", nil, "", "", func(layer int, au AccessUnit) {
		if layer == High {
			pl.Push(au.Data)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Stop()
	src.SetOnPrint(func(h uint64) {
		mu.Lock()
		sent = append(sent, h)
		mu.Unlock()
	})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := seen >= 4
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("source prints %d, player prints %d, matched %d", len(sent), seen, matched)
	if len(sent) < 8 || seen < 4 {
		t.Fatalf("too few prints: source %d, player %d", len(sent), seen)
	}
	if matched*4 < seen*3 {
		t.Fatalf("only %d of %d decoded frames matched the source's prints", matched, seen)
	}
}
