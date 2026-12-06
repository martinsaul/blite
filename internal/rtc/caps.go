package rtc

import (
	"net"
	"time"

	"github.com/pion/webrtc/v4"

	"blite/internal/proto"
)

// Caps reporting: what we could do as a relay, for the server's planner
// (proto.Caps). Checked every capsEvery, sent when it changed enough, at
// most every capsMinGap.
const (
	capsEvery  = 5 * time.Second
	capsMinGap = 15 * time.Second
)

// relayCaps is what we would report now.
func (m *Mesh) relayCaps() proto.Caps {
	c := proto.Caps{CPUFree: -1, Reach: m.reach(), Uptime: int(time.Since(m.started).Seconds()), Direct: true}
	c.UpKbps, c.UpSource = upCaps(int(m.rend.peakKbps.Load()), m.opt.UploadKbps)
	if m.opt.CPUFree != nil {
		c.CPUFree = m.opt.CPUFree()
	}
	return c
}

// upCaps is the upload we report: the measured peak, or our upload limit
// when that is lower (a limit can only make us a smaller relay).
func upCaps(peak, limit int) (int, string) {
	switch {
	case limit > 0 && (peak <= 0 || limit < peak):
		return limit, "declared"
	case peak > 0:
		return peak, "passive"
	}
	return 0, ""
}

// reach is how peers reach us, from our connected candidate pairs: public
// if one uses a public address of ours directly, nat if one connects
// without TURN, turn if all go through it; "" before any connects.
func (m *Mesh) reach() string {
	best := ""
	for _, r := range m.peerList() {
		pair, _, _, _, ok := m.iceStats(r)
		if !ok || pair == nil || pair.Local == nil {
			continue
		}
		l := pair.Local
		switch ip := net.ParseIP(l.Address); {
		case l.Typ == webrtc.ICECandidateTypeRelay:
			if best == "" {
				best = "turn"
			}
		case l.Typ == webrtc.ICECandidateTypeHost && ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate():
			return "public"
		default:
			best = "nat"
		}
	}
	return best
}

// capsChanged reports whether c differs enough from what we sent.
func capsChanged(old, c proto.Caps) bool {
	far := func(a, b, pct int) bool {
		d := a - b
		if d < 0 {
			d = -d
		}
		return d*100 > max(a, b)*pct
	}
	return old.Reach != c.Reach || old.UpSource != c.UpSource || far(old.UpKbps, c.UpKbps, 20) ||
		(old.CPUFree < 0) != (c.CPUFree < 0) || far(old.CPUFree, c.CPUFree, 25)
}

func (m *Mesh) capsLoop() {
	t := time.NewTicker(capsEvery)
	defer t.Stop()
	var sent proto.Caps
	var sentAt time.Time
	for {
		select {
		case <-m.done:
			return
		case <-t.C:
		}
		m.maybeSpeedTest(time.Now())
		c := m.relayCaps()
		if (sentAt.IsZero() || capsChanged(sent, c)) && time.Since(sentAt) >= capsMinGap {
			if m.sig.Caps(c) == nil {
				sent, sentAt = c, time.Now()
			}
		}
	}
}
