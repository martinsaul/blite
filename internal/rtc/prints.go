package rtc

// Fingerprints: checking what a relay shows us against what the source sent.
//
//   - The source fingerprints the video it sends a few times a second
//     (OwnPrint, vhash) and every printEvery sends the members who get its
//     video through a relay a batch of them over signaling, never through
//     the relay: signed with its identity key and, in encrypted rooms,
//     sealed to the member's exchange key.
//   - Such a member fingerprints the frames it decodes (ViewPrint), and once
//     the source's prints for that moment had time to arrive, checks each
//     against the source's from printWindow around it.
//   - When hashes arrive but most of our frames over printJudge match none,
//     the relay is altering the video: we stop accepting its re-encoded
//     copies, stop asking it for them, and ask the server to home us on
//     another relay. The UI warns.
//   - No hashes (an older source, or its signaling is down): unverified.
//
// Older clients ignore the prints and send none.

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"blite/internal/vhash"
)

const (
	printEvery  = 2 * time.Second  // a source sends its prints this often
	printWindow = 3 * time.Second  // our frame matches source prints this close in time
	printJudge  = 10 * time.Second // the verdict looks back this far
	printFresh  = 3 * printEvery   // hashes arriving: a batch came this recently
	printMinRes = 5                // checked frames needed for a verdict
	printMaxOut = 64               // prints a source holds between batches
)

// Verify is how far what we see of an origin through a relay is checked.
type Verify int

const (
	VerifyNone       Verify = iota // not through a relay
	VerifyUnverified               // no prints from the source to check against
	VerifyOK                       // prints arrive and our frames match them
	VerifyAltering                 // our frames don't match the source's
)

// RelayView is what we know of the relay we see an origin through.
type RelayView struct {
	Relay     string // "" = not through a relay
	Reencoded bool   // it sends us its own encode (a rendition), not the origin's
	Verify    Verify
}

// printSample is one fingerprint: its capture time (ms since the epoch,
// the sender's clock) and hash.
type printSample struct {
	TS   int64  `json:"ts"`
	Hash uint64 `json:"h"`
}

// printBatch is what a source signs: its prints for one member.
type printBatch struct {
	Room    string        `json:"room"`
	From    string        `json:"from"`
	To      string        `json:"to"`
	Samples []printSample `json:"samples"`
}

// printsMsg (source to member, over signaling) carries a signed batch,
// sealed in encrypted rooms.
type printsMsg struct {
	Batch  json.RawMessage `json:"batch,omitempty"`
	Sig    []byte          `json:"sig,omitempty"`
	Sealed string          `json:"sealed,omitempty"` // a printsMsg with Batch and Sig, sealed to us
}

// printAt is a fingerprint on our clock.
type printAt struct {
	at   time.Time
	hash uint64
}

type printResult struct {
	at    time.Time
	match bool
}

// printView is what we checked of one origin's video through its relay.
type printView struct {
	relay     string
	src       []printAt // the source's prints
	lastBatch time.Time
	ours      []printAt // our frames not checked yet
	results   []printResult
	altering  bool
}

type printState struct {
	mu       sync.Mutex
	out      []printSample         // ours, not sent yet
	view     map[string]*printView // origin ->
	distrust map[string]bool       // relays caught altering video
}

func printMessage(batch []byte) []byte { return append([]byte("bshare-prints\x00"), batch...) }

// OwnPrint (source) records a fingerprint of the video we send.
func (m *Mesh) OwnPrint(h uint64) {
	m.prints.mu.Lock()
	defer m.prints.mu.Unlock()
	if len(m.prints.out) >= printMaxOut {
		m.prints.out = m.prints.out[1:]
	}
	m.prints.out = append(m.prints.out, printSample{TS: time.Now().UnixMilli(), Hash: h})
}

func (m *Mesh) printsLoop() {
	t := time.NewTicker(printEvery)
	defer t.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-t.C:
		}
		m.sendPrints()
	}
}

