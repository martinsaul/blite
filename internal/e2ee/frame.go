// Package e2ee encrypts media end to end: each sender encrypts
// its encoded frames with its own key, which only room members get, so a
// relay without the keys forwards media it can't read.
//
// Video is encrypted per H.264 NAL unit. The NAL header byte stays in
// clear (relays look for keyframes, and Pion's packetizer groups by NAL
// type); the rest becomes
//
//	kid(4) | counter(8) | AES-128-GCM(payload) | tag(16) | 0x80
//
// with H.264 emulation prevention applied, so no start code appears inside
// it. The trailer keeps the NAL from ending in a zero byte. The header byte,
// kid and counter are authenticated. Audio frames carry the same fields
// without the header byte or the escaping.
package e2ee

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	KeySize  = 16
	hdrSize  = 4 + 8 // kid, counter
	tagSize  = 16
	trailer  = 0x80
	overhead = hdrSize + tagSize + 1

	// Replay windows per KID (RFC 6479 sliding bitmap). Counters are assigned
	// per NAL unit and shared across layers and relay transcodes, so video
	// gets 2048 to cover multi-slice 4K keyframes and cross-track skew.
	videoReplayWindow = 2048
	audioReplayWindow = 256
)

var (
	ErrNoKey       = errors.New("e2ee: no key for this frame")
	ErrBadFrame    = errors.New("e2ee: malformed or tampered frame")
	ErrWrongSender = errors.New("e2ee: frame key does not belong to expected sender")
	ErrReplay      = errors.New("e2ee: replayed or out-of-window frame")
)

// SenderKey encrypts our frames. Safe for concurrent use.
type SenderKey struct {
	KID  uint32
	Key  [KeySize]byte
	aead cipher.AEAD
	ctr  atomic.Uint64
}

// NewSenderKey makes a random key. kid must not collide with another
// sender key the room's members hold; callers pick it at random.
func NewSenderKey() *SenderKey {
	var k [KeySize]byte
	rand.Read(k[:])
	var id [4]byte
	rand.Read(id[:])
	return newSenderKey(binary.BigEndian.Uint32(id[:]), k)
}

func newSenderKey(kid uint32, k [KeySize]byte) *SenderKey {
	return &SenderKey{KID: kid, Key: k, aead: newAEAD(k)}
}

func newAEAD(k [KeySize]byte) cipher.AEAD {
	b, _ := aes.NewCipher(k[:])
	a, _ := cipher.NewGCM(b)
	return a
}

// seal appends hdr(kid, counter) | ciphertext | tag of p to dst; prefix is
// authenticated too (the NAL header byte, or nothing).
func (s *SenderKey) seal(dst, prefix, p []byte) []byte {
	n := s.ctr.Add(1)
	var h [hdrSize]byte
	binary.BigEndian.PutUint32(h[:4], s.KID)
	binary.BigEndian.PutUint64(h[4:], n)
	dst = append(dst, h[:]...)
	return s.aead.Seal(dst, nonce(n), p, aad(prefix, h[:]))
}

func nonce(n uint64) []byte {
	var b [12]byte
	binary.BigEndian.PutUint64(b[4:], n)
	return b[:]
}

func aad(prefix, h []byte) []byte {
	return append(append(make([]byte, 0, len(prefix)+len(h)), prefix...), h...)
}

// replayWindow is an RFC 6479 sliding-bitmap anti-replay window.
// len(bits) must be size/64 + 1 (with size a positive multiple of 64) so the
// oldest block in [max-size+1, max] never shares a slot with max's block.
type replayWindow struct {
	size uint64
	max  uint64
	seen bool
	bits []uint64
}

// check reports whether ctr is fresh (not yet seen and within the window)
// without modifying the window.
func (w *replayWindow) check(ctr uint64) bool {
	if !w.seen || ctr > w.max {
		return true
	}
	if w.max-ctr >= w.size {
		return false
	}
	blk := ctr >> 6
	return w.bits[blk%uint64(len(w.bits))]&(1<<(ctr&63)) == 0
}

// accept records ctr if it is fresh and within the window.
func (w *replayWindow) accept(ctr uint64) bool {
	n := uint64(len(w.bits))
	if !w.seen {
		w.seen = true
		w.max = ctr
		w.bits[(ctr>>6)%n] = 1 << (ctr & 63)
		return true
	}
	if ctr > w.max {
		oldBlk := w.max >> 6
		newBlk := ctr >> 6
		diff := newBlk - oldBlk
		if diff >= n {
			clear(w.bits)
		} else {
			for i := uint64(1); i <= diff; i++ {
				w.bits[(oldBlk+i)%n] = 0
			}
		}
		w.max = ctr
		w.bits[newBlk%n] |= 1 << (ctr & 63)
		return true
	}
	if w.max-ctr >= w.size {
		return false
	}
	idx := (ctr >> 6) % n
	bit := uint64(1) << (ctr & 63)
	if w.bits[idx]&bit != 0 {
		return false
	}
	w.bits[idx] |= bit
	return true
}

