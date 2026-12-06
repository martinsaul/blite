package media

import (
	"errors"
	"fmt"
	"time"

	"blite/internal/gst"
	"blite/internal/vhash"
)

// Fingerprints (vhash) of the video a share sends and a player decodes, so
// a viewer can tell whether a relay passed it on unaltered.
const (
	sourcePrintRate = 4 // a second, of what we send: frames between miss nothing
	viewPrintRate   = 1 // a second, of what we decode
)

// printBranch fingerprints frames off tee, at most rate a second, as GRAY8
// in the appsink prints. The rate limit comes first, so the conversion
// costs nothing for the frames in between.
func printBranch(tee string, rate int) string {
	return fmt.Sprintf("%s. ! queue max-size-buffers=1 leaky=downstream ! videorate drop-only=true max-rate=%d ! "+
		"videoconvert ! video/x-raw,format=GRAY8 ! "+
		"appsink name=prints sync=false async=false max-buffers=1 drop=true enable-last-sample=false", tee, rate)
}

// SetOnPrint has f told the fingerprint of each frame the pipeline's print
// branch samples (nil: nobody).
func (p *Pipeline) SetOnPrint(f func(hash uint64)) {
	if f == nil {
		p.onPrint.Store(nil)
		return
	}
	p.onPrint.Store(&f)
}

// goPrints fingerprints what the appsink prints gets. Call before start.
func (p *Pipeline) goPrints() error {
	sink, err := p.element("prints")
	if err != nil {
		return err
	}
	p.goLoop(func() bool {
		s, err := sink.PullSample(100 * time.Millisecond)
		switch {
		case errors.Is(err, gst.ErrTimeout):
			return true
		case err != nil:
			return false
		}
		y, w, h, stride, ok := s.Luma()
		s.Free()
		if f := p.onPrint.Load(); ok && f != nil {
			(*f)(vhash.Luma(y, w, h, stride))
		}
		return true
	})
	return nil
}