// sendPrints sends our prints since the last batch to every member that
// gets our video through a relay.
func (m *Mesh) sendPrints() {
	m.prints.mu.Lock()
	out := m.prints.out
	m.prints.out = nil
	m.prints.mu.Unlock()
	if len(out) == 0 {
		return
	}
	m.mu.Lock()
	var to []string
	for id := range m.members {
		if !m.directLocked(id) {
			to = append(to, id)
		}
	}
	m.mu.Unlock()
	for _, id := range to {
		if msg, ok := m.printsFor(id, out); ok {
			go m.sig.Signal(id, signalMsg{Prints: msg})
		}
	}
}

// printsFor signs (and in encrypted rooms seals) out for member id.
func (m *Mesh) printsFor(id string, out []printSample) (*printsMsg, bool) {
	w := m.sig.Welcome
	batch, err := json.Marshal(printBatch{Room: w.Room, From: w.PeerID, To: id, Samples: out})
	if err != nil || m.opt.Identity.Private == nil {
		return nil, false
	}
	msg := &printsMsg{Batch: batch, Sig: ed25519.Sign(m.opt.Identity.Private, printMessage(batch))}
	c := m.crypt.Load()
	if c == nil {
		return msg, true
	}
	c.mu.Lock()
	pub := c.peerKX[id]
	c.mu.Unlock()
	if pub == "" {
		return nil, false // no key to seal with yet: next batch
	}
	inner, _ := json.Marshal(msg)
	sealed, err := c.ex.Seal(pub, inner)
	if err != nil {
		return nil, false
	}
	return &printsMsg{Sealed: sealed}, true
}

// openPrints checks a batch from member `from`: sealed to us if the room is
// encrypted, signed by from's identity key, and from it, to us, in this
// room.
func (m *Mesh) openPrints(from string, msg printsMsg) (printBatch, bool) {
	var b printBatch
	if c := m.crypt.Load(); c != nil {
		c.mu.Lock()
		pub := c.peerKX[from]
		c.mu.Unlock()
		if pub == "" || msg.Sealed == "" {
			return b, false
		}
		inner, err := c.ex.Open(pub, msg.Sealed)
		if err != nil || json.Unmarshal(inner, &msg) != nil {
			return b, false
		}
	}
	m.mu.Lock()
	key := m.idKeys[from]
	m.mu.Unlock()
	pub, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, printMessage(msg.Batch), msg.Sig) {
		return b, false
	}
	w := m.sig.Welcome
	if json.Unmarshal(msg.Batch, &b) != nil || b.From != from || b.To != w.PeerID || b.Room != w.Room {
		return b, false
	}
	return b, true
}

// gotPrints (member) records a source's prints. Their times are mapped
// onto our clock by the batch's arrival, so clocks needn't agree.
func (m *Mesh) gotPrints(from string, msg printsMsg) {
	b, ok := m.openPrints(from, msg)
	if !ok {
		m.opt.Log.Debug("ignored fingerprints", "from", from)
		return
	}
	if len(b.Samples) == 0 {
		return
	}
	now := time.Now()
	newest := slices.MaxFunc(b.Samples, func(a, b printSample) int { return int(a.TS - b.TS) }).TS
	m.prints.mu.Lock()
	defer m.prints.mu.Unlock()
	pv := m.printViewLocked(from)
	pv.lastBatch = now
	for _, s := range b.Samples[max(0, len(b.Samples)-printMaxOut):] {
		pv.src = append(pv.src, printAt{now.Add(-time.Duration(newest-s.TS) * time.Millisecond), s.Hash})
	}
	pv.src = slices.DeleteFunc(pv.src, func(p printAt) bool { return now.Sub(p.at) > printJudge+2*printWindow })
}

func (m *Mesh) printViewLocked(origin string) *printView {
	if m.prints.view == nil {
		m.prints.view = map[string]*printView{}
	}
	pv := m.prints.view[origin]
	if pv == nil {
		pv = &printView{}
		m.prints.view[origin] = pv
	}
	return pv
}

// relayOf is the relay we get origin's video through ("" = none).
func (m *Mesh) relayOf(origin string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.providerLocked(origin); p != origin {
		return p
	}
	return ""
}

