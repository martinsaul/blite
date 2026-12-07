package blitecore

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"blite/internal/metrics"
	"blite/internal/rtc"
)

// Per-second readings: the app calls Tick once a second in a call with
// what it measures (decoders, audio, battery, network...); the core adds
// what it knows (bytes, loss, NACK/PLI, RTT, ICE pair, Go memory), records
// a metrics.ViewRecord (metrics-view-*.bin, for Send logs) and returns
// what the UI shows. Every statsEvery a summary goes to the log too.
const statsEvery = 10 * time.Second

var rec struct {
	mu sync.Mutex
	r  *metrics.RecorderOf[metrics.ViewRecord]
}

func recorder() *metrics.RecorderOf[metrics.ViewRecord] {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.r == nil {
		if d := LogDir(); d != "" {
			rec.r = metrics.NewRecorderOf[metrics.ViewRecord](d, "view")
		}
	}
	return rec.r
}

func metricsFlush() {
	rec.mu.Lock()
	r := rec.r
	rec.mu.Unlock()
	r.Flush()
}

// telemetry is a client's state between ticks.
type telemetry struct {
	mu           sync.Mutex
	inCall       bool
	e2ee         bool
	reconnecting bool
	layers       map[string]int
	prevAt       time.Time
	prevRx       map[string]rtc.RxStats
	prevPeer     map[string]rtc.PeerRx
	prevBytes    map[string]uint64
	slots        string // origins by slot, as last logged
	logAt        time.Time
	sum          statSum
}

// statSum adds up the seconds between log lines.
type statSum struct {
	n                            int
	rx, dec, ren, dropped, late  int
	freezeMax, lost, plis, nacks int
	underruns, audioLost         int
}

func (t *telemetry) init() {
	t.layers = map[string]int{}
}

func (t *telemetry) joined(e2ee bool) {
	t.mu.Lock()
	t.inCall, t.e2ee, t.reconnecting = true, e2ee, false
	t.prevRx, t.prevPeer, t.prevBytes, t.prevAt = nil, nil, nil, time.Time{}
	clear(t.layers)
	t.slots = ""
	t.mu.Unlock()
}

// encrypted: the owner turned E2EE on mid-session.
func (t *telemetry) encrypted() {
	t.mu.Lock()
	t.e2ee = true
	t.mu.Unlock()
}

func (t *telemetry) left() {
	t.mu.Lock()
	t.inCall = false
	t.mu.Unlock()
	metricsFlush()
}

func (t *telemetry) setReconnecting(on bool) {
	t.mu.Lock()
	t.reconnecting = on
	t.mu.Unlock()
}

func (t *telemetry) setLayer(origin string, layer int) {
	t.mu.Lock()
	t.layers[origin] = layer
	t.mu.Unlock()
}

// tickIn is what the app measured in the last second.
type tickIn struct {
	App        int    `json:"app"` // metrics.App*
	Net        int    `json:"net"` // metrics.Net*
	NetDesc    string `json:"netDesc"`
	SignalDbm  int    `json:"signalDbm"`
	SignalBars int    `json:"signalBars"` // -1 unknown
	DownKbps   int    `json:"downKbps"`
	Battery    int    `json:"battery"`
	BattTemp   int    `json:"battTemp"` // 0.1 °C
	Charging   bool   `json:"charging"`
	PowerSave  bool   `json:"powerSave"`
	Metered    bool   `json:"metered"`
	Thermal    int    `json:"thermal"`
	CPU        int    `json:"cpu"`
	JavaMB     int    `json:"javaMB"`
	NativeMB   int    `json:"nativeMB"`
	RSSMB      int    `json:"rssMB"`
	Played     int    `json:"audioPlayed"`
	Underruns  int    `json:"underruns"`
	AudioDrop  int    `json:"audioDrop"`
	Streams    []struct {
		Origin   string `json:"origin"`
		DecFps   int    `json:"decFps"`
		RenFps   int    `json:"renFps"`
		Queue    int    `json:"queue"`
		Dropped  int    `json:"dropped"`
		Late     int    `json:"late"`
		FreezeMs int    `json:"freezeMs"`
		Height   int    `json:"height"`
		DecodeMs int    `json:"decodeMs"`
	} `json:"streams"`
}

