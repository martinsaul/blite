package rtc

import (
	"cmp"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"blite/internal/e2ee"
	"blite/internal/proto"
)

// End-to-end media encryption, when the room has it on
// (Welcome.E2EE). Each member encrypts what it sends with its own sender
// key and gives that key to every other member, sealed to the member's
// exchange key. Exchange keys are signed by identity keys, and both kinds
// of message travel as signals through the server, which can't read them.
// Relays forward media unchanged; a relay that decodes (transcoding) is a
// member and holds the keys like everyone else.
//
//   - On joining, we send our exchange key to everyone; members send theirs
//     to a newcomer. Whoever gets a verified exchange key sends back its
//     current sender key.
//   - When a member leaves, everyone makes a new sender key, hands it out,
//     and switches to it after keySwitchDelay, so the one who left can't
//     decrypt what follows. Old keys stay usable for keyGrace.
//   - When the owner turns encryption on mid-session (upgrade), everyone
//     exchanges keys as on joining. Once we hold every member's exchange
//     key (or after kxWait) and keySwitchDelay has passed, we encrypt what
//     we send. Meanwhile a sender's plain frames still play, until its
//     first encrypted frame arrives or plainWait runs out: after that, a
//     relay can't slip plain frames in.

var (
	keySwitchDelay = time.Second
	keyGrace       = 5 * time.Second
	kxWait         = 5 * time.Second
	plainWait      = 30 * time.Second
)

// kxMsg carries a member's exchange key and its identity signature.
type kxMsg struct {
	Pub string `json:"pub"`
	Sig string `json:"sig"`
}

// keyMsg carries a sender key sealed to the recipient.
type keyMsg struct {
	Sealed string `json:"sealed"`
}

type crypt struct {
	me   string
	ex   *e2ee.Exchange
	ring *e2ee.Keyring

	mu      sync.Mutex
	cur     *e2ee.SenderKey            // what we encrypt with
	next    *e2ee.SenderKey            // handed out, switched to after keySwitchDelay
	peerKX  map[string]string          // member -> verified exchange key
	kxSent  map[string]bool            // members we sent our exchange key to
	pending map[string]string          // sealed keys that arrived before the sender's exchange key
	kids    map[string]map[uint32]bool // member -> key ids of its sender keys we hold

	switchDelay, grace time.Duration // keySwitchDelay and keyGrace when made

	sending atomic.Bool // we encrypt what we send
	// Upgrade changeover: until plainUntil (zero: no changeover), frames
	// that don't decrypt play as plain unless their sender's encrypted
	// frames already arrived (sealed, by changeoverKey).
	plainUntil time.Time
	sealed     map[string]bool
}

func newCrypt(me string) *crypt {
	c := &crypt{me: me, ex: e2ee.NewExchange(), ring: e2ee.NewKeyring(), cur: e2ee.NewSenderKey(),
		peerKX: map[string]string{}, kxSent: map[string]bool{}, pending: map[string]string{}, kids: map[string]map[uint32]bool{},
		switchDelay: keySwitchDelay, grace: keyGrace}
	c.sending.Store(true)
	c.addKID(me, c.cur.KID)
	c.ring.AddFor(me, c.cur.KID, c.cur.Key) // we decode our own frames too (a relay's renditions loop back in tests)
	return c
}

// addKID notes that we hold member's key kid (c.mu held, or before use).
func (c *crypt) addKID(member string, kid uint32) {
	if c.kids[member] == nil {
		c.kids[member] = map[uint32]bool{}
	}
	c.kids[member][kid] = true
}

// retireKID retires member's key kid (c.mu held).
func (c *crypt) retireKID(member string, kid uint32, grace time.Duration) {
	c.ring.RetireFor(member, kid, grace)
	delete(c.kids[member], kid)
	if len(c.kids[member]) == 0 {
		delete(c.kids, member)
	}
}

// retireAll retires every key of member (c.mu held).
func (c *crypt) retireAll(member string, grace time.Duration) {
	for kid := range c.kids[member] {
		c.ring.RetireFor(member, kid, grace)
	}
	delete(c.kids, member)
}

