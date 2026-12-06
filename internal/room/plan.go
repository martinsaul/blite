package room

import (
	"maps"
	"slices"

	"blite/internal/proto"
)

// Relay planning. The server turns the volunteer queue and the members'
// Caps into a proto.Plan: which volunteers relay, and which relay each
// member is homed on. Builds below proto.MultiRelayBuild only understand one
// relay, so while one is in the room the plan is the legacy one: the queue's
// head relays for everyone, paused above proto.RelayMaxPeers.
//
// Plans are sticky: relays stay relays until they withdraw or leave, and
// members keep their home unless it is over capacity or gone.

const (
	// childKbps is what one child costs a relay's upload: about one HIGH
	// stream plus thumbnails.
	childKbps = 4500
	// defaultChildren is a relay's capacity when it reported no upload.
	defaultChildren = proto.RelayMaxPeers - 1
	minChildren     = 2
	maxChildren     = 16
	// maxUpKbps caps any reported upload: we can't verify it.
	maxUpKbps = 1_000_000
)

// capacity is how many members peer p can serve as a relay. Only a measured
// upload (the server's speed test, or passive: the most it has sent so far)
// can raise it above an unknown upload's, and as a lower bound never counts
// for less. A declared one (the user's upload limit) can only lower it:
// anyone can declare anything.
func (p *Peer) capacity() int {
	n := defaultChildren
	if up := p.measuredKbps(); up > 0 {
		n = max(children(up), defaultChildren)
	}
	if p.caps.UpSource == "declared" && p.caps.UpKbps > 0 {
		n = min(n, children(p.caps.UpKbps))
	}
	return n
}

// children is how many members an upload of kbps serves: 70% of it.
func children(kbps int) int {
	return min(max(kbps*7/10/childKbps, minChildren), maxChildren)
}

// measuredKbps is p's upload as measured: the higher of the server's speed
// test and the most it has sent (0 = unknown).
func (p *Peer) measuredKbps() int {
	up := p.speedKbps
	if p.caps.UpSource == "passive" {
		up = max(up, p.caps.UpKbps)
	}
	return up
}

// spareStreams is how many more streams peer p can upload by its measured
// upload (70% of it), sending sends already. The declared limit caps it.
func (p *Peer) spareStreams(sends int) int {
	up := p.measuredKbps()
	if p.caps.UpSource == "declared" && p.caps.UpKbps > 0 {
		up = min(up, p.caps.UpKbps)
	}
	return up*7/10/childKbps - sends
}

// legacy reports whether a member's build only understands one relay.
func (r *Room) legacy() bool {
	for _, p := range r.peers {
		if p.Build < proto.MultiRelayBuild {
			return true
		}
	}
	return false
}

// computePlan is the plan for r now (Epoch not set).
func (r *Room) computePlan() proto.Plan {
	p := proto.Plan{T: proto.TPlan, Queue: slices.Clone(r.relayQ)}
	if len(r.relayQ) == 0 {
		return p
	}
	if r.legacy() {
		if len(r.peers) > proto.RelayMaxPeers {
			p.Paused = true
			return p
		}
		p.Relays = []string{r.relayQ[0]}
	} else {
		p.Relays = r.pickRelays()
	}
	if len(p.Relays) > 0 {
		p.Home = r.assignHomes(p.Relays)
		p.Direct = r.directLinks(p.Relays, p.Home)
	}
	return p
}

// pickRelays chooses the relays among the volunteers: the current ones
// first (sticky), then by capacity, as many as the room needs (and one more
// for a member that avoids all the others), at most proto.MaxRelays. Volunteers only reachable via TURN never relay.
func (r *Room) pickRelays() []string {
	var cands []string
	for _, id := range r.relayQ {
		if p := r.peers[id]; p != nil && p.caps.Reach != "turn" {
			cands = append(cands, id)
		}
	}
	was := map[string]bool{}
	for _, id := range r.plan.Relays {
		was[id] = true
	}
	slices.SortStableFunc(cands, func(a, b string) int {
		if was[a] != was[b] {
			if was[a] {
				return -1
			}
			return 1
		}
		return r.peers[b].capacity() - r.peers[a].capacity()
	})
	var chosen []string
	total := 0
	for _, id := range cands {
		if len(chosen) == proto.MaxRelays {
			break
		}
		if len(chosen) > 0 && !was[id] && total >= len(r.peers)-len(chosen) && !r.avoidsAll(chosen) {
			break
		}
		chosen = append(chosen, id)
		total += r.peers[id].capacity()
	}
	return chosen
}

