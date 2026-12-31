package linkshare

import (
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/transcode"
)

// What an outpost should keep, worked out from what each of the household wants and
// how much room there is. Nothing here reads or changes anything.

// Reasons why a title that somebody wants isn't kept.
const (
	leftNoRoom = "no_room"
	// leftTooBig: more than a quarter of the space, and nobody pinned it.
	leftTooBig = "too_big"
)

// version is one version of a title: a file, or the parts of a film in several.
type version struct {
	files []media.File
	size  int64
}

// candidate is a title that somebody wants, with its versions, the best first.
type candidate struct {
	item     uuid.UUID
	versions []version
}

// choice is a title to keep.
type choice struct {
	item   uuid.UUID
	files  []uuid.UUID
	size   int64
	why    string
	pinned bool
}

type leftOut struct {
	item   uuid.UUID
	size   int64
	reason string
	pinned bool
}

// planned is what to keep, the most important first, and what there is no room for.
type planned struct {
	keep []choice
	left []leftOut
	in   map[uuid.UUID]int // place in keep
}

// versionsOf groups the files of a title, which are in the order of quality.
func versionsOf(files []media.File) []version {
	var out []version
	done := map[uuid.UUID]bool{}
	for _, f := range files {
		if done[f.ID] {
			continue
		}
		v := version{files: []media.File{f}}
		if parts := media.Stack(files, f); parts != nil {
			v.files = parts
		}
		for _, p := range v.files {
			done[p.ID] = true
			v.size += p.FileSize
		}
		out = append(out, v)
	}
	return out
}

// plays reports whether a version plays from this outpost on a device without its main
// server: as it is, repackaged, or converted fast enough.
func (v version) plays(caps transcode.ClientCapabilities, converts func(media.File) bool) bool {
	f := v.files[0]
	d := transcode.Decide(f, caps, transcode.ServerCaps{})
	if len(v.files) > 1 {
		d = transcode.ForStack(d, f)
	}
	switch d {
	case transcode.DecisionDirectPlay, transcode.DecisionDirectStream:
		return true
	case transcode.DecisionTranscode:
		return converts(f)
	case transcode.DecisionUnsupported, transcode.DecisionDamaged:
	}
	return false
}

// pick chooses the version to keep: the best of those that the most devices of the home
// can play. One that is there already is better than another that is just as good.
func (c candidate) pick(devices []transcode.ClientCapabilities, converts func(media.File) bool, has map[uuid.UUID]bool, most int64) (version, bool) {
	best, score := -1, -1
	for i, v := range c.versions {
		if most > 0 && v.size > most {
			continue
		}
		n := 0
		for _, d := range devices {
			if v.plays(d, converts) {
				n += 2
			}
		}
		if !slices.ContainsFunc(v.files, func(f media.File) bool { return !has[f.ID] }) {
			n++
		}
		if n > score {
			best, score = i, n
		}
	}
	if best < 0 {
		return version{}, false
	}
	return c.versions[best], true
}

// want is one line of somebody's list.
type want struct {
	item uuid.UUID
	why  string
}

// decide fills the room by turns: everybody's first title, then everybody's second, and
// so on. So a long list doesn't crowd out the others. What is pinned comes before
// everything else, and what is pinned and here already before other pins: a new one never
// pushes out an old one.
//
// has are the files that are here, or have begun to be.
func decide(lists [][]want, titles map[uuid.UUID]candidate, devices []transcode.ClientCapabilities, converts func(media.File) bool, has map[uuid.UUID]bool, room int64) planned {
	out := planned{in: map[uuid.UUID]int{}}
	left := map[uuid.UUID]bool{}
	used := int64(0)
	begun := func(item uuid.UUID) bool {
		return slices.ContainsFunc(titles[item].versions, func(v version) bool {
			return slices.ContainsFunc(v.files, func(f media.File) bool { return has[f.ID] })
		})
	}
	for _, round := range []struct{ pins, here bool }{{true, true}, {true, false}, {false, false}} {
		pins := round.pins
		var turns [][]want
		for _, l := range lists {
			turns = append(turns, slices.DeleteFunc(slices.Clone(l), func(w want) bool {
				return (w.why == WhyPinned) != pins || pins && begun(w.item) != round.here
			}))
		}
		for place := 0; ; place++ {
			more := false
			for _, l := range turns {
				if place >= len(l) {
					continue
				}
				more = true
				w := l[place]
				c, known := titles[w.item]
				if _, in := out.in[w.item]; in || left[w.item] || !known || len(c.versions) == 0 {
					continue
				}
				most := room / 4
				if pins {
					most = 0
				}
				v, ok := c.pick(devices, converts, has, max(most, boolTo[int64](!pins)))
				switch {
				case !ok:
					left[w.item] = true
					out.left = append(out.left, leftOut{w.item, c.versions[0].size, leftTooBig, false})
				case v.size > room-used:
					left[w.item] = true
					out.left = append(out.left, leftOut{w.item, v.size, leftNoRoom, pins})
				default:
					ch := choice{item: w.item, size: v.size, why: w.why, pinned: pins}
					for _, f := range v.files {
						ch.files = append(ch.files, f.ID)
					}
					out.in[w.item] = len(out.keep)
					out.keep = append(out.keep, ch)
					used += v.size
				}
			}
			if !more {
				break
			}
		}
	}
	return out
}

func boolTo[T int | int64](b bool) T {
	if b {
		return 1
	}
	return 0
}

// leftPin reports whether a title is pinned, and there is no room for it.
func (p planned) leftPin(item uuid.UUID) bool {
	return slices.ContainsFunc(p.left, func(l leftOut) bool { return l.item == item && l.pinned })
}