// changeoverKey names who sealed a frame from origin: origin itself, or
// the relay transcoding it.
func changeoverKey(origin, transcoder string) string { return origin + "/" + transcoder }

// plainOK reports whether a frame from `from` that didn't decrypt may play
// as plain (upgrade changeover only).
func (c *crypt) plainOK(from string) bool {
	if c.plainUntil.IsZero() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.sealed[from] && time.Now().Before(c.plainUntil)
}

// sawSealed notes that `from` sends encrypted frames: its plain ones no
// longer play.
func (c *crypt) sawSealed(from string) {
	if c.plainUntil.IsZero() {
		return
	}
	c.mu.Lock()
	c.sealed[from] = true
	c.mu.Unlock()
}

func (c *crypt) sender() *e2ee.SenderKey {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

// sendKX sends our exchange key to peer, once.
func (m *Mesh) sendKX(peer string) {
	c := m.crypt.Load()
	c.mu.Lock()
	if c.kxSent[peer] {
		c.mu.Unlock()
		return
	}
	c.kxSent[peer] = true
	c.mu.Unlock()
	pub := c.ex.Public()
	sig := e2ee.SignExchange(m.opt.Identity.Private, m.sig.Welcome.Room, pub)
	m.sig.Signal(peer, signalMsg{KX: &kxMsg{Pub: pub, Sig: sig}})
}

// gotKX verifies peer's exchange key, answers with ours if we haven't sent
// it, and sends our sender key(s).
func (m *Mesh) gotKX(peer string, kx kxMsg) {
	m.mu.Lock()
	idKey := m.idKeys[peer]
	m.mu.Unlock()
	if !e2ee.VerifyExchange(idKey, m.sig.Welcome.Room, kx.Pub, kx.Sig) {
		m.opt.Log.Warn("e2ee: exchange key with a bad signature", "peer", peer)
		return
	}
	c := m.crypt.Load()
	c.mu.Lock()
	c.peerKX[peer] = kx.Pub
	sealed, waiting := c.pending[peer]
	delete(c.pending, peer)
	keys := []*e2ee.SenderKey{c.cur}
	if c.next != nil {
		keys = append(keys, c.next)
	}
	c.mu.Unlock()
	m.sendKX(peer)
	for _, k := range keys {
		m.sendKey(peer, kx.Pub, k)
	}
	if waiting {
		m.gotKey(peer, keyMsg{Sealed: sealed})
	}
}

func (m *Mesh) sendKey(peer, pub string, k *e2ee.SenderKey) {
	sealed, err := m.crypt.Load().ex.SealKey(pub, k)
	if err != nil {
		m.opt.Log.Warn("e2ee: sealing key", "peer", peer, "err", err)
		return
	}
	m.sig.Signal(peer, signalMsg{Key: &keyMsg{Sealed: sealed}})
}

// gotKey installs peer's sender key and asks it for a keyframe, since its
// frames so far were undecryptable.
func (m *Mesh) gotKey(peer string, k keyMsg) {
	c := m.crypt.Load()
	c.mu.Lock()
	pub, ok := c.peerKX[peer]
	if !ok {
		c.pending[peer] = k.Sealed
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	kid, key, err := c.ex.OpenKey(pub, k.Sealed)
	if err != nil {
		m.opt.Log.Warn("e2ee: can't open sender key", "peer", peer, "err", err)
		return
	}
	// Keys are held per sender: another member announcing the same key id
	// doesn't touch this one.
	c.mu.Lock()
	c.ring.AddFor(peer, kid, key)
	c.addKID(peer, kid)
	c.mu.Unlock()
	m.opt.Log.Info("e2ee: got sender key", "peer", peer)
	m.pliUpstream(peer, srcScreen)
}

// cryptForget drops a member's exchange key and retires its sender keys.
func (m *Mesh) cryptForget(peer string, grace time.Duration) {
	c := m.crypt.Load()
	c.mu.Lock()
	delete(c.peerKX, peer)
	delete(c.kxSent, peer)
	delete(c.pending, peer)
	c.retireAll(peer, grace)
	c.mu.Unlock()
}

// cryptRotate makes a new sender key, hands it to our remaining peers and
// switches to it after keySwitchDelay.
func (m *Mesh) cryptRotate() {
	c := m.crypt.Load()
	delay, grace := c.switchDelay, c.grace
	c.mu.Lock()
	if prev := c.next; prev != nil {
		c.retireKID(c.me, prev.KID, 0)
	}
	next := e2ee.NewSenderKey()
	c.next = next
	c.addKID(c.me, next.KID)
	c.ring.AddFor(c.me, next.KID, next.Key)
	peers := make(map[string]string, len(c.peerKX))
	for p, pub := range c.peerKX {
		peers[p] = pub
	}
	c.mu.Unlock()
	for p, pub := range peers {
		m.sendKey(p, pub, next)
	}
	time.AfterFunc(delay, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.next != next {
			return // a later leave replaced it
		}
		old := c.cur
		c.cur, c.next = next, nil
		c.retireKID(c.me, old.KID, grace)
	})
}

// cryptLeft forgets a member that left, retires its keys and replaces
// ours.
func (m *Mesh) cryptLeft(peer string) {
	m.cryptForget(peer, m.crypt.Load().grace)
	m.cryptRotate()
}

// gotEncrypted follows the room's encryption as the server states it: on
// turns it on mid-session; off once it is on is a downgrade, which we
// report and never follow.
func (m *Mesh) gotEncrypted(on bool) {
	switch {
	case on:
		m.encryptNow()
	case m.crypt.Load() != nil:
		m.opt.Log.Warn("e2ee: the server says the encrypted room is no longer encrypted")
		if m.opt.OnE2EEDowngrade != nil {
			m.opt.OnE2EEDowngrade()
		}
	}
}

// encryptNow turns encryption on mid-session (the owner upgraded the
// room): exchange keys with every member, then encrypt what we send. A
// room that is encrypted already stays as it is.
func (m *Mesh) encryptNow() {
	c := newCrypt(m.me())
	c.sending.Store(false)
	c.plainUntil = time.Now().Add(plainWait)
	c.sealed = map[string]bool{}
	if !m.crypt.CompareAndSwap(nil, c) {
		return
	}
	m.opt.Log.Info("e2ee: the room is now encrypted; exchanging keys")
	m.mu.Lock()
	members := make([]string, 0, len(m.members))
	for id := range m.members {
		members = append(members, id)
	}
	early := m.earlyKX
	m.earlyKX = nil
	m.mu.Unlock()
	for _, p := range members {
		m.sendKX(p)
	}
	for p, kx := range early {
		if m.HasMember(p) {
			m.gotKX(p, kx)
		}
	}
	go m.startSending(c)
	if m.opt.OnEncrypted != nil {
		m.opt.OnEncrypted()
	}
}

// startSending switches c to encrypting what we send once we hold every
// member's exchange key (so they got our sender key) or kxWait passed,
// plus keySwitchDelay for the key to arrive.
func (m *Mesh) startSending(c *crypt) {
	deadline := time.Now().Add(kxWait)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !m.haveAllKX(c) && time.Now().Before(deadline) {
		select {
		case <-m.done:
			return
		case <-tick.C:
		}
	}
	select {
	case <-m.done:
		return
	case <-time.After(c.switchDelay):
	}
	c.sending.Store(true)
	m.opt.Log.Info("e2ee: encrypting what we send")
}

// haveAllKX reports whether c holds every member's exchange key.
func (m *Mesh) haveAllKX(c *crypt) bool {
	m.mu.Lock()
	members := make([]string, 0, len(m.members))
	for id := range m.members {
		members = append(members, id)
	}
	m.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range members {
		if c.peerKX[id] == "" {
			return false
		}
	}
	return true
}

// stashKX keeps a member's exchange key that came before the room's
// upgrade reached us (one per member), for encryptNow.
func (m *Mesh) stashKX(peer string, kx kxMsg) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.earlyKX == nil {
		m.earlyKX = map[string]kxMsg{}
	}
	m.earlyKX[peer] = kx
}