// avoidsAll reports whether a member (not a relay) asked to avoid every
// one of relays.
func (r *Room) avoidsAll(relays []string) bool {
	for id, p := range r.peers {
		if len(p.avoid) == 0 || slices.Contains(relays, id) {
			continue
		}
		if !slices.ContainsFunc(relays, func(rel string) bool { return !p.avoid[rel] }) {
			return true
		}
	}
	return false
}

// assignHomes homes every member on a relay: relays on themselves; others
// on their current home while it has room, else on the relay with the most
// room left; never on one they asked to avoid while another is there.
func (r *Room) assignHomes(relays []string) map[string]string {
	home := make(map[string]string, len(r.peers))
	load := map[string]int{}
	for _, id := range relays {
		home[id] = id
	}
	for _, id := range r.order {
		if _, done := home[id]; done {
			continue
		}
		if h := r.plan.Home[id]; slices.Contains(relays, h) && load[h] < r.peers[h].capacity() && !r.peers[id].avoid[h] {
			home[id] = h
			load[h]++
		}
	}
	for _, id := range r.order {
		if _, done := home[id]; done {
			continue
		}
		// relays it asked to avoid only if all are
		ok := slices.DeleteFunc(slices.Clone(relays), func(rel string) bool { return r.peers[id].avoid[rel] })
		if len(ok) == 0 {
			ok = relays
		}
		best := ok[0]
		for _, rel := range ok[1:] {
			if r.peers[rel].capacity()-load[rel] > r.peers[best].capacity()-load[best] {
				best = rel
			}
		}
		home[id] = best
		load[best]++
	}
	return home
}

// spareFor reports whether sharer p can upload one more direct stream,
// sending sends in the plan and direct already. An unknown upload counts
// for exactly one.
func (p *Peer) spareFor(sends, direct int) bool {
	if p.measuredKbps() == 0 {
		return direct == 0
	}
	return p.spareStreams(sends+direct) >= 1
}

// directLinks plans direct links for the members homed on a relay they
// avoid (they avoid them all): to every sharer that has upload to spare by
// its measured upload (one stream if that isn't known), so they take its
// video from the source instead. Sharers without spare upload stay on the
// relay. Both ends must
// understand Plan.Direct.
func (r *Room) directLinks(relays []string, home map[string]string) map[string][]string {
	var direct map[string][]string
	added := map[string]int{} // direct links each sharer got so far
	for _, id := range r.order {
		p, h := r.peers[id], home[id]
		if p == nil || h == id || !p.avoid[h] || !p.caps.Direct {
			continue
		}
		for _, sid := range r.order {
			s := r.peers[sid]
			if sid == id || sid == h || s == nil || !s.sharing || !s.caps.Direct {
				continue
			}
			if !s.spareFor(r.sends(sid, relays, home), added[sid]) {
				continue
			}
			if direct == nil {
				direct = map[string][]string{}
			}
			direct[id] = append(direct[id], sid)
			added[sid]++
		}
	}
	return direct
}

// sends is how many streams member id uploads in the plan: one to its
// relay, or as relay one per member homed on it and per other relay.
func (r *Room) sends(id string, relays []string, home map[string]string) int {
	if !slices.Contains(relays, id) {
		return 1
	}
	n := len(relays) - 1
	for m, h := range home {
		if h == id && m != id {
			n++
		}
	}
	return n
}

func samePlan(a, b proto.Plan) bool {
	return a.Paused == b.Paused && slices.Equal(a.Relays, b.Relays) &&
		slices.Equal(a.Queue, b.Queue) && maps.Equal(a.Home, b.Home) &&
		maps.EqualFunc(a.Direct, b.Direct, slices.Equal)
}

