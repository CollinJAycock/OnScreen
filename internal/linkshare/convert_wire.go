package linkshare

import (
	"errors"
	"math"
	"regexp"
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/transcode"
)

// Converting on the server that has the film (docs/federation-design.md, section 5): for a
// line that is too slow for the original, or an outpost that is too slow to convert it.
//
// The server where somebody watches decides everything, as it does for its own workers: how
// large the picture is, when to begin again after a jump, when to stop. The other one only
// does the job, like a worker would, and hands out the pieces. It takes nothing on trust:
// the job names files and numbers, and never a path or an argument.

const (
	// pathConvert: GET /{file} asks whether a file would be converted, POST begins, GET
	// /{name}/files/{part} fetches what was made, GET /{name}/head how far it is, and
	// DELETE /{name} ends it. The name is the reading side's.
	pathConvert = "/link/v1/convert"
	// pathSpeed sends ?bytes=, to see how fast they arrive: speedBytes at most.
	pathSpeed = "/link/v1/speed"

	speedBytes = 16 << 20
)

// Able is what a linked server can do with a film.
type Able struct {
	// Features are those of its workers (transcode.WorkerFeature*), and Codecs what they
	// encode besides H.264: "hevc", "av1".
	Features []string `json:"features"`
	Codecs   []string `json:"codecs"`
	// The largest it makes. 0: no limit.
	Width  int `json:"max_width"`
	Height int `json:"max_height"`
	Kbps   int `json:"max_kbps"`
}

// Has reports whether one of its workers has a feature.
func (a Able) Has(feature string) bool { return slices.Contains(a.Features, feature) }

// Encodes reports whether one of its workers encodes a codec.
func (a Able) Encodes(codec string) bool { return slices.Contains(a.Codecs, codec) }

// convertAsk is a job. What the film is like isn't in it: whoever has it knows better.
type convertAsk struct {
	Name string `json:"name"`
	// Films is one file, or all parts of a film in several.
	Films []uuid.UUID `json:"films"`
	// Start is where to begin, and Shift what is added to the times in what it makes, in
	// seconds.
	Start float64 `json:"start"`
	Shift float64 `json:"shift,omitempty"`

	Width  int                     `json:"width"`
	Height int                     `json:"height"`
	Kbps   int                     `json:"kbps"`
	HEVC   bool                    `json:"hevc,omitempty"`
	AV1    bool                    `json:"av1,omitempty"`
	FMP4   bool                    `json:"fmp4,omitempty"`
	TS     bool                    `json:"ts,omitempty"`
	Bits8  bool                    `json:"bits8,omitempty"`
	Limits *transcode.OutputLimits `json:"limits,omitempty"`

	Audio       string `json:"audio"` // aac, eac3, ac3 or copy
	Channels    int    `json:"channels"`
	AudioKbps   int    `json:"audio_kbps,omitempty"`
	AudioStream int    `json:"audio_stream"` // -1: the first
	Passthrough bool   `json:"passthrough,omitempty"`
	Night       bool   `json:"night,omitempty"`

	Rate float64                 `json:"rate,omitempty"` // how fast it is watched
	Burn *transcode.SubtitleBurn `json:"burn,omitempty"`
}

// convertReply says what is being made. The names of its files depend on it.
type convertReply struct {
	HEVC bool `json:"hevc"`
	AV1  bool `json:"av1"`
}

var (
	conversionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	conversionPart = regexp.MustCompile(`^(index\.m3u8|init\.mp4|seg[0-9]{5,9}\.(ts|m4s))$`)
	errBadAsk      = errors.New("linkshare: that isn't a job")
)

// maxParts is how many files a film can be in.
const maxParts = 20

// check refuses a job that no OnScreen server would send.
func (a *convertAsk) check() error {
	in := func(v, low, high int) bool { return v >= low && v <= high }
	seconds := func(v float64) bool { return !math.IsNaN(v) && v >= 0 && v < 1e6 }
	ok := conversionName.MatchString(a.Name) && in(len(a.Films), 1, maxParts) && seconds(a.Start) && seconds(a.Shift) &&
		in(a.Width, 16, 8192) && in(a.Height, 16, 8192) && in(a.Kbps, 50, 1_000_000) &&
		slices.Contains([]string{"aac", "eac3", "ac3", "copy"}, a.Audio) && in(a.Channels, 0, 8) && in(a.AudioKbps, 0, 2000) && in(a.AudioStream, -1, 200) &&
		a.Rate >= 0 && a.Rate <= transcode.MaxPlaybackRate
	if b := a.Burn; ok && b != nil {
		ok = in(b.StreamIndex, 0, 500) && b.OffsetMS >= -86_400_000 && b.OffsetMS <= 86_400_000 && in(b.CanvasWidth, 0, 8192) && in(b.CanvasHeight, 0, 8192)
	}
	if l := a.Limits; ok && l != nil {
		ok = slices.Contains([]string{"", "main", "baseline"}, l.H264Profile) && in(l.H264Level, 0, 100) && in(l.HEVCLevel, 0, 100) && in(l.AV1Level, 0, 100) &&
			l.FrameRate >= 0 && l.FrameRate <= 1000
	}
	if !ok {
		return errBadAsk
	}
	return nil
}
