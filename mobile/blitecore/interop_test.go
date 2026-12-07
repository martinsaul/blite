package blitecore

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestInteropViewer is the Android core's conformance test against the
// desktop: it builds blite-signal and blite, runs a headless desktop sharer
// (test pattern and test tone, E2EE on) in a room on a local server, joins
// it with this facade as the app does and checks that decrypted, decodable
// H.264 and Opus arrive, that the safety codes agree and that a view cap
// gets a capped rendition. It needs the desktop's build dependencies
// (GStreamer); -short skips it.
//
// Against a live room instead: BLITE_INTEROP_SERVER=wss://... and
// BLITE_INTEROP_ROOM=CODE [BLITE_INTEROP_PASSWORD=pw].
func TestInteropViewer(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	server, room, pw := os.Getenv("BLITE_INTEROP_SERVER"), os.Getenv("BLITE_INTEROP_ROOM"), os.Getenv("BLITE_INTEROP_PASSWORD")
	local := server == ""
	var sharer *sharerProc
	if local {
		server, sharer = startDesktop(t, "1080p")
		room, pw = sharer.room, sharer.password
	}
	l := &viewer{}
	c, err := NewClient(t.TempDir(), "0.1.0 vc0", "go test", l)
	if err != nil {
		t.Fatal(err)
	}
	if Build() == 0 {
		build = "9999" // unstamped: speak the newest protocol
	}
	c.SetViewMaxHeight(720)
	if err := c.Join(server, room, pw, "gotest", true); err != nil {
		t.Fatal(err)
	}
	defer c.Leave()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && (l.count() < 90 || (local && l.sendingHeight() != 720)) {
		time.Sleep(100 * time.Millisecond)
	}
	stats := c.Tick(`{"streams":[]}`)
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.e2ee {
		t.Errorf("room is not end-to-end encrypted (events: %v)", l.events)
	}
	if len(l.aus) < 90 {
		t.Fatalf("got %d access units in 30 s (events: %v)", len(l.aus), l.events)
	}
	first := l.aus[0]
	if !first.key {
		t.Errorf("first AU delivered is not a keyframe: NAL types %v", nalTypes(first.b))
	}
	has := map[int]bool{}
	for _, n := range nalTypes(first.b) {
		has[n] = true
	}
	if !has[7] || !has[8] || !has[5] {
		t.Errorf("first keyframe lacks SPS/PPS/IDR: NAL types %v", nalTypes(first.b))
	}
	if l.audio < 50 {
		t.Errorf("got %d Opus frames", l.audio)
	}
	if local {
		if !safetyRe.MatchString(l.safety) {
			t.Errorf("safety code %q", l.safety)
		}
		if l.sendHeight != 720 {
			t.Errorf("with a 720 view cap the sharer sends %dp (top %d)", l.sendHeight, l.sendTop)
		}
	}
	var out tickOut
	if err := json.Unmarshal([]byte(stats), &out); err != nil || len(out.Streams) == 0 {
		t.Errorf("tick: %v %s", err, stats)
	}
	t.Logf("%d AUs, %d Opus frames, first AU NAL types %v, %d bytes; sending %dp of %dp; tick %s",
		len(l.aus), l.audio, nalTypes(first.b), len(first.b), l.sendHeight, l.sendTop, stats)
	if p := os.Getenv("BLITE_INTEROP_DUMP"); p != "" {
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range l.aus {
			f.Write(a.b)
		}
		f.Close()
	}
}

type sharerProc struct {
	room, password string
	mu             sync.Mutex
	out            []string
}

var safetyRe = regexp.MustCompile(`^\d{4}( \d{4}){4}$`)