// namesOf maps peer IDs to member names (the ID if we don't know it).
func (m *Mesh) namesOf(ids []string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, cmp.Or(m.names[id], id))
	}
	return out
}

// CantEncrypt names the members whose builds can't encrypt end to end (the
// server refuses to encrypt the room while they are in it).
func (m *Mesh) CantEncrypt() []string {
	m.mu.Lock()
	var ids []string
	for id := range m.members {
		if m.builds[id] < proto.E2EEBuild {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	slices.Sort(ids)
	return m.namesOf(ids)
}

// Encrypt (owner) asks the server to turn on end-to-end encryption for the
// room; OnEncrypted or OnEncryptRefused follows.
func (m *Mesh) Encrypt() error { return m.sig.Encrypt() }

// encVideo and encAudio encrypt what we send, when the room is encrypted.
func (m *Mesh) encVideo(au []byte) []byte {
	c := m.crypt.Load()
	if c == nil || !c.sending.Load() {
		return au
	}
	return c.sender().EncryptVideo(au)
}

func (m *Mesh) encAudio(f []byte) []byte {
	c := m.crypt.Load()
	if c == nil || !c.sending.Load() {
		return f
	}
	return c.sender().EncryptAudio(f)
}

// decVideo and decAudio decrypt what we received for origin; ok false = drop it.
// Video arriving via a relay may be sealed with the relay's sender key when we
// asked that relay to transcode origin's stream (transcoder != "").
func (m *Mesh) decVideo(origin, transcoder string, au []byte) ([]byte, bool) {
	c := m.crypt.Load()
	if c == nil {
		return au, true
	}
	var (
		out []byte
		err error
	)
	if transcoder != "" {
		out, err = c.ring.DecryptVideoFromAny(au, origin, transcoder)
	} else {
		out, err = c.ring.DecryptVideoFrom(origin, au)
	}
	return m.opened(c, changeoverKey(origin, transcoder), au, out, err)
}

func (m *Mesh) decAudio(origin string, f []byte) ([]byte, bool) {
	c := m.crypt.Load()
	if c == nil {
		return f, true
	}
	out, err := c.ring.DecryptAudioFrom(origin, f)
	return m.opened(c, changeoverKey(origin, ""), f, out, err)
}

// opened finishes decVideo and decAudio: what decrypted plays; what
// didn't plays as plain during an upgrade's changeover (plainOK), else is
// dropped.
func (m *Mesh) opened(c *crypt, from string, in, out []byte, err error) ([]byte, bool) {
	if err == nil {
		c.sawSealed(from)
		return out, true
	}
	if c.plainOK(from) {
		return in, true
	}
	m.logDecrypt(err)
	return nil, false
}

var decryptLog struct {
	sync.Mutex
	at time.Time
}

// logDecrypt notes undecryptable frames, at most every 10 s: missing keys
// are normal for a moment after a join; tampered frames are not.
func (m *Mesh) logDecrypt(err error) {
	decryptLog.Lock()
	quiet := time.Since(decryptLog.at) < 10*time.Second
	if !quiet {
		decryptLog.at = time.Now()
	}
	decryptLog.Unlock() // every undecryptable frame takes it
	if quiet {
		return
	}
	if errors.Is(err, e2ee.ErrNoKey) {
		m.opt.Log.Info("e2ee: dropping frames until the sender's key arrives")
	} else {
		m.opt.Log.Warn("e2ee: dropping a frame that failed authentication", "err", err)
	}
}

// Sealing reports whether we encrypt what we send (after an upgrade, once
// the key exchange is done).
func (m *Mesh) Sealing() bool {
	c := m.crypt.Load()
	return c != nil && c.sending.Load()
}

// Encrypted reports whether the room's media is encrypted end to end.
func (m *Mesh) Encrypted() bool { return m.crypt.Load() != nil }

// ForgetKeysOf drops every sender key we hold from peer (tests: what a
// member without the keys sees).
func (m *Mesh) ForgetKeysOf(peer string) {
	c := m.crypt.Load()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retireAll(peer, 0)
	delete(c.peerKX, peer)
}
