package rtc

import (
	"context"
	"slices"
	"sync"
	"time"

	"blite/internal/sigclient"
)

// Upload speed tests while we volunteer as relay: the server measures our
// upload (so the planner can give us more members than the default) when we
// join the queue, again every speedRetest while we stay in it, and after a
// reconnect (often a network change). The server allows one test per
// speedMinGap.
const (
	speedRetest = 30 * time.Minute
	speedMinGap = 10 * time.Minute
)

type speedState struct {
	mu     sync.Mutex
	queued bool      // we were in the relay queue at the last check
	next   time.Time // when to ask next while queued
	asked  time.Time // when we last asked
	kbps   int       // the last result (0 = none)
}

// inQueue reports whether we volunteer (relaying or standing by).
func (m *Mesh) inQueue() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.plan.Queue, m.me())
}

// maybeSpeedTest asks the server for a speed test when one is due. It runs
// from capsLoop.
func (m *Mesh) maybeSpeedTest(now time.Time) {
	if !m.opt.SpeedTest {
		return
	}
	in := m.inQueue()
	st := &m.speed
	st.mu.Lock()
	if !in {
		st.queued = false
		st.mu.Unlock()
		return
	}
	if !st.queued {
		st.queued = true
		st.next = st.earliest(now)
	}
	due := !now.Before(st.next)
	if due {
		st.asked, st.next = now, now.Add(speedRetest)
	}
	st.mu.Unlock()
	if due {
		if err := m.sig.RequestSpeedTest(); err != nil {
			m.opt.Log.Warn("asking for a speed test", "err", err)
		}
	}
}

// earliest is the soonest the server takes another test from us.
func (st *speedState) earliest(now time.Time) time.Time {
	if st.asked.IsZero() {
		return now
	}
	if t := st.asked.Add(speedMinGap); t.After(now) {
		return t
	}
	return now
}

// speedTestSoon brings the next test forward as far as the server allows
// (after a reconnect).
func (m *Mesh) speedTestSoon(now time.Time) {
	m.speed.mu.Lock()
	if t := m.speed.earliest(now); t.Before(m.speed.next) {
		m.speed.next = t
	}
	m.speed.mu.Unlock()
}

// runSpeedTest uploads with the token the server granted.
func (m *Mesh) runSpeedTest(token string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-m.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	kbps, err := m.sig.SpeedTest(ctx, token, sigclient.SpeedTestTime)
	if err != nil {
		m.opt.Log.Warn("speed test", "err", err)
		return
	}
	m.opt.Log.Info("speed test", "upKbps", kbps)
	m.speed.mu.Lock()
	m.speed.kbps = kbps
	m.speed.mu.Unlock()
	if m.opt.OnTopology != nil {
		m.opt.OnTopology()
	}
}

// SpeedTestKbps is our upload as the server last measured it (0 = not
// tested).
func (m *Mesh) SpeedTestKbps() int {
	m.speed.mu.Lock()
	defer m.speed.mu.Unlock()
	return m.speed.kbps
}