// startDesktop builds and starts blite-signal on a free port and a
// headless blite sharing the test pattern at res with test audio, E2EE on.
func startDesktop(t *testing.T, res string) (string, *sharerProc) {
	t.Helper()
	root, _ := filepath.Abs("../..")
	bin := t.TempDir()
	for _, cmd := range []string{"blite-signal", "blite"} {
		// A stamped build: unstamped (0) desktops don't create E2EE rooms.
		b := exec.Command("go", "build", "-ldflags", "-X main.version=0.1.0 -X main.build=9999", "-o", filepath.Join(bin, cmd), "./cmd/"+cmd)
		b.Dir = root
		if out, err := b.CombinedOutput(); err != nil {
			t.Skipf("can't build the desktop's %s here: %v\n%s", cmd, err, out)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	sig := exec.Command(filepath.Join(bin, "blite-signal"))
	sig.Env = append(os.Environ(), "BLITE_ADDR="+addr, "BLITE_REPORT_DIR="+t.TempDir())
	if err := sig.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sig.Process.Kill(); sig.Wait() })
	for i := 0; ; i++ {
		if res, err := http.Get("http://" + addr + "/healthz"); err == nil {
			res.Body.Close()
			break
		}
		if i > 100 {
			t.Fatal("blite-signal didn't start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	server := "ws://" + addr + "/ws"
	ctx, cancel := context.WithCancel(context.Background())
	sh := exec.CommandContext(ctx, filepath.Join(bin, "blite"), "-headless", "-create", "-e2ee", "-source", "test", "-audio", "test",
		"-resolution", res, "-view", "count", "-udp-port", "0", "-server", server, "-name", "desktop")
	sh.Env = append(os.Environ(), "BLITE_LOG_STDERR=1")
	stdout, _ := sh.StdoutPipe()
	stderr, _ := sh.StderrPipe()
	if err := sh.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); sh.Wait() })
	p := &sharerProc{}
	go func() {
		s := bufio.NewScanner(stderr)
		s.Buffer(make([]byte, 1<<20), 1<<20)
		for s.Scan() {
			p.mu.Lock()
			p.out = append(p.out, s.Text())
			p.mu.Unlock()
		}
	}()
	lines := make(chan string)
	go func() {
		s := bufio.NewScanner(stdout)
		for s.Scan() {
			lines <- s.Text()
		}
		close(lines)
	}()
	linkRe := regexp.MustCompile(`^room (\S+)\s+link \S+/j/([^\s?#]+)(?:\?\S*)?#(\S+)$`) // ?e2ee=1 in encrypted rooms
	timeout := time.After(30 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				p.mu.Lock()
				defer p.mu.Unlock()
				t.Fatalf("the sharer ended:\n%s", strings.Join(p.out, "\n"))
			}
			if m := linkRe.FindStringSubmatch(l); m != nil {
				p.room, p.password = m[2], m[3]
				go func() {
					for range lines {
					}
				}()
				return server, p
			}
		case <-timeout:
			t.Fatal("the sharer printed no link in 30 s")
		}
	}
}

type au struct {
	b   []byte
	key bool
}

type viewer struct {
	mu                  sync.Mutex
	events              []string
	e2ee                bool
	safety              string
	aus                 []au
	audio               int
	sendHeight, sendTop int
}

func (r *viewer) OnEvent(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, s)
	var ev struct {
		Type, State, SafetyCode, Code string
		E2EE                          bool
		Height, Top                   int
	}
	if json.Unmarshal([]byte(s), &ev) != nil {
		return
	}
	switch {
	case ev.Type == "state" && ev.State == "joined":
		r.e2ee, r.safety = ev.E2EE, ev.SafetyCode
	case ev.Type == "safety":
		r.safety = ev.Code
	case ev.Type == "sending":
		r.sendHeight, r.sendTop = ev.Height, ev.Top
	}
}

func (r *viewer) OnVideo(origin string, b []byte, key bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.aus = append(r.aus, au{append([]byte(nil), b...), key})
}

func (r *viewer) OnAudio(string, []byte) {
	r.mu.Lock()
	r.audio++
	r.mu.Unlock()
}

func (r *viewer) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.aus)
}

func (r *viewer) sendingHeight() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sendHeight
}

// nalTypes lists the NAL unit types of an Annex-B access unit, in order.
func nalTypes(au []byte) []int {
	var t []int
	for i := 0; i+3 <= len(au); i++ {
		if au[i] == 0 && au[i+1] == 0 && au[i+2] == 1 {
			if i+3 < len(au) {
				t = append(t, int(au[i+3]&0x1f))
			}
			i += 2
		}
	}
	return t
}