// announceLocked tells members what changed about relaying: builds below
// proto.MultiRelayBuild the Topology (when the queue changed or relay mode
// paused or resumed), newer ones the Plan (when it changed). except (a
// member who just joined) gets both in its Welcome instead.
func (m *Manager) announceLocked(r *Room, except string, queueChanged bool) {
	if _, paused, _ := r.topology(); queueChanged || paused != r.paused {
		r.paused = paused
		m.broadcastBuildLocked(r, except, false, r.topologyMsg())
	}
	if p := r.computePlan(); !samePlan(p, r.plan) {
		p.Epoch = r.plan.Epoch + 1
		r.plan = p
		m.broadcastBuildLocked(r, except, true, p)
	}
}

// broadcastBuildLocked sends msg to the members (but except) whose build
// understands plans (newer) or doesn't.
func (m *Manager) broadcastBuildLocked(r *Room, except string, newer bool, msg any) {
	for _, id := range r.order {
		if p := r.peers[id]; id != except && p.out != nil && (p.Build >= proto.MultiRelayBuild) == newer {
			p.out.Send(msg)
		}
	}
}

// planFor is the plan peer p gets in its Welcome (nil for older builds).
func (r *Room) planFor(p *Peer) *proto.Plan {
	if p.Build < proto.MultiRelayBuild {
		return nil
	}
	plan := r.plan
	plan.T = proto.TPlan
	return &plan
}

// validCaps reports whether c is plausible.
func validCaps(c proto.Caps) bool {
	switch c.Reach {
	case "", "public", "nat", "turn":
	default:
		return false
	}
	switch c.UpSource {
	case "", "declared", "passive":
	default:
		return false
	}
	return c.UpKbps >= 0 && c.CPUFree >= -1 && c.CPUFree <= 100 && c.Uptime >= 0
}

// SetCaps records peerID's Caps and replans.
func (m *Manager) SetCaps(code, peerID string, c proto.Caps) error {
	if !validCaps(c) {
		return ErrBadRequest
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rooms[code]
	if r == nil || r.peers[peerID] == nil {
		return ErrNoRoom
	}
	c.T = ""
	c.UpKbps = min(c.UpKbps, maxUpKbps)
	r.peers[peerID].caps = c
	m.announceLocked(r, "", false)
	return nil
}

// SetSpeed records peerID's upload as the server measured it (speed test)
// and replans.
func (m *Manager) SetSpeed(code, peerID string, kbps int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rooms[code]
	if r == nil || r.peers[peerID] == nil {
		return ErrNoRoom
	}
	r.peers[peerID].speedKbps = min(max(kbps, 0), maxUpKbps)
	m.announceLocked(r, "", false)
	return nil
}

// Speed is peerID's upload as the server measured it, in kbit/s (0 = not
// tested).
func (m *Manager) Speed(code, peerID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.rooms[code]; r != nil && r.peers[peerID] != nil {
		return r.peers[peerID].speedKbps
	}
	return 0
}

// Volunteering reports whether peerID is in its room's relay queue.
func (m *Manager) Volunteering(code, peerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rooms[code]
	return r != nil && r.peers[peerID] != nil && slices.Contains(r.relayQ, peerID)
}

// AvoidRelay records that peerID doesn't want to be homed on relay (it
// sent video that didn't match its source's) and replans. It stays avoided
// for as long as both are in the room.
func (m *Manager) AvoidRelay(code, peerID, relay string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rooms[code]
	if r == nil || r.peers[peerID] == nil {
		return ErrNoRoom
	}
	p := r.peers[peerID]
	maps.DeleteFunc(p.avoid, func(id string, _ bool) bool { return r.peers[id] == nil })
	if r.peers[relay] == nil || relay == peerID {
		return nil
	}
	if p.avoid == nil {
		p.avoid = map[string]bool{}
	}
	p.avoid[relay] = true
	m.announceLocked(r, "", false)
	return nil
}
