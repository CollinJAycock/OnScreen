package linkshare

import (
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/transcode"
)

// What an outpost should keep, worked out from what was picked for it and how much room
// there is. Nothing here reads or changes anything.

// version is one version of a title: a file, or the parts of a film in several.
type version struct {
	files []media.File
	size  int64
}

// candidate is a title with its versions, the best first.
type candidate struct {
	item     uuid.UUID
	versions []version
}

// choice is a title to keep.
type choice struct {
	item  uuid.UUID
	files []uuid.UUID
	size  int64
}

// planned is what to keep, in the order in which it is copied, and what there is no room for.
type planned struct {
	keep []choice
	left []choice
	in   map[uuid.UUID]int // place in keep
	// picked are all of them, also those that aren't in the catalog right now.
	picked map[uuid.UUID]bool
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
func (c candidate) pick(devices []transcode.ClientCapabilities, converts func(media.File) bool, has map[uuid.UUID]bool) (version, bool) {
	best, score := -1, -1
	for i, v := range c.versions {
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

// decide fills the room with what was picked: first what is here already, or has begun to
// be, and then the rest in its order. So a new pick never pushes out an old one, and one that
// is too big leaves the room to others.
//
// has are the files that are here, or have begun to be.
func decide(picked []uuid.UUID, titles map[uuid.UUID]candidate, devices []transcode.ClientCapabilities, converts func(media.File) bool, has map[uuid.UUID]bool, room int64) planned {
	out := planned{in: map[uuid.UUID]int{}}
	used := int64(0)
	begun := func(c candidate) bool {
		return slices.ContainsFunc(c.versions, func(v version) bool {
			return slices.ContainsFunc(v.files, func(f media.File) bool { return has[f.ID] })
		})
	}
	for _, here := range []bool{true, false} {
		for _, item := range picked {
			c, known := titles[item]
			if _, in := out.in[item]; in || !known || begun(c) != here {
				continue
			}
			v, ok := c.pick(devices, converts, has)
			if !ok {
				continue
			}
			ch := choice{item: item, size: v.size}
			for _, f := range v.files {
				ch.files = append(ch.files, f.ID)
			}
			if v.size > room-used {
				out.left = append(out.left, ch)
				continue
			}
			out.in[item] = len(out.keep)
			out.keep = append(out.keep, ch)
			used += v.size
		}
	}
	return out
}

// noRoom reports whether a title is picked, and there is no room for it.
func (p planned) noRoom(item uuid.UUID) bool {
	return slices.ContainsFunc(p.left, func(c choice) bool { return c.item == item })
}
