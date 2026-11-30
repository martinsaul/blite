package e2ee

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// au builds an Annex B access unit from NALs, mixing 3- and 4-byte start
// codes as encoders do.
func au(nals ...[]byte) []byte {
	var b []byte
	for i, n := range nals {
		if i == 0 {
			b = append(b, 0, 0, 0, 1)
		} else {
			b = append(b, 0, 0, 1)
		}
		b = append(b, n...)
	}
	return b
}

func normalize(b []byte) []byte { // to 4-byte start codes, as DecryptVideo returns
	var out []byte
	for _, n := range splitNALs(b) {
		out = append(append(out, startCode...), n...)
	}
	return out
}

func TestVideoRoundTrip(t *testing.T) {
	sk := NewSenderKey()
	ring := NewKeyring()
	ring.Add(sk.KID, sk.Key)
	big := make([]byte, 50000)
	rand.Read(big)
	// Payloads full of zero runs force emulation prevention in the
	// plaintext and, by chance, in the ciphertext.
	zeros := bytes.Repeat([]byte{0, 0, 0, 1, 0, 0, 3, 0, 0, 2}, 300)
	for _, in := range [][]byte{
		au([]byte{0x67, 0x42, 0xe0, 0x1f}, []byte{0x68, 0xce, 0x3c, 0x80}, append([]byte{0x65}, big...)),
		au(append([]byte{0x41}, zeros...)),
		au([]byte{0x09, 0xf0}),
	} {
		enc := sk.EncryptVideo(in)
		// No start code inside a NAL body: exactly one 00 00 01 per NAL.
		if got, want := bytes.Count(enc, []byte{0, 0, 1}), len(splitNALs(in)); got != want {
			t.Fatalf("%d start codes for %d NALs", got, want)
		}
		if got, want := len(splitNALs(enc)), len(splitNALs(in)); got != want {
			t.Fatalf("NAL count %d, want %d", got, want)
		}
		for i, n := range splitNALs(enc) { // header bytes in clear
			if n[0] != splitNALs(in)[i][0] {
				t.Fatalf("NAL %d header %x, want %x", i, n[0], splitNALs(in)[i][0])
			}
		}
		out, err := ring.DecryptVideo(enc)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out, normalize(in)) {
			t.Fatalf("round trip differs (%d vs %d bytes)", len(out), len(normalize(in)))
		}
		if kid, ok := FrameKID(enc, true); !ok || kid != sk.KID {
			t.Fatalf("FrameKID = %x, %v", kid, ok)
		}
	}
}

func TestVideoTamper(t *testing.T) {
	sk := NewSenderKey()
	ring := NewKeyring()
	ring.Add(sk.KID, sk.Key)
	enc := sk.EncryptVideo(au([]byte{0x41, 1, 2, 3, 4, 5}))
	// A relay changing the NAL type (here: making it look like an IDR).
	bad := bytes.Clone(enc)
	bad[4] = 0x65
	if _, err := ring.DecryptVideo(bad); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("changed header: %v", err)
	}
	bad = bytes.Clone(enc)
	bad[len(bad)-5] ^= 1
	if _, err := ring.DecryptVideo(bad); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("flipped bit: %v", err)
	}
	other := NewKeyring()
	if _, err := other.DecryptVideo(enc); !errors.Is(err, ErrNoKey) {
		t.Fatalf("without key: %v", err)
	}
}

func TestAudioAndNonces(t *testing.T) {
	sk := NewSenderKey()
	ring := NewKeyring()
	ring.Add(sk.KID, sk.Key)
	in := []byte("opus frame")
	a, b := sk.EncryptAudio(in), sk.EncryptAudio(in)
	if bytes.Equal(a, b) {
		t.Fatal("same ciphertext twice: nonce reused")
	}
	for _, c := range [][]byte{a, b} {
		if out, err := ring.DecryptAudio(c); err != nil || !bytes.Equal(out, in) {
			t.Fatalf("audio: %q %v", out, err)
		}
	}
	if kid, _ := FrameKID(a, false); kid != sk.KID {
		t.Fatal("audio kid")
	}
}