// canAcceptBatch reports whether every counter in ctrs can be accepted
// together (each fresh, all distinct, and spanning less than w.size).
func (w *replayWindow) canAcceptBatch(ctrs []uint64) bool {
	if len(ctrs) == 0 {
		return true
	}
	minC, maxC := ctrs[0], ctrs[0]
	for i, c := range ctrs {
		if !w.check(c) {
			return false
		}
		for j := range i {
			if ctrs[j] == c {
				return false
			}
		}
		if c < minC {
			minC = c
		}
		if c > maxC {
			maxC = c
		}
	}
	return maxC-minC < w.size
}

// acceptBatch atomically accepts all counters in ctrs, or rejects all of them
// without modifying the window.
func (w *replayWindow) acceptBatch(ctrs []uint64) bool {
	if len(ctrs) == 1 {
		return w.accept(ctrs[0])
	}
	if !w.canAcceptBatch(ctrs) {
		return false
	}
	for _, c := range ctrs {
		w.accept(c)
	}
	return true
}

// Keyring holds the keys of the senders we can decrypt, per sender and key
// id: a member announcing another member's key id can't displace that
// member's key.
type Keyring struct {
	mu   sync.RWMutex
	keys map[uint32]map[string]*ringKey // kid -> owner -> key
}

type ringKey struct {
	aead    cipher.AEAD
	key     [KeySize]byte
	owner   string
	expires time.Time // zero = current

	mu        sync.Mutex
	videoWin  replayWindow
	audioWin  replayWindow
	videoBits [videoReplayWindow/64 + 1]uint64
	audioBits [audioReplayWindow/64 + 1]uint64
}

func newRingKey(owner string, k [KeySize]byte) *ringKey {
	rk := &ringKey{aead: newAEAD(k), key: k, owner: owner}
	rk.videoWin = replayWindow{size: videoReplayWindow, bits: rk.videoBits[:]}
	rk.audioWin = replayWindow{size: audioReplayWindow, bits: rk.audioBits[:]}
	return rk
}

func (k *ringKey) live(now time.Time) bool { return k.expires.IsZero() || now.Before(k.expires) }

func NewKeyring() *Keyring { return &Keyring{keys: map[uint32]map[string]*ringKey{}} }

// Add installs a key without binding it to a specific owner.
func (r *Keyring) Add(kid uint32, k [KeySize]byte) {
	r.AddFor("", kid, k)
}

// AddFor installs owner's key kid, replacing owner's previous key under that
// id. Keys of other owners are untouched, whatever their id. Installing the
// exact same (owner, kid, key) again is a no-op so replayed key messages
// cannot reset the replay window.
func (r *Keyring) AddFor(owner string, kid uint32, k [KeySize]byte) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked(now)
	byOwner := r.keys[kid]
	if byOwner == nil {
		byOwner = map[string]*ringKey{}
		r.keys[kid] = byOwner
	}
	if existing := byOwner[owner]; existing != nil && existing.key == k {
		return
	}
	byOwner[owner] = newRingKey(owner, k)
}

// Retire keeps every key under kid usable for grace (frames still in
// flight), then drops them. It also drops keys whose grace ended.
func (r *Keyring) Retire(kid uint32, grace time.Duration) {
	r.retire(kid, grace, func(string) bool { return true })
}

// RetireFor is Retire for owner's key kid only.
func (r *Keyring) RetireFor(owner string, kid uint32, grace time.Duration) {
	r.retire(kid, grace, func(o string) bool { return o == owner })
}

func (r *Keyring) retire(kid uint32, grace time.Duration, match func(owner string) bool) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for o, k := range r.keys[kid] {
		if !match(o) {
			continue
		}
		if grace <= 0 {
			delete(r.keys[kid], o)
		} else {
			k.expires = now.Add(grace)
		}
	}
	r.sweepLocked(now)
}

func (r *Keyring) sweepLocked(now time.Time) {
	for kid, byOwner := range r.keys {
		for o, k := range byOwner {
			if !k.live(now) {
				delete(byOwner, o)
			}
		}
		if len(byOwner) == 0 {
			delete(r.keys, kid)
		}
	}
}

// Has reports whether some owner's key kid is usable.
func (r *Keyring) Has(kid uint32) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now()
	for _, k := range r.keys[kid] {
		if k.live(now) {
			return true
		}
	}
	return false
}

// HasFor reports whether owner's key kid is usable.
func (r *Keyring) HasFor(owner string, kid uint32) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k := r.keys[kid][owner]
	return k != nil && k.live(time.Now())
}

