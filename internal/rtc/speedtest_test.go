package rtc

import (
	"testing"
	"time"
)

// A reconnect brings the next speed test forward, but never sooner than
// the server takes one.
func TestSpeedTestSoon(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := &Mesh{}
	m.speed.next = now.Add(speedRetest)
	m.speedTestSoon(now)
	if !m.speed.next.Equal(now) {
		t.Fatalf("never tested: next in %v", m.speed.next.Sub(now))
	}
	m.speed.asked, m.speed.next = now, now.Add(speedRetest)
	m.speedTestSoon(now.Add(time.Minute))
	if want := now.Add(speedMinGap); !m.speed.next.Equal(want) {
		t.Fatalf("next in %v, want %v", m.speed.next.Sub(now), speedMinGap)
	}
	m.speedTestSoon(now.Add(time.Hour))
	if !m.speed.next.Equal(now.Add(speedMinGap)) {
		t.Fatal("a later reconnect pushed the test back")
	}
}