func TestRetire(t *testing.T) {
	sk := NewSenderKey()
	ring := NewKeyring()
	ring.Add(sk.KID, sk.Key)
	enc1 := sk.EncryptAudio([]byte("x"))
	enc2 := sk.EncryptAudio([]byte("y"))
	ring.Retire(sk.KID, 30*time.Millisecond)
	if _, err := ring.DecryptAudio(enc1); err != nil {
		t.Fatal("retired key unusable during grace")
	}
	time.Sleep(40 * time.Millisecond)
	if _, err := ring.DecryptAudio(enc2); !errors.Is(err, ErrNoKey) {
		t.Fatalf("after grace: %v", err)
	}
	// Retiring with zero grace drops the entry immediately (freeing replay state).
	sk2 := NewSenderKey()
	ring.AddFor("alice", sk2.KID, sk2.Key)
	ring.Retire(sk2.KID, 0)
	ring.mu.RLock()
	n := len(ring.keys)
	ring.mu.RUnlock()
	if n != 0 {
		t.Fatalf("ring still holds %d keys after retire/sweep, want 0", n)
	}
}

func TestOriginBinding(t *testing.T) {
	skA := NewSenderKey()
	skB := NewSenderKey()
	skUnowned := NewSenderKey()
	ring := NewKeyring()
	ring.AddFor("alice", skA.KID, skA.Key)
	ring.AddFor("bob", skB.KID, skB.Key)
	ring.Add(skUnowned.KID, skUnowned.Key)

	vA := skA.EncryptVideo(au([]byte{0x41, 1, 2, 3, 4}))
	aA := skA.EncryptAudio([]byte("alice audio"))

	// Rejected for wrong or empty origin without consuming the replay counter.
	if _, err := ring.DecryptVideoFrom("bob", vA); !errors.Is(err, ErrWrongSender) {
		t.Fatalf("video wrong sender: %v, want ErrWrongSender", err)
	}
	if _, err := ring.DecryptVideoFrom("", vA); !errors.Is(err, ErrWrongSender) {
		t.Fatalf("video empty sender: %v, want ErrWrongSender", err)
	}
	if _, err := ring.DecryptAudioFrom("bob", aA); !errors.Is(err, ErrWrongSender) {
		t.Fatalf("audio wrong sender: %v, want ErrWrongSender", err)
	}
	if _, err := ring.DecryptAudioFrom("", aA); !errors.Is(err, ErrWrongSender) {
		t.Fatalf("audio empty sender: %v, want ErrWrongSender", err)
	}
	if _, err := ring.DecryptVideoFromAny(vA, "bob", "carol"); !errors.Is(err, ErrWrongSender) {
		t.Fatalf("video wrong sender set: %v, want ErrWrongSender", err)
	}

	// Still accepted for the real owner.
	if _, err := ring.DecryptVideoFrom("alice", vA); err != nil {
		t.Fatalf("video right sender: %v", err)
	}
	if _, err := ring.DecryptAudioFrom("alice", aA); err != nil {
		t.Fatalf("audio right sender: %v", err)
	}

	// DecryptVideoFromAny accepts any listed owner.
	vB := skB.EncryptVideo(au([]byte{0x41, 5, 6, 7}))
	if _, err := ring.DecryptVideoFromAny(vB, "alice", "bob"); err != nil {
		t.Fatalf("video from any: %v", err)
	}

	// Unowned key cannot satisfy a sender-bound decrypt.
	if _, err := ring.DecryptAudioFrom("alice", skUnowned.EncryptAudio([]byte("u"))); !errors.Is(err, ErrWrongSender) {
		t.Fatalf("unowned key: %v, want ErrWrongSender", err)
	}
}

