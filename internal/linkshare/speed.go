package linkshare

import (
	"encoding/json"
	"time"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// Speed is how fast an outpost converts video, as measured with a short clip: how many
// seconds of film in a second. A small box often can't do it fast enough, and then a
// title that would need it doesn't play from there.
type Speed struct {
	// HD is for 1080p without HDR, UHD for 4K with HDR, which has to be turned into
	// ordinary colours too. Both at 24 pictures a second. 0: it can't at all.
	HD  float64 `json:"hd"`
	UHD float64 `json:"uhd"`
	// Encoder is what did it.
	Encoder string `json:"encoder,omitempty"`
	// By is the version that measured it.
	By string    `json:"by,omitempty"`
	At time.Time `json:"at"`
}

// fastEnough leaves something for a second viewer's requests, and scenes that take longer.
const fastEnough = 1.2

func readSpeed(b []byte) Speed {
	var s Speed
	_ = json.Unmarshal(b, &s)
	return s
}

// Converts reports whether the picture of a file can be converted while somebody
// watches. Until it was measured, it is worth a try.
func (s Speed) Converts(f media.File) bool {
	if s.At.IsZero() {
		return true
	}
	speed := s.HD
	if deref(f.HDRType) != "" || deref(f.ResolutionW)*deref(f.ResolutionH) > 1920*1200 {
		speed = s.UHD
	}
	return speed*24/max(deref(f.FrameRate), 24) >= fastEnough
}
