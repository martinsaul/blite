package rtc

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
)

// rxCounters count what arrived of one origin's media and what of it
// reached the app, for a viewer's telemetry (cumulative).
type rxCounters struct {
	videoPackets  atomic.Int64
	videoLost     atomic.Int64 // packets the sample builder gave up on
	aus           atomic.Int64 // access units handed to OnVideo
	keyframes     atomic.Int64
	bytes         atomic.Int64 // of those AUs
	held          atomic.Int64 // AUs the key gate kept from the decoder
	undecryptable atomic.Int64
	plis          atomic.Int64 // keyframe requests we sent
	audioFrames   atomic.Int64 // frames handed to OnAudio
	audioLost     atomic.Int64 // missing frames RED couldn't fill
	audioFilled   atomic.Int64 // missing frames filled from RED

	mu    sync.Mutex
	pli   func() // asks the provider of the track playing it now
	pliAt time.Time
}

// RxStats is what we received of one origin's media (cumulative counts)
// and what its provider says it sends us.
type RxStats struct {
	VideoPackets  int64 // RTP packets
	VideoLost     int64 // packets lost for good (after NACKs)
	AUs           int64 // access units delivered to OnVideo
	Keyframes     int64
	Bytes         int64 // of the delivered AUs
	Held          int64 // AUs held back until a keyframe (after loss)
	Undecryptable int64
	PLIs          int64 // keyframe requests sent
	AudioFrames   int64 // Opus frames delivered to OnAudio
	AudioLost     int64 // frames missing, not filled from RED
	AudioFilled   int64 // missing frames filled from RED
	Height, Top   int   // what the provider sends us, and its HIGH (0 = unknown)
	Via           string
}

// RxStats returns receive counters per origin.
func (m *Mesh) RxStats() map[string]RxStats {
	m.mu.Lock()
	os := make([]*origin, 0, len(m.origins))
	for _, o := range m.origins {
		os = append(os, o)
	}
	m.mu.Unlock()
	out := make(map[string]RxStats, len(os))
	m.rend.viewMu.Lock()
	defer m.rend.viewMu.Unlock()
	for _, o := range os {
		c := &o.rx
		s := RxStats{
			VideoPackets: c.videoPackets.Load(), VideoLost: c.videoLost.Load(),
			AUs: c.aus.Load(), Keyframes: c.keyframes.Load(), Bytes: c.bytes.Load(),
			Held: c.held.Load(), Undecryptable: c.undecryptable.Load(), PLIs: c.plis.Load(),
			AudioFrames: c.audioFrames.Load(), AudioLost: c.audioLost.Load(), AudioFilled: c.audioFilled.Load(),
		}
		if vs := m.rend.view[o.id]; vs != nil {
			s.Height, s.Top, s.Via = vs.height, vs.top, vs.from
		}
		out[o.id] = s
	}
	return out
}

// keyAskApp spaces the app's keyframe requests (a decoder error, a new
// surface) like the key gate's own.
const keyAskApp = 500 * time.Millisecond

// RequestKeyframe asks origin's provider for a keyframe (PLI), e.g. after
// our decoder failed. It reports whether a request went out.
func (m *Mesh) RequestKeyframe(origin string) bool {
	m.mu.Lock()
	o := m.origins[origin]
	m.mu.Unlock()
	if o == nil {
		return false
	}
	c := &o.rx
	c.mu.Lock()
	pli := c.pli
	now := time.Now()
	if pli == nil || now.Sub(c.pliAt) < keyAskApp {
		c.mu.Unlock()
		return false
	}
	c.pliAt = now
	c.mu.Unlock()
	pli()
	return true
}

func (c *rxCounters) setPLI(f func()) {
	c.mu.Lock()
	c.pli = f
	c.mu.Unlock()
}

// PeerRx is what one connection's RTP receive statistics say (cumulative).
type PeerRx struct {
	VideoPackets, AudioPackets uint32
	VideoLost, AudioLost       int32   // as RTP sequence gaps, before NACK recovery
	VideoJitterMs, AudioJitter float64 // interarrival jitter, ms
	NACKs, PLIs, FIRs          uint32  // feedback we sent
}

// PeerRx returns RTP receive statistics per connected peer.
func (m *Mesh) PeerRx() map[string]PeerRx {
	m.mu.Lock()
	peers := make([]*remote, 0, len(m.peers))
	for _, r := range m.peers {
		peers = append(peers, r)
	}
	m.mu.Unlock()
	out := map[string]PeerRx{}
	for _, r := range peers {
		if !r.connected.Load() {
			continue
		}
		rep, ok := m.getStats(r)
		if !ok {
			continue
		}
		var p PeerRx
		for _, st := range rep {
			in, ok := st.(webrtc.InboundRTPStreamStats)
			if !ok {
				continue
			}
			if in.Kind == "audio" {
				p.AudioPackets += in.PacketsReceived
				p.AudioLost += in.PacketsLost
				p.AudioJitter = max(p.AudioJitter, in.Jitter*1000)
			} else {
				p.VideoPackets += in.PacketsReceived
				p.VideoLost += in.PacketsLost
				p.VideoJitterMs = max(p.VideoJitterMs, in.Jitter*1000)
			}
			p.NACKs += in.NACKCount
			p.PLIs += in.PLICount
			p.FIRs += in.FIRCount
		}
		out[r.id] = p
	}
	return out
}

// NetworkChanged is told that our network changed (Wi-Fi to mobile data,
// or back): the candidate pairs in use may be dead. Connections we offered
// restart ICE now instead of after the watchdog's wait; the others' offerer
// restarts them when it sees the connection go. Signaling resumes by
// itself.
func (m *Mesh) NetworkChanged() {
	m.mu.Lock()
	var restart []*remote
	for _, r := range m.peers {
		if r.offerer {
			r.restarts = 0
			restart = append(restart, r)
		}
	}
	n := len(m.peers)
	m.mu.Unlock()
	m.opt.Log.Info("network changed", "peers", n, "restarting", len(restart))
	for _, r := range restart {
		if err := m.restartICE(r); err != nil {
			m.opt.Log.Warn("ICE restart after network change", "peer", r.id, "err", err)
		}
	}
}