func TestReplayAudio(t *testing.T) {
	sk := NewSenderKey()
	ring := NewKeyring()
	ring.AddFor("alice", sk.KID, sk.Key)

	// Seal frames with counters 1..audioReplayWindow+5.
	frames := make([][]byte, audioReplayWindow+5)
	for i := range frames {
		frames[i] = sk.EncryptAudio([]byte{byte(i), byte(i >> 8)})
	}

	// Accept counter 10; exact replay rejected.
	if _, err := ring.DecryptAudioFrom("alice", frames[9]); err != nil {
		t.Fatalf("ctr 10: %v", err)
	}
	if _, err := ring.DecryptAudioFrom("alice", frames[9]); !errors.Is(err, ErrReplay) {
		t.Fatalf("replay ctr 10: %v, want ErrReplay", err)
	}

	// Re-installing the exact same key must not reset the replay window.
	ring.AddFor("alice", sk.KID, sk.Key)
	if _, err := ring.DecryptAudioFrom("alice", frames[9]); !errors.Is(err, ErrReplay) {
		t.Fatalf("replay after key re-add: %v, want ErrReplay", err)
	}

	// Bad tag on a high counter must not advance the window.
	bad := bytes.Clone(frames[len(frames)-1])
	bad[len(bad)-1] ^= 0xff
	if _, err := ring.DecryptAudioFrom("alice", bad); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("bad tag: %v, want ErrBadFrame", err)
	}
	// Counter 1 is still within window (max is still 10).
	if _, err := ring.DecryptAudioFrom("alice", frames[0]); err != nil {
		t.Fatalf("ctr 1 after bad tag on high ctr: %v", err)
	}

	// Advance max to audioReplayWindow + 2 (index audioReplayWindow + 1).
	hi := audioReplayWindow + 2
	if _, err := ring.DecryptAudioFrom("alice", frames[hi-1]); err != nil {
		t.Fatalf("ctr %d: %v", hi, err)
	}
	// Oldest counter still inside window: hi - (audioReplayWindow - 1) = 3 (index 2).
	if _, err := ring.DecryptAudioFrom("alice", frames[2]); err != nil {
		t.Fatalf("oldest in-window ctr 3: %v", err)
	}
	if _, err := ring.DecryptAudioFrom("alice", frames[2]); !errors.Is(err, ErrReplay) {
		t.Fatalf("replay ctr 3: %v, want ErrReplay", err)
	}
	// Counter 2 (index 1) is hi - audioReplayWindow -> too old.
	if _, err := ring.DecryptAudioFrom("alice", frames[1]); !errors.Is(err, ErrReplay) {
		t.Fatalf("too-old ctr 2: %v, want ErrReplay", err)
	}
}