type peerOut struct {
	RTTMs  int     `json:"rttMs"`
	Pair   string  `json:"pair"`
	RxKbps int     `json:"rxKbps"`
	Loss   float64 `json:"lossPct"`  // of their video to us, after NACKs
	Jitter int     `json:"jitterMs"` // video
}

type streamOut struct {
	RxFps  int `json:"rxFps"`
	Kbps   int `json:"kbps"`
	Lost   int `json:"lost"`
	PLIs   int `json:"plis"`
	Held   int `json:"held"`
	Height int `json:"height"` // what the provider sends
	Top    int `json:"top"`
	Layer  int `json:"layer"`
}

type tickOut struct {
	Peers      map[string]peerOut   `json:"peers"`
	Streams    map[string]streamOut `json:"streams"`
	RxKbps     int                  `json:"rxKbps"`
	GoMB       int                  `json:"goMB"`
	Goroutines int                  `json:"goroutines"`
}

// Tick records one second: in is the app's readings as JSON (tickIn), the
// result what the UI shows (tickOut). Call it once a second while in a
// room, off the UI thread (it reads the connections' stats).
func (c *Client) Tick(in string) (out string) {
	defer recoverErr("Tick", nil)
	var ti tickIn
	if err := json.Unmarshal([]byte(in), &ti); err != nil {
		logger().Warn("tick", "err", err)
	}
	mesh := c.curMesh()
	now := time.Now()
	var rx map[string]rtc.RxStats
	var prx map[string]rtc.PeerRx
	var ps map[string]rtc.PeerStats
	if mesh != nil {
		rx, prx, ps = mesh.RxStats(), mesh.PeerRx(), mesh.Stats()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	t := &c.tel
	t.mu.Lock()
	defer t.mu.Unlock()
	secs := 1.0
	if !t.prevAt.IsZero() {
		secs = max(0.2, now.Sub(t.prevAt).Seconds())
	}
	res := tickOut{Peers: map[string]peerOut{}, Streams: map[string]streamOut{}, GoMB: int(ms.HeapInuse >> 20), Goroutines: runtime.NumGoroutine()}
	bytes := map[string]uint64{}
	for id, p := range ps {
		bytes[id] = p.RxBytes
		po := peerOut{RTTMs: int(p.RTT * 1000), Pair: p.Pair}
		if prev, ok := t.prevBytes[id]; ok && p.RxBytes >= prev {
			po.RxKbps = int(float64(p.RxBytes-prev) * 8 / 1000 / secs)
		}
		if q, ok := prx[id]; ok {
			po.Jitter = int(q.VideoJitterMs)
			if q.VideoPackets > 0 {
				po.Loss = 0
			}
		}
		res.RxKbps += po.RxKbps
		res.Peers[id] = po
	}
	for origin, s := range rx {
		p := t.prevRx[origin]
		so := streamOut{RxFps: int(float64(s.AUs-p.AUs) / secs), Kbps: int(float64(s.Bytes-p.Bytes) * 8 / 1000 / secs),
			Lost: int(s.VideoLost - p.VideoLost), PLIs: int(s.PLIs - p.PLIs), Held: int(s.Held - p.Held),
			Height: s.Height, Top: s.Top, Layer: t.layers[origin]}
		if pkts := s.VideoPackets - p.VideoPackets; pkts > 0 {
			if po, ok := res.Peers[origin]; ok {
				po.Loss = 100 * float64(so.Lost) / float64(pkts+int64(so.Lost))
				res.Peers[origin] = po
			}
		}
		res.Streams[origin] = so
	}

	// The record.
	r := metrics.ViewRecord{TimeMs: now.UnixMilli(), App: u8(ti.App), Net: u8(ti.Net), SignalDbm: int8(max(-128, min(127, ti.SignalDbm))),
		DownKbps: uint32(max(0, ti.DownKbps)), Battery: u8(ti.Battery), BattTemp: int16(ti.BattTemp), Thermal: u8(ti.Thermal),
		CPU: metrics.Clamp16(ti.CPU), JavaMB: metrics.Clamp16(ti.JavaMB), NativeMB: metrics.Clamp16(ti.NativeMB),
		GoMB: metrics.Clamp16(res.GoMB), RSSMB: metrics.Clamp16(ti.RSSMB), Goroutines: metrics.Clamp16(res.Goroutines),
		Peers: u8(len(ps)), Streams: u8(len(ti.Streams)), DownKbpsAll: uint32(res.RxKbps),
		AudioPlayed: metrics.Clamp16(ti.Played), Underruns: metrics.Clamp16(ti.Underruns), AudioDrop: metrics.Clamp16(ti.AudioDrop)}
	r.SignalBars = metrics.Unknown8
	if ti.SignalBars >= 0 {
		r.SignalBars = u8(ti.SignalBars)
	}
	for _, f := range []struct {
		on  bool
		bit uint8
	}{{t.inCall, metrics.ViewInCall}, {t.reconnecting, metrics.ViewReconnecting}, {t.e2ee, metrics.ViewE2EE},
		{ti.Charging, metrics.ViewCharging}, {ti.PowerSave, metrics.ViewPowerSave}, {ti.Metered, metrics.ViewMetered}} {
		if f.on {
			r.Flags |= f.bit
		}
	}
	var af, al, afill int64
	for origin, s := range rx {
		p := t.prevRx[origin]
		af += s.AudioFrames - p.AudioFrames
		al += s.AudioLost - p.AudioLost
		afill += s.AudioFilled - p.AudioFilled
	}
	r.AudioFrames, r.AudioLost, r.AudioFilled = metrics.Clamp16(int(af)), metrics.Clamp16(int(al)), metrics.Clamp16(int(afill))
	var slots []string
	for i, st := range ti.Streams {
		if i >= metrics.ViewStreams {
			break
		}
		slots = append(slots, st.Origin)
		so := res.Streams[st.Origin]
		r.RxFps[i], r.DecFps[i], r.RenFps[i] = u8(so.RxFps), u8(st.DecFps), u8(st.RenFps)
		r.Queue[i], r.Dropped[i], r.Late[i] = u8(st.Queue), u8(st.Dropped), u8(st.Late)
		r.FreezeMs[i], r.Kbps[i], r.Height[i] = metrics.Clamp16(st.FreezeMs), metrics.Clamp16(so.Kbps), metrics.Clamp16(st.Height)
		r.Layer[i], r.Lost[i], r.Held[i], r.PLIs[i] = u8(so.Layer), metrics.Clamp16(so.Lost), u8(so.Held), u8(so.PLIs)
		r.DecoderMs[i] = metrics.Clamp16(st.DecodeMs)
		via := rx[st.Origin].Via
		if via == "" {
			via = st.Origin
		}
		if q, ok := prx[via]; ok {
			r.NACKs[i] = metrics.Clamp16(int(q.NACKs - t.prevPeer[via].NACKs))
			r.JitterMs[i] = metrics.Clamp16(int(q.VideoJitterMs))
		}
		if i == 0 {
			if p, ok := ps[via]; ok {
				r.RTTMs, r.Pair = metrics.Clamp16(int(p.RTT*1000)), pairCode(p.Pair)
			}
		}
	}
	if s := strings.Join(slots, ","); s != t.slots {
		t.slots = s
		logger().Info("metrics slots", "origins", s)
	}
	if t.inCall {
		recorder().Add(r)
	}

	// The log line, every statsEvery.
	sum := &t.sum
	sum.n++
	for i := range len(slots) {
		sum.rx += int(r.RxFps[i])
		sum.dec += int(r.DecFps[i])
		sum.ren += int(r.RenFps[i])
		sum.dropped += int(r.Dropped[i])
		sum.late += int(r.Late[i])
		sum.freezeMax = max(sum.freezeMax, int(r.FreezeMs[i]))
		sum.lost += int(r.Lost[i])
		sum.plis += int(r.PLIs[i])
		sum.nacks += int(r.NACKs[i])
	}
	sum.underruns += ti.Underruns
	sum.audioLost += int(al)
	if t.inCall && now.Sub(t.logAt) >= statsEvery {
		n := max(1, sum.n)
		focus := ""
		if len(ti.Streams) > 0 {
			st := ti.Streams[0]
			so := res.Streams[st.Origin]
			focus = fmt.Sprintf("%dp of %dp layer %d, %d kbps", st.Height, so.Top, so.Layer, so.Kbps)
		}
		logger().Info("view stats", "secs", sum.n, "streams", len(slots), "focus", focus,
			"rxFps", sum.rx/n, "decFps", sum.dec/n, "renFps", sum.ren/n, "dropped", sum.dropped, "late", sum.late,
			"freezeMaxMs", sum.freezeMax, "lost", sum.lost, "plis", sum.plis, "nacks", sum.nacks,
			"rxKbps", res.RxKbps, "rttMs", r.RTTMs, "pair", pairName(r.Pair), "net", ti.NetDesc, "signalDbm", ti.SignalDbm,
			"underruns", sum.underruns, "audioLost", sum.audioLost, "app", ti.App, "battery", ti.Battery,
			"battTempC", float64(ti.BattTemp)/10, "thermal", ti.Thermal, "cpu", ti.CPU,
			"javaMB", ti.JavaMB, "nativeMB", ti.NativeMB, "goMB", res.GoMB, "rssMB", ti.RSSMB, "goroutines", res.Goroutines)
		t.logAt, t.sum = now, statSum{}
	}

	t.prevAt, t.prevRx, t.prevPeer, t.prevBytes = now, rx, prx, bytes
	b, _ := json.Marshal(res)
	return string(b)
}

func u8(n int) uint8 {
	if n < 0 {
		return 0
	}
	return uint8(min(n, 254))
}

var candTypes = map[string]uint8{"host": metrics.CandHost, "srflx": metrics.CandSrflx, "prflx": metrics.CandPrflx, "relay": metrics.CandRelay}

// pairCode packs "local/remote" candidate types as local*16+remote.
func pairCode(p string) uint8 {
	l, r, _ := strings.Cut(p, "/")
	return candTypes[l]*16 + candTypes[r]
}

func pairName(c uint8) string {
	names := []string{"?", "host", "srflx", "prflx", "relay"}
	l, r := int(c/16), int(c%16)
	if c == 0 || l >= len(names) || r >= len(names) {
		return ""
	}
	return names[l] + "/" + names[r]
}

// SetSystemInfo keeps the app's description of the device (model, SoC,
// Android, screen, codecs, audio...) as system.txt for reports, saves it
// next to the logs and logs it once.
func (c *Client) SetSystemInfo(text string) {
	defer recoverErr("SetSystemInfo", nil)
	full := text + "\n" + c.coreInfo()
	c.mu.Lock()
	c.system = full
	c.mu.Unlock()
	if d := LogDir(); d != "" {
		os.WriteFile(filepath.Join(d, "system.txt"), []byte(full), 0o600)
	}
	logger().Info("system", "info", full)
}

func (c *Client) coreInfo() string {
	m := c.meta()
	var b strings.Builder
	fmt.Fprintf(&b, "Core: %s\n", coreLabel())
	fmt.Fprintf(&b, "Client: %s, platform %s, build %d\n", m.AppVersion, m.Platform, m.Build)
	fmt.Fprintf(&b, "Identity tag: %s\n", c.Tag())
	fmt.Fprintf(&b, "CPUs (Go): %d\n", runtime.NumCPU())
	return b.String()
}

// systemText is system.txt plus the current call, for a report.
func (c *Client) systemText() string {
	c.mu.Lock()
	s, room, server, mesh := c.system, c.room, c.server, c.mesh
	c.mu.Unlock()
	if s == "" {
		s = c.coreInfo()
	}
	var b strings.Builder
	b.WriteString(s)
	fmt.Fprintf(&b, "\nReport at: %s\n", time.Now().Format(time.RFC3339))
	if mesh != nil {
		fmt.Fprintf(&b, "In room %s on %s, e2ee %v, safety code %s\n", room, ServerHost(server), mesh.Encrypted(), mesh.SafetyCode())
		st := mesh.Stats()
		ids := make([]string, 0, len(st))
		for id := range st {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		vers := mesh.Versions()
		for _, id := range ids {
			p := st[id]
			fmt.Fprintf(&b, "  peer %s (%s): pair %s, rtt %.0f ms, rx %d bytes, client %s\n", id, mesh.Name(id), p.Pair, p.RTT*1000, p.RxBytes, vers[id])
		}
	}
	return b.String()
}
