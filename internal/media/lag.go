package media

import (
	"fmt"
	"sync"
	"time"

	"blite/internal/gst"
)

// Received video waits in its appsrc while the decoder is busy, so a peer
// sending faster than we decode would grow that queue without end. Past
// videoLagMax queued bytes Push drops the access unit and says so: the
// caller then holds what follows until the next keyframe, so the picture
// resumes cleanly. Past videoQueueMax the appsrc itself drops the oldest
// (a backstop for a caller that keeps pushing).
const (
	videoLagMax   = 12 << 20
	videoQueueMax = 24 << 20
	lagLogEvery   = 10 * time.Second
)

// videoIn is the appsrc a received H.264 stream enters a decoder by.
var videoIn = fmt.Sprintf("appsrc name=in is-live=true format=time do-timestamp=true "+
	"max-bytes=%d leaky-type=downstream "+
	"caps=video/x-h264,stream-format=byte-stream,alignment=au", videoQueueMax)

// lagGuard drops access units while a decoder is too far behind, logging
// it at most every lagLogEvery.
type lagGuard struct {
	max   uint64
	what  string // the decoder, for the log
	mu    sync.Mutex
	drops int // since logAt
	logAt time.Time
}

// admit reports whether an access unit may join queued bytes waiting.
func (g *lagGuard) admit(queued uint64, now time.Time) bool {
	if queued <= g.max {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.drops++
	if now.Sub(g.logAt) >= lagLogEvery {
		Log.Warn("video: decoder behind, dropping until the next keyframe", "decoder", g.what, "queuedBytes", queued, "drops", g.drops)
		g.logAt, g.drops = now, 0
	}
	return false
}

// push hands au to src unless the decoder is too far behind; false if it
// was dropped.
func (g *lagGuard) push(src *gst.Element, au []byte) bool {
	if !g.admit(src.QueuedBytes(), time.Now()) {
		return false
	}
	return src.Push(au)
}
