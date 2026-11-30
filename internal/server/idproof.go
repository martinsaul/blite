package server

import (
	"container/list"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"blite/internal/identity"
	"blite/internal/proto"
)

const (
	idProofWindow   = 5 * time.Minute
	idProofCacheMax = 10_000
)

type proofKey struct {
	idKey  string
	idTime int64
	room   string
}

type proofEntry struct {
	key proofKey
	exp int64 // unix seconds; expired once now > exp
}

// proofCache remembers verified (idKey, idTime, room) proofs until their
// validity window passes, bounded to max entries.
type proofCache struct {
	mu      sync.Mutex
	max     int
	entries map[proofKey]*list.Element
	order   list.List
}

func newProofCache(max int) *proofCache {
	if max <= 0 {
		max = idProofCacheMax
	}
	return &proofCache{max: max, entries: map[proofKey]*list.Element{}}
}

// Add records k until exp if it is not already live in the cache.
func (c *proofCache) Add(k proofKey, exp, now int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[k]; ok {
		if now <= el.Value.(proofEntry).exp {
			return false
		}
		c.order.Remove(el)
		delete(c.entries, k)
	}
	if len(c.entries) >= c.max {
		c.sweepLocked(now)
		for len(c.entries) >= c.max {
			front := c.order.Front()
			if front == nil {
				break
			}
			c.order.Remove(front)
			delete(c.entries, front.Value.(proofEntry).key)
		}
	}
	el := c.order.PushBack(proofEntry{key: k, exp: exp})
	c.entries[k] = el
	return true
}

// Delete removes k (used when a seat fails after the proof was recorded).
func (c *proofCache) Delete(k proofKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[k]; ok {
		c.order.Remove(el)
		delete(c.entries, k)
	}
}

// Sweep drops entries whose validity window has passed.
func (c *proofCache) Sweep(now int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked(now)
}

func (c *proofCache) sweepLocked(now int64) {
	for el := c.order.Front(); el != nil; {
		next := el.Next()
		e := el.Value.(proofEntry)
		if now > e.exp {
			c.order.Remove(el)
			delete(c.entries, e.key)
		}
		el = next
	}
}

// proofHosts returns the lowercased host strings accepted for an IDProof on
// this request: the request's Host header plus Config.PublicHosts, with
// default ports (:80, :443) also accepted without the port.
func proofHosts(reqHost string, publicHosts []string) []string {
	var out []string
	add := func(h string) {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			return
		}
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
		if host, port, err := net.SplitHostPort(h); err == nil && (port == "80" || port == "443") {
			if strings.Contains(host, ":") {
				host = "[" + host + "]"
			}
			if !slices.Contains(out, host) {
				out = append(out, host)
			}
		}
	}
	add(reqHost)
	for _, h := range publicHosts {
		add(h)
	}
	return out
}

func (s *Server) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// verifyIDProof checks a Create/Join identity proof. Absence of both idProof
// and idTime returns (false, ..., nil). Present-but-invalid proofs return
// (false, ..., err) with a static reason (never containing the key or sig).
func (s *Server) verifyIDProof(reqHost, op, roomCode, idKey, idProof string, idTime int64) (bool, proofKey, bool, error) {
	if idProof == "" && idTime == 0 {
		return false, proofKey{}, false, nil
	}
	if idKey == "" {
		return false, proofKey{}, false, errors.New("missing idKey")
	}
	if idProof == "" {
		return false, proofKey{}, false, errors.New("missing signature")
	}
	if len(idProof) > 128 {
		return false, proofKey{}, false, errors.New("bad signature encoding")
	}
	sig, err := base64.StdEncoding.DecodeString(idProof)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false, proofKey{}, false, errors.New("bad signature encoding")
	}
	now := s.nowTime().Unix()
	maxSkew := int64(idProofWindow / time.Second)
	if delta := now - idTime; delta < -maxSkew || delta > maxSkew {
		return false, proofKey{}, false, errors.New("stale timestamp")
	}
	hosts := proofHosts(reqHost, s.cfg.PublicHosts)
	if len(hosts) == 0 {
		return false, proofKey{}, false, errors.New("missing host")
	}
	var lastErr error
	matched := false
	for _, h := range hosts {
		msg := proto.IDProofMessage(h, op, roomCode, idTime, idKey)
		if err := identity.Verify(idKey, proto.IDProofPurpose, msg, sig); err == nil {
			matched = true
			break
		} else {
			lastErr = err
		}
	}
	if !matched {
		return false, proofKey{}, false, lastErr
	}
	k := proofKey{idKey: idKey, idTime: idTime, room: roomCode}
	if !s.proofs.Add(k, idTime+maxSkew, now) {
		return false, proofKey{}, false, errors.New("replayed proof")
	}
	return true, k, true, nil
}