// candidates are the usable keys under kid a frame may be opened with: those
// of origins when checkOwner, else any.
func (r *Keyring) candidates(kid uint32, checkOwner bool, origins []string) ([]*ringKey, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now()
	byOwner := r.keys[kid]
	var out []*ringKey
	if checkOwner {
		for _, o := range origins {
			if k := byOwner[o]; o != "" && k != nil && k.live(now) && !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	} else {
		for _, k := range byOwner {
			if k.live(now) {
				out = append(out, k)
			}
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	for _, k := range byOwner {
		if k.live(now) {
			return nil, ErrWrongSender
		}
	}
	return nil, ErrNoKey
}

// openNAL checks key, owner, and replay window (without advancing it) and
// decrypts hdr | ciphertext | tag; prefix as in seal. Callers must commit
// (rk, ctr) to the appropriate replay window after all AEAD opens succeed.
func (r *Keyring) openPart(dst, prefix, b []byte, video, checkOwner bool, origins []string) ([]byte, *ringKey, uint32, uint64, error) {
	if len(b) < hdrSize+tagSize {
		return nil, nil, 0, 0, ErrBadFrame
	}
	kid := binary.BigEndian.Uint32(b[:4])
	ctr := binary.BigEndian.Uint64(b[4:hdrSize])
	rks, err := r.candidates(kid, checkOwner, origins)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	err = ErrBadFrame
	for _, rk := range rks {
		rk.mu.Lock()
		var fresh bool
		if video {
			fresh = rk.videoWin.check(ctr)
		} else {
			fresh = rk.audioWin.check(ctr)
		}
		rk.mu.Unlock()
		if !fresh {
			err = ErrReplay
			continue
		}
		out, oerr := rk.aead.Open(dst, nonce(ctr), b[hdrSize:], aad(prefix, b[:hdrSize]))
		if oerr == nil {
			return out, rk, kid, ctr, nil
		}
	}
	return nil, nil, 0, 0, err
}

// FrameKID is the key id an encrypted audio frame or video access unit
// was sealed with (0, false if it carries none).
func FrameKID(b []byte, video bool) (uint32, bool) {
	if video {
		nals := splitNALs(b)
		if len(nals) == 0 || len(nals[0]) < 1+4 {
			return 0, false
		}
		var h [4]byte
		if n := copy(h[:], unescape(nals[0][1:min(len(nals[0]), 32)])); n < 4 {
			return 0, false
		}
		return binary.BigEndian.Uint32(h[:]), true
	}
	if len(b) < 4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(b[:4]), true
}

// EncryptAudio seals one Opus frame.
func (s *SenderKey) EncryptAudio(p []byte) []byte {
	return s.seal(make([]byte, 0, len(p)+hdrSize+tagSize), nil, p)
}

// DecryptAudio opens one Opus frame without restricting the key's owner.
func (r *Keyring) DecryptAudio(b []byte) ([]byte, error) {
	return r.decryptAudio(false, nil, b)
}

// DecryptAudioFrom opens one Opus frame and requires its KID to belong to origin.
func (r *Keyring) DecryptAudioFrom(origin string, b []byte) ([]byte, error) {
	return r.decryptAudio(true, []string{origin}, b)
}

func (r *Keyring) decryptAudio(checkOwner bool, origins []string, b []byte) ([]byte, error) {
	out, rk, _, ctr, err := r.openPart(nil, nil, b, false, checkOwner, origins)
	if err != nil {
		return nil, err
	}
	rk.mu.Lock()
	ok := rk.audioWin.accept(ctr)
	rk.mu.Unlock()
	if !ok {
		return nil, ErrReplay
	}
	return out, nil
}

var startCode = []byte{0, 0, 0, 1}

// EncryptVideo seals an Annex B access unit NAL by NAL.
func (s *SenderKey) EncryptVideo(au []byte) []byte {
	nals := splitNALs(au)
	out := make([]byte, 0, len(au)+len(nals)*(overhead+8)+len(au)/64)
	for _, n := range nals {
		if len(n) == 0 {
			continue
		}
		body := s.seal(make([]byte, 0, len(n)+overhead), n[:1], n[1:])
		body = append(body, trailer)
		out = append(out, startCode...)
		out = append(out, n[0])
		out = escape(out, body)
	}
	return out
}

// DecryptVideo opens an access unit sealed by EncryptVideo without restricting
// the key's owner. Any NAL that fails fails the whole unit.
func (r *Keyring) DecryptVideo(au []byte) ([]byte, error) {
	return r.decryptVideo(false, nil, au)
}

// DecryptVideoFrom opens an access unit and requires every NAL's KID to belong
// to origin.
func (r *Keyring) DecryptVideoFrom(origin string, au []byte) ([]byte, error) {
	return r.decryptVideo(true, []string{origin}, au)
}

// DecryptVideoFromAny opens an access unit and requires every NAL's KID to
// belong to one of origins (e.g. an origin or its authorized transcoding relay).
func (r *Keyring) DecryptVideoFromAny(au []byte, origins ...string) ([]byte, error) {
	return r.decryptVideo(true, origins, au)
}

type nalCommit struct {
	rk  *ringKey
	kid uint32
	ctr uint64
}

func (r *Keyring) decryptVideo(checkOwner bool, origins []string, au []byte) ([]byte, error) {
	nals := splitNALs(au)
	if len(nals) == 0 {
		return nil, ErrBadFrame
	}
	out := make([]byte, 0, len(au))
	var commitBuf [8]nalCommit
	commits := commitBuf[:0]
	for _, n := range nals {
		if len(n) < 2 {
			return nil, ErrBadFrame
		}
		body := unescape(n[1:])
		if len(body) == 0 || body[len(body)-1] != trailer {
			return nil, ErrBadFrame
		}
		out = append(out, startCode...)
		out = append(out, n[0])
		var (
			rk  *ringKey
			kid uint32
			ctr uint64
			err error
		)
		out, rk, kid, ctr, err = r.openPart(out, n[:1], body[:len(body)-1], true, checkOwner, origins)
		if err != nil {
			return nil, err
		}
		commits = append(commits, nalCommit{rk: rk, kid: kid, ctr: ctr})
	}
	if !commitVideoReplay(commits) {
		return nil, ErrReplay
	}
	return out, nil
}

// commitVideoReplay atomically records all NAL counters of an authenticated
// access unit, returning false without mutating any window on replay.
func commitVideoReplay(commits []nalCommit) bool {
	if len(commits) == 0 {
		return true
	}
	first := commits[0].rk
	sameKey := true
	for _, c := range commits[1:] {
		if c.rk != first {
			sameKey = false
			break
		}
	}
	if sameKey {
		var ctrBuf [8]uint64
		ctrs := ctrBuf[:0]
		for _, c := range commits {
			ctrs = append(ctrs, c.ctr)
		}
		first.mu.Lock()
		ok := first.videoWin.acceptBatch(ctrs)
		first.mu.Unlock()
		return ok
	}
	// Multi-KID access unit: group by key and lock in ascending KID order.
	type keyGroup struct {
		rk   *ringKey
		kid  uint32
		ctrs []uint64
	}
	var groups []keyGroup
	for _, c := range commits {
		found := false
		for i := range groups {
			if groups[i].rk == c.rk {
				groups[i].ctrs = append(groups[i].ctrs, c.ctr)
				found = true
				break
			}
		}
		if !found {
			groups = append(groups, keyGroup{rk: c.rk, kid: c.kid, ctrs: []uint64{c.ctr}})
		}
	}
	slices.SortFunc(groups, func(a, b keyGroup) int {
		if a.kid < b.kid {
			return -1
		}
		if a.kid > b.kid {
			return 1
		}
		return 0
	})
	for i := range groups {
		groups[i].rk.mu.Lock()
		defer groups[i].rk.mu.Unlock()
	}
	for i := range groups {
		if !groups[i].rk.videoWin.canAcceptBatch(groups[i].ctrs) {
			return false
		}
	}
	for i := range groups {
		for _, ctr := range groups[i].ctrs {
			groups[i].rk.videoWin.accept(ctr)
		}
	}
	return true
}

// splitNALs returns the NAL units of an Annex B stream (3- or 4-byte start
// codes), without their start codes.
func splitNALs(b []byte) [][]byte {
	var out [][]byte
	i := bytes.Index(b, sc3)
	for i >= 0 {
		start := i + 3
		j := bytes.Index(b[start:], sc3)
		if j < 0 {
			return append(out, b[start:])
		}
		end := start + j
		if end > start && b[end-1] == 0 { // 4-byte start code
			end--
		}
		out = append(out, b[start:end])
		i = start + j
	}
	return out
}

var sc3 = []byte{0, 0, 1}

// escape appends p to dst with emulation prevention: a 0x03 after any two
// zero bytes that are followed by a byte <= 3.
func escape(dst, p []byte) []byte {
	for {
		i := bytes.Index(p, zz)
		if i < 0 || i+2 >= len(p) {
			return append(dst, p...)
		}
		dst = append(dst, p[:i+2]...)
		p = p[i+2:]
		if p[0] <= 3 {
			dst = append(dst, 3)
		}
	}
}

// unescape removes emulation prevention bytes.
func unescape(p []byte) []byte {
	if bytes.Index(p, zz3) < 0 {
		return p
	}
	out := make([]byte, 0, len(p))
	for {
		i := bytes.Index(p, zz3)
		if i < 0 {
			return append(out, p...)
		}
		out = append(out, p[:i+2]...)
		p = p[i+3:]
	}
}

var (
	zz  = []byte{0, 0}
	zz3 = []byte{0, 0, 3}
)
