// Package identity is Blite's device identity: a long-lived Ed25519 key that
// signs each call's DTLS fingerprints, so a malicious or compromised signaling
// server can't swap them and sit in the middle unnoticed. Peers trust a key on
// first use per display name and can compare a short safety code aloud.
package identity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"blite/internal/secret"
)

// Key is this device's identity.
type Key struct {
	Private ed25519.PrivateKey
}

// Public returns the base64 public key sent to peers as idKey.
func (k Key) Public() string {
	return base64.StdEncoding.EncodeToString(k.Private.Public().(ed25519.PublicKey))
}

// storeDir, when set, replaces the user's config dir (SetDir).
var storeDir struct {
	sync.Mutex
	d string
}

// SetDir keeps the identity key, known peers and display name in d instead
// of the user's config dir: on Android os.UserConfigDir fails, and the app
// passes its private files dir. Call before LoadOrCreate.
func SetDir(d string) {
	storeDir.Lock()
	storeDir.d = d
	storeDir.Unlock()
}

func dir() (string, error) {
	storeDir.Lock()
	sd := storeDir.d
	storeDir.Unlock()
	if sd != "" {
		return sd, nil
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "blite"), nil
}

// ErrWrongAccount means identity.key was protected with DPAPI on another
// computer or Windows account and cannot be opened here.
var ErrWrongAccount = errors.New("this identity key was protected on another computer or Windows account; restore it from a backup")

func encodeSeed(seed []byte) ([]byte, error) {
	if secret.Enabled {
		s, err := secret.Seal(seed)
		if err != nil {
			return nil, err
		}
		return []byte(s + "\n"), nil
	}
	return []byte(base64.StdEncoding.EncodeToString(seed) + "\n"), nil
}

func migrateKey(p string, seed []byte) error {
	sealed, err := secret.Seal(seed)
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(sealed+"\n"), 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	rb, err := os.ReadFile(tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	raw := strings.TrimSpace(string(rb))
	if !secret.Sealed(raw) {
		os.Remove(tmp)
		return errors.New("migrated key lacks dpapi prefix")
	}
	got, err := secret.Open(raw)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	defer clear(got)
	if !bytes.Equal(got, seed) {
		os.Remove(tmp)
		return errors.New("migrated key mismatch")
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// LoadOrCreate reads the key from the user's config dir (DPAPI-sealed on
// Windows, 0600 file elsewhere), creating it on first run.
func LoadOrCreate() (Key, error) {
	d, err := dir()
	if err != nil {
		return Key{}, err
	}
	p := filepath.Join(d, "identity.key")
	b, err := os.ReadFile(p)
	if err == nil {
		raw := strings.TrimSpace(string(b))
		if secret.Sealed(raw) {
			seed, err := secret.Open(raw)
			if err != nil {
				return Key{}, ErrWrongAccount
			}
			defer clear(seed)
			if len(seed) != ed25519.SeedSize {
				return Key{}, fmt.Errorf("corrupt identity key %s", p)
			}
			return Key{Private: ed25519.NewKeyFromSeed(seed)}, nil
		}
		seed, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || len(seed) != ed25519.SeedSize {
			return Key{}, fmt.Errorf("corrupt identity key %s", p)
		}
		defer clear(seed)
		if secret.Enabled {
			if err := migrateKey(p, seed); err != nil {
				slog.Warn("migrate identity key", "err", err)
			}
		}
		return Key{Private: ed25519.NewKeyFromSeed(seed)}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Key{}, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Key{}, err
	}
	if err := os.MkdirAll(d, 0o700); err != nil {
		return Key{}, err
	}
	enc, err := encodeSeed(priv.Seed())
	if err != nil {
		return Key{}, err
	}
	if err := os.WriteFile(p, enc, 0o600); err != nil {
		return Key{}, err
	}
	return Key{Private: priv}, nil
}

// Ephemeral returns a throwaway key (headless test peers).
func Ephemeral() Key {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	return Key{Private: priv}
}

// Fingerprints extracts the a=fingerprint values from an SDP, sorted.
func Fingerprints(sdp string) []string {
	var fps []string
	for _, line := range strings.Split(sdp, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "a=fingerprint:"); ok {
			fps = append(fps, strings.ToLower(v))
		}
	}
	sort.Strings(fps)
	return fps
}

func message(room, from, to string, fps []string) []byte {
	return []byte("blite-v0|" + room + "|" + from + "|" + to + "|" + strings.Join(fps, ","))
}

// SignSDP signs the fingerprints in sdp for one direction of one peer pair.
func (k Key) SignSDP(room, from, to, sdp string) []byte {
	return ed25519.Sign(k.Private, message(room, from, to, Fingerprints(sdp)))
}

// ErrBadSignature means the SDP's fingerprints weren't signed by the sender's
// key: someone in the middle (most likely the signaling server) changed them.
var ErrBadSignature = errors.New("DTLS fingerprint not signed by this peer's key")

// VerifySDP checks sig over sdp's fingerprints against the sender's idKey.
func VerifySDP(idKey, room, from, to, sdp string, sig []byte) error {
	pub, err := base64.StdEncoding.DecodeString(idKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("peer has no valid identity key")
	}
	fps := Fingerprints(sdp)
	if len(fps) == 0 {
		return errors.New("SDP has no DTLS fingerprint")
	}
	if !ed25519.Verify(pub, message(room, from, to, fps), sig) {
		return ErrBadSignature
	}
	return nil
}

// signed is what Sign signs: its prefix differs from message's, so no
// signature can pass for an SDP one (msg may be chosen by the server).
func signed(purpose string, msg []byte) []byte {
	return append([]byte("blite-sign-v1\x00"+purpose+"\x00"), msg...)
}

// Sign signs msg for purpose (which keeps a signature made for one use from
// being valid for another).
func (k Key) Sign(purpose string, msg []byte) []byte {
	return ed25519.Sign(k.Private, signed(purpose, msg))
}

// Verify checks a Sign signature against the base64 public key idKey.
func Verify(idKey, purpose string, msg, sig []byte) error {
	pub, err := base64.StdEncoding.DecodeString(idKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("no valid identity key")
	}
	if !ed25519.Verify(pub, signed(purpose, msg), sig) {
		return errors.New("bad signature")
	}
	return nil
}

// SafetyCode derives a code everyone in the room sees identically if nobody
// swapped keys: SHA-256 over the sorted idKeys, shown as 5 groups of 4 digits.
func SafetyCode(idKeys []string) string {
	ks := append([]string(nil), idKeys...)
	sort.Strings(ks)
	sum := sha256.Sum256([]byte("blite-safety-v0|" + strings.Join(ks, "|")))
	groups := make([]string, 5)
	for i := range groups {
		n := binary.BigEndian.Uint32(sum[i*4:]) % 10000
		groups[i] = fmt.Sprintf("%04d", n)
	}
	return strings.Join(groups, " ")
}

// maxKnown caps the trust-on-first-use store; the names seen least recently
// go first.
var maxKnown = 2000

// Known is the trust-on-first-use store: display name -> idKey.
type Known struct {
	mu   sync.Mutex
	path string
	m    map[string]string
	seen map[string]uint64 // name -> when last checked (a counter)
	now  uint64
}

// LoadKnown reads known_peers.json from the config dir (missing = empty).
func LoadKnown() *Known {
	k := &Known{m: map[string]string{}, seen: map[string]uint64{}}
	if d, err := dir(); err == nil {
		k.path = filepath.Join(d, "known_peers.json")
		if b, err := os.ReadFile(k.path); err == nil {
			k.load(b)
		}
	}
	k.evict()
	return k
}

// load reads the store's entries in file order, which save keeps from least
// to most recently seen.
func (k *Known) load(b []byte) {
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return
	}
	for d.More() {
		t, err := d.Token()
		name, ok := t.(string)
		if err != nil || !ok {
			return
		}
		var key string
		if err := d.Decode(&key); err != nil {
			return
		}
		k.now++
		k.m[name], k.seen[name] = key, k.now
	}
}

// evict drops the least recently seen names above maxKnown.
func (k *Known) evict() (dropped bool) {
	for len(k.m) > maxKnown {
		oldest, at := "", uint64(0)
		for n := range k.m {
			if s := k.seen[n]; oldest == "" || s < at {
				oldest, at = n, s
			}
		}
		delete(k.m, oldest)
		delete(k.seen, oldest)
		dropped = true
	}
	return dropped
}

// save writes the store as a JSON object, least recently seen first.
func (k *Known) save() {
	if k.path == "" {
		return
	}
	names := make([]string, 0, len(k.m))
	for n := range k.m {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return k.seen[names[i]] < k.seen[names[j]] })
	var buf bytes.Buffer
	buf.WriteString("{")
	for i, n := range names {
		if i > 0 {
			buf.WriteString(",")
		}
		name, _ := json.Marshal(n)
		key, _ := json.Marshal(k.m[n])
		fmt.Fprintf(&buf, "\n  %s: %s", name, key)
	}
	buf.WriteString("\n}")
	os.MkdirAll(filepath.Dir(k.path), 0o700)
	os.WriteFile(k.path, buf.Bytes(), 0o600)
}

