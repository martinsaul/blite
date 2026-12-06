package sigclient

import (
	"context"
	crand "crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"blite/internal/proto"
)

// Upload speed test (relay volunteers): RequestSpeedTest asks the server
// for one, Event.SpeedTest carries its token, SpeedTest uploads and returns
// what the server measured.

const (
	// SpeedTestTime is how long SpeedTest uploads.
	SpeedTestTime = 4 * time.Second
	// speedTestMax stays under the server's cap on a test's bytes.
	speedTestMax = 60 << 20
)

// RequestSpeedTest asks the server for an upload speed test; a token comes
// back as Event.SpeedTest (only while we volunteer, and not too often).
func (c *Client) RequestSpeedTest() error {
	return c.send(proto.SpeedTest{T: proto.TSpeedTest})
}

// SpeedTest uploads random data to the server for dur with token and
// returns the upload the server measured, in kbit/s.
func (c *Client) SpeedTest(ctx context.Context, token string, dur time.Duration) (int, error) {
	u, err := speedTestURL(c.url)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, dur+15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, newTimedBody(dur, speedTestMax))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	hc := c.opt.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return 0, fmt.Errorf("speed test: %s %s", res.Status, strings.TrimSpace(string(msg)))
	}
	var r proto.SpeedTestResult
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<10)).Decode(&r); err != nil {
		return 0, err
	}
	return r.Kbps, nil
}

// speedTestURL is the server's speed test endpoint for a signaling URL.
func speedTestURL(server string) (string, error) {
	u, err := neturl.Parse(server)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	u.Path, u.RawQuery, u.Fragment = proto.SpeedTestPath, "", ""
	return u.String(), nil
}

// timedBody is random bytes for dur after the first read, at most max.
type timedBody struct {
	buf   []byte
	dur   time.Duration
	left  int64
	start time.Time
}

func newTimedBody(dur time.Duration, max int64) *timedBody {
	b := &timedBody{buf: make([]byte, 64<<10), dur: dur, left: max}
	crand.Read(b.buf)
	return b
}

func (b *timedBody) Read(p []byte) (int, error) {
	if b.start.IsZero() {
		b.start = time.Now()
	}
	if b.left <= 0 || time.Since(b.start) >= b.dur {
		return 0, io.EOF
	}
	n := copy(p[:min(int64(len(p)), b.left)], b.buf)
	b.left -= int64(n)
	return n, nil
}
