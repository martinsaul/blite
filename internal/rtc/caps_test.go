package rtc

import "testing"

// We report the measured upload; a limit only when it is lower.
func TestUpCaps(t *testing.T) {
	for _, c := range []struct {
		peak, limit, want int
		src               string
	}{
		{0, 0, 0, ""},
		{8000, 0, 8000, "passive"},
		{8000, 100_000, 8000, "passive"},
		{8000, 2000, 2000, "declared"},
		{0, 2000, 2000, "declared"},
	} {
		if n, src := upCaps(c.peak, c.limit); n != c.want || src != c.src {
			t.Errorf("upCaps(%d, %d) = %d %q, want %d %q", c.peak, c.limit, n, src, c.want, c.src)
		}
	}
}