// ViewPrint (member) checks a fingerprint of a frame of origin's video we
// just decoded.
func (m *Mesh) ViewPrint(origin string, h uint64) {
	relay := m.relayOf(origin)
	now := time.Now()
	m.prints.mu.Lock()
	pv := m.printViewLocked(origin)
	if pv.relay != relay {
		pv.relay, pv.ours, pv.results, pv.altering = relay, nil, nil, false
	}
	if relay == "" {
		m.prints.mu.Unlock()
		return
	}
	pv.ours = append(pv.ours, printAt{now, h})
	caught := m.judgeLocked(pv, now)
	m.prints.mu.Unlock()
	if caught {
		m.distrust(origin, relay)
	}
}

// judgeLocked checks our frames whose source prints have had time to
// arrive and reports whether the relay just turned out to alter the video.
func (m *Mesh) judgeLocked(pv *printView, now time.Time) bool {
	i := 0
	for ; i < len(pv.ours) && now.Sub(pv.ours[i].at) >= printWindow; i++ {
		o := pv.ours[i]
		best, any := 64, false
		for _, s := range pv.src {
			if d := s.at.Sub(o.at); d >= -printWindow && d <= printWindow {
				best, any = min(best, vhash.Distance(s.hash, o.hash)), true
			}
		}
		if any { // no prints around it: nothing to check against
			pv.results = append(pv.results, printResult{o.at, best <= vhash.Match})
		}
	}
	pv.ours = pv.ours[i:]
	pv.results = slices.DeleteFunc(pv.results, func(r printResult) bool { return now.Sub(r.at) > printJudge })
	if pv.altering || len(pv.results) < printMinRes {
		return false
	}
	bad := 0
	for _, r := range pv.results {
		if !r.match {
			bad++
		}
	}
	pv.altering = bad*10 >= len(pv.results)*7
	return pv.altering
}

// distrust acts on relay altering origin's video: no more of its re-encoded
// copies, nor asks for them, and a home on another relay if there is one.
func (m *Mesh) distrust(origin, relay string) {
	m.opt.Log.Warn("relay video doesn't match the source's fingerprints", "origin", origin, "relay", relay)
	m.prints.mu.Lock()
	if m.prints.distrust == nil {
		m.prints.distrust = map[string]bool{}
	}
	m.prints.distrust[relay] = true
	m.prints.mu.Unlock()
	m.rend.viewMu.Lock()
	for _, vs := range m.rend.view {
		if vs.from == relay {
			vs.transcoder, vs.askedFrom, vs.granted = "", "", 0
		}
	}
	m.rend.viewMu.Unlock()
	go func() {
		if err := m.sig.AvoidRelay(relay); err != nil {
			m.opt.Log.Warn("asking for another relay", "err", err)
		}
	}()
	if m.opt.OnVerify != nil {
		m.opt.OnVerify(origin)
	}
}

// distrusted reports whether relay was caught altering video.
func (m *Mesh) distrusted(relay string) bool {
	m.prints.mu.Lock()
	defer m.prints.mu.Unlock()
	return m.prints.distrust[relay]
}

// SetOriginalOnly makes us never ask relays for re-encoded copies.
func (m *Mesh) SetOriginalOnly(on bool) { m.originalOnly.Store(on) }

// noRenditionFrom reports whether we don't ask relay for renditions.
func (m *Mesh) noRenditionFrom(relay string) bool {
	return m.originalOnly.Load() || m.distrusted(relay)
}

// RelayView reports the relay we see origin through and how far it checks
// out.
func (m *Mesh) RelayView(origin string) RelayView {
	relay := m.relayOf(origin)
	if relay == "" {
		return RelayView{}
	}
	v := RelayView{Relay: relay, Verify: VerifyUnverified}
	m.rend.viewMu.Lock()
	if vs := m.rend.view[origin]; vs != nil && vs.from == relay {
		v.Reencoded = vs.transcoder == relay
	}
	m.rend.viewMu.Unlock()
	m.prints.mu.Lock()
	defer m.prints.mu.Unlock()
	pv := m.prints.view[origin]
	switch {
	case pv != nil && pv.relay == relay && pv.altering:
		v.Verify = VerifyAltering
	case pv != nil && !pv.lastBatch.IsZero() && time.Since(pv.lastBatch) < printFresh:
		v.Verify = VerifyOK
	}
	return v
}

// forgetPrints drops what we know about a member's prints.
func (m *Mesh) forgetPrints(id string) {
	m.prints.mu.Lock()
	delete(m.prints.view, id)
	m.prints.mu.Unlock()
}