func TestReplayVideo(t *testing.T) {
	sk := NewSenderKey()
	ring := NewKeyring()
	ring.AddFor("alice", sk.KID, sk.Key)

	// Multi-NAL access unit (like a 4K sliced keyframe with 40 NALs).
	nals := make([][]byte, 40)
	nals[0] = []byte{0x67, 0x42, 0xe0, 0x1f}
	nals[1] = []byte{0x68, 0xce, 0x3c, 0x80}
	for i := 2; i < len(nals); i++ {
		nals[i] = []byte{0x65, byte(i), 1, 2, 3, 4}
	}
	kf := sk.EncryptVideo(au(nals...)) // counters 1..40

	// Seal many single-NAL frames past the window boundary.
	pFrames := make([][]byte, videoReplayWindow+10)
	for i := range pFrames {
		pFrames[i] = sk.EncryptVideo(au([]byte{0x41, byte(i), byte(i >> 8)})) // counter 41+i
	}

	// A multi-NAL AU whose second NAL has a bad tag must not consume NAL 1's counter.
	n1 := sk.EncryptVideo(au([]byte{0x41, 0xaa, 0xbb}))
	n2 := sk.EncryptVideo(au([]byte{0x41, 0xcc, 0xdd}))
	badN2 := bytes.Clone(n2)
	badN2[len(badN2)-3] ^= 0xff
	mixedBad := append(bytes.Clone(n1), badN2...)
	if _, err := ring.DecryptVideoFrom("alice", mixedBad); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("partial bad AU: %v, want ErrBadFrame", err)
	}
	// Duplicate valid NAL inside the same AU is rejected without consuming it.
	dupAU := append(bytes.Clone(n1), n1...)
	if _, err := ring.DecryptVideoFrom("alice", dupAU); !errors.Is(err, ErrReplay) {
		t.Fatalf("duplicate NAL in one AU: %v, want ErrReplay", err)
	}

	// Bad tag on a very high counter must not advance the window.
	badHi := bytes.Clone(pFrames[len(pFrames)-1])
	badHi[len(badHi)-3] ^= 1
	if _, err := ring.DecryptVideoFrom("alice", badHi); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("bad high video frame: %v, want ErrBadFrame", err)
	}

	// Accept a middle frame first, then accept the earlier 40-NAL keyframe out of order.
	if _, err := ring.DecryptVideoFrom("alice", pFrames[500]); err != nil {
		t.Fatalf("middle frame: %v", err)
	}
	if _, err := ring.DecryptVideoFrom("alice", kf); err != nil {
		t.Fatalf("out-of-order 40-NAL keyframe: %v", err)
	}
	// Replaying the keyframe fails.
	if _, err := ring.DecryptVideoFrom("alice", kf); !errors.Is(err, ErrReplay) {
		t.Fatalf("replayed keyframe: %v, want ErrReplay", err)
	}
	// Valid n1 (earlier failed as part of mixedBad and dupAU) still decrypts once.
	if _, err := ring.DecryptVideoFrom("alice", n1); err != nil {
		t.Fatalf("n1 after failed AUs: %v", err)
	}
	if _, err := ring.DecryptVideoFrom("alice", n1); !errors.Is(err, ErrReplay) {
		t.Fatalf("replayed n1: %v, want ErrReplay", err)
	}

	// Now pFrames[0] (counter 41) is older than window (n1 advanced max past 40 + videoReplayWindow + 10).
	if _, err := ring.DecryptVideoFrom("alice", pFrames[0]); !errors.Is(err, ErrReplay) {
		t.Fatalf("too-old video frame: %v, want ErrReplay", err)
	}

	// Audio and video windows are independent per KID: audio at low counter still works
	// even after video advanced past videoReplayWindow.
	sk2 := NewSenderKey()
	ring.AddFor("bob", sk2.KID, sk2.Key)
	earlyAudio := sk2.EncryptAudio([]byte("early"))
	for range videoReplayWindow + 10 {
		if _, err := ring.DecryptVideoFrom("bob", sk2.EncryptVideo(au([]byte{0x41, 1, 2, 3}))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ring.DecryptAudioFrom("bob", earlyAudio); err != nil {
		t.Fatalf("early audio after many video frames: %v", err)
	}
}

func TestReplayConcurrent(t *testing.T) {
	sk := NewSenderKey()
	ring := NewKeyring()
	ring.AddFor("alice", sk.KID, sk.Key)

	frame := sk.EncryptAudio([]byte("once"))
	var okCount atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := ring.DecryptAudioFrom("alice", frame); err == nil {
				okCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := okCount.Load(); got != 1 {
		t.Fatalf("concurrent identical frame accepted %d times, want 1", got)
	}
}

func TestExchange(t *testing.T) {
	_, alicePriv, _ := ed25519.GenerateKey(rand.Reader)
	alicePub := base64.StdEncoding.EncodeToString(alicePriv.Public().(ed25519.PublicKey))
	a, b, eve := NewExchange(), NewExchange(), NewExchange()

	sig := SignExchange(alicePriv, "ROOM1", a.Public())
	if !VerifyExchange(alicePub, "ROOM1", a.Public(), sig) {
		t.Fatal("valid exchange key rejected")
	}
	if VerifyExchange(alicePub, "ROOM2", a.Public(), sig) || VerifyExchange(alicePub, "ROOM1", eve.Public(), sig) {
		t.Fatal("signature accepted for another room or key")
	}

	sk := NewSenderKey()
	sealed, err := a.SealKey(b.Public(), sk)
	if err != nil {
		t.Fatal(err)
	}
	kid, key, err := b.OpenKey(a.Public(), sealed)
	if err != nil || kid != sk.KID || key != sk.Key {
		t.Fatalf("open: %x %v", kid, err)
	}
	if _, _, err := eve.OpenKey(a.Public(), sealed); err == nil {
		t.Fatal("a third party opened the key")
	}
	if _, _, err := b.OpenKey(eve.Public(), sealed); err == nil {
		t.Fatal("opened with the wrong sender")
	}
}

func BenchmarkVideo1080pFrame(b *testing.B) {
	sk := NewSenderKey()
	ring := NewKeyring()
	ring.Add(sk.KID, sk.Key)
	p := make([]byte, 20000) // ~5 Mbit/s at 30 fps
	rand.Read(p)
	in := au(append([]byte{0x41}, p...))
	b.SetBytes(int64(len(in)))
	for b.Loop() {
		out, _ := ring.DecryptVideo(sk.EncryptVideo(in))
		_ = out
	}
}

// Keys are held per sender: bob announcing alice's key id (first or later)
// neither blocks nor replaces alice's key, and only opens bob's frames.
func TestKIDSquatting(t *testing.T) {
	skA := NewSenderKey()
	squat := newSenderKey(skA.KID, NewSenderKey().Key) // bob's key under alice's id
	ring := NewKeyring()
	ring.AddFor("bob", squat.KID, squat.Key) // bob got there first
	ring.AddFor("alice", skA.KID, skA.Key)
	if !ring.HasFor("alice", skA.KID) || !ring.HasFor("bob", skA.KID) {
		t.Fatal("both keys should be held")
	}
	vA := skA.EncryptVideo(au([]byte{0x41, 1, 2, 3}))
	if _, err := ring.DecryptVideoFrom("alice", vA); err != nil {
		t.Fatalf("alice's video under her own key: %v", err)
	}
	if _, err := ring.DecryptAudioFrom("alice", skA.EncryptAudio([]byte("a"))); err != nil {
		t.Fatalf("alice's audio under her own key: %v", err)
	}
	if _, err := ring.DecryptAudioFrom("alice", squat.EncryptAudio([]byte("b"))); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("bob's frame as alice: %v, want ErrBadFrame", err)
	}
	if _, err := ring.DecryptAudioFrom("bob", skA.EncryptAudio([]byte("a"))); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("alice's frame as bob: %v, want ErrBadFrame", err)
	}
	if _, err := ring.DecryptAudioFrom("bob", squat.EncryptAudio([]byte("b"))); err != nil {
		t.Fatalf("bob's frame as bob: %v", err)
	}
	// A transcoding relay holding the same id: either key opens its own frames.
	if _, err := ring.DecryptVideoFromAny(squat.EncryptVideo(au([]byte{0x41, 4})), "alice", "bob"); err != nil {
		t.Fatalf("bob's video from alice or bob: %v", err)
	}

	// Retiring bob's key leaves alice's alone.
	ring.RetireFor("bob", skA.KID, 0)
	if ring.HasFor("bob", skA.KID) || !ring.HasFor("alice", skA.KID) {
		t.Fatal("RetireFor touched another owner's key")
	}
	if _, err := ring.DecryptAudioFrom("bob", squat.EncryptAudio([]byte("b"))); !errors.Is(err, ErrWrongSender) {
		t.Fatalf("bob after retire: %v, want ErrWrongSender", err)
	}
}