// Check records name -> idKey on first sight and reports whether a previously
// seen name now has a different key. The file is only written for a new
// name; how recently known names were seen is saved along with it.
func (k *Known) Check(name, idKey string) (changed bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now++
	if old, ok := k.m[name]; ok {
		k.seen[name] = k.now
		return old != idKey
	}
	k.m[name], k.seen[name] = idKey, k.now
	k.evict()
	k.save()
	return false
}

// Tag is the 4 digits shown after a display name (name#1234), derived from
// the identity key, so nobody picks their own: two "Alice"s stay apart, and a
// name keeps its tag only with its key. "" for no key.
func Tag(idKey string) string {
	if idKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("blite-tag-v0|" + idKey))
	return fmt.Sprintf("%04d", binary.BigEndian.Uint32(sum[:4])%10000)
}

// Display is name#tag ("name" alone without a key).
func Display(name, idKey string) string {
	if t := Tag(idKey); t != "" {
		return name + "#" + t
	}
	return name
}

// CleanName makes a display name valid: trimmed, no '#' (reserved for the
// tag), no control, line break or text direction characters, at most 64
// bytes. "" if nothing is left.
func CleanName(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '#' || unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) || bidiControl(r) {
			return -1
		}
		return r
	}, s))
	for len(s) > 64 {
		_, n := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-n]
	}
	return s
}

// bidiControl reports whether r changes the direction of the text around it.
func bidiControl(r rune) bool {
	return r == '\u061c' || r == '\u200e' || r == '\u200f' ||
		(r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}

// LoadName returns the display name the user chose ("" = never set).
func LoadName() string {
	d, err := dir()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(d, "name.txt"))
	if err != nil {
		return ""
	}
	return CleanName(string(b))
}

// SaveName stores the user's display name.
func SaveName(name string) error {
	d, err := dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(d, "name.txt"), []byte(name+"\n"), 0o600)
}
