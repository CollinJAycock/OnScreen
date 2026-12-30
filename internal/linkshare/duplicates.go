package linkshare

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// sameID is one thing two copies of a title have in common.
type sameID struct {
	kind string // the title's
	from string
	id   string
	n    int64
}

// title is what a film, show or album is compared by.
type title struct {
	id     uuid.UUID
	kind   string
	ids    []sameID
	group  pgtype.UUID // MusicBrainz release group
	year   *int32
	labels []string
	strict int32
	tracks int32
}

func newTitle(t gen.ListOwnTopsRow) title {
	out := title{id: t.ID, kind: t.Type, group: t.MusicbrainzReleaseGroupID, year: t.Year, labels: t.Labels, strict: t.Strictness}
	number := func(from string, n *int32) {
		if n != nil {
			out.ids = append(out.ids, sameID{kind: t.Type, from: from, n: int64(*n)})
		}
	}
	if t.Type == "album" {
		for from, id := range map[string]pgtype.UUID{"group": t.MusicbrainzReleaseGroupID, "release": t.MusicbrainzReleaseID} {
			if id.Valid {
				out.ids = append(out.ids, sameID{kind: t.Type, from: from, id: string(id.Bytes[:])})
			}
		}
		if t.Name != 0 {
			out.ids = append(out.ids, sameID{kind: t.Type, from: "name", n: t.Name})
		}
		return out
	}
	number("tmdb", t.TmdbID)
	if t.ImdbID != nil {
		out.ids = append(out.ids, sameID{kind: t.Type, from: "imdb", id: *t.ImdbID})
	}
	if t.Type == "show" {
		number("tvdb", t.TvdbID)
		number("anilist", t.AnilistID)
	}
	return out
}

// replaces reports whether everyone who may see theirs can do with ours, which
// has an id in common.
func (ours title) replaces(theirs title, by sameID) bool {
	if by.from == "name" {
		if ours.group.Valid && theirs.group.Valid && ours.group != theirs.group {
			return false // an artist can have two albums of one name
		}
		if ours.year != nil && theirs.year != nil && *ours.year != *theirs.year {
			return false
		}
	}
	// A viewer's rating limit or labels could hide ours and not theirs.
	return ours.strict <= theirs.strict && ours.tracks >= theirs.tracks && sameSet(ours.labels, theirs.labels) &&
		(ours.kind != "album" || ours.tracks > 0)
}

func sameSet(a, b []string) bool {
	in := func(s []string) func(string) bool { return func(x string) bool { return !slices.Contains(s, x) } }
	return !slices.ContainsFunc(a, in(b)) && !slices.ContainsFunc(b, in(a))
}

// hideDuplicates hides the linked titles this server has itself, and shows them
// again when it no longer does. It returns how many changed.
//
//   - films: with the same id;
//   - shows: with the same id, if every episode the linked server has is here;
//   - albums: the same MusicBrainz release group or release, or the same artist
//     and title, with as many tracks;
//   - artists: if all their albums are hidden and they have nothing else.
//
// A copy here only counts if it isn't held back from more viewers than the
// linked one: nobody may lose both.
func (s *Syncer) hideDuplicates(ctx context.Context, library uuid.UUID) (int64, error) {
	rows, err := s.q.ListLinkedTops(ctx, library)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	libs, err := s.q.ListLibrariesInsteadOfLinked(ctx, library)
	if err != nil {
		return 0, err
	}
	var types []string
	for _, t := range rows {
		if t.Type != "artist" && !slices.Contains(types, t.Type) {
			types = append(types, t.Type)
		}
	}
	own, err := s.q.ListOwnTops(ctx, gen.ListOwnTopsParams{LibraryIds: libs, Types: types})
	if err != nil {
		return 0, err
	}
	ourTracks, theirTracks := map[uuid.UUID]int32{}, map[uuid.UUID]int32{}
	if slices.Contains(types, "album") {
		n, err := s.q.CountOwnTracks(ctx, libs)
		if err != nil {
			return 0, err
		}
		for _, a := range n {
			ourTracks[a.ParentID] = a.Tracks
		}
		m, err := s.q.CountLinkedTracks(ctx, library)
		if err != nil {
			return 0, err
		}
		for _, a := range m {
			theirTracks[a.ParentID] = a.Tracks
		}
	}
	ours := map[sameID][]title{}
	for _, o := range own {
		t := newTitle(o)
		t.tracks = ourTracks[t.id]
		for _, id := range t.ids {
			ours[id] = append(ours[id], t)
		}
	}

	hide := []uuid.UUID{}
	shows := map[uuid.UUID][]uuid.UUID{} // theirs: which of ours it may be
	artists := map[uuid.UUID]bool{}      // whether anything of theirs is left
	for _, r := range rows {
		if r.Type == "artist" {
			if theirTracks[r.ID] > 0 {
				artists[r.ID] = true
			}
			continue
		}
		theirs := newTitle(gen.ListOwnTopsRow{ID: r.ID, Type: r.Type, TmdbID: r.TmdbID, TvdbID: r.TvdbID, ImdbID: r.ImdbID, AnilistID: r.AnilistID,
			MusicbrainzReleaseID: r.MusicbrainzReleaseID, MusicbrainzReleaseGroupID: r.MusicbrainzReleaseGroupID, Year: r.Year,
			Labels: r.Labels, Strictness: r.Strictness, Name: r.Name})
		theirs.tracks = theirTracks[r.ID]
		var same []uuid.UUID
		for _, id := range theirs.ids {
			for _, o := range ours[id] {
				if o.replaces(theirs, id) && !slices.Contains(same, o.id) {
					same = append(same, o.id)
				}
				if len(same) > 0 && r.Type != "show" || len(same) == 20 {
					break
				}
			}
		}
		if r.Type == "album" && r.ParentID.Valid {
			artists[r.ParentID.Bytes] = artists[r.ParentID.Bytes] || len(same) == 0
		}
		switch {
		case len(same) == 0:
		case r.Type == "show":
			shows[r.ID] = same
		default:
			hide = append(hide, r.ID)
		}
	}
	for id, left := range artists {
		if !left {
			hide = append(hide, id)
		}
	}
	whole, err := s.wholeShows(ctx, shows)
	if err != nil {
		return 0, err
	}
	return s.q.SetLinkedDuplicates(ctx, gen.SetLinkedDuplicatesParams{Ids: append(hide, whole...), LibraryID: library})
}

// wholeShows returns the linked shows of which one of this server's has every
// episode, for everyone who may see it there.
func (s *Syncer) wholeShows(ctx context.Context, shows map[uuid.UUID][]uuid.UUID) ([]uuid.UUID, error) {
	if len(shows) == 0 {
		return nil, nil
	}
	var theirIDs, ourIDs []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for t, own := range shows {
		theirIDs = append(theirIDs, t)
		for _, o := range own {
			if !seen[o] {
				seen[o] = true
				ourIDs = append(ourIDs, o)
			}
		}
	}
	theirs, err := s.q.ListEpisodeNumbers(ctx, gen.ListEpisodeNumbersParams{ShowIds: theirIDs, Linked: true})
	if err != nil {
		return nil, err
	}
	ours, err := s.q.ListEpisodeNumbers(ctx, gen.ListEpisodeNumbersParams{ShowIds: ourIDs})
	if err != nil {
		return nil, err
	}
	type episode struct {
		show           uuid.UUID
		season, number int32
	}
	type strictness struct{ season, episode int32 }
	have := map[episode][]strictness{}
	for _, e := range ours {
		if e.Season < 0 || e.Episode < 0 || e.Labelled {
			continue
		}
		for n := e.Episode; n <= min(e.Last, e.Episode+maxEpisodes); n++ {
			k := episode{e.ShowID, e.Season, n}
			have[k] = append(have[k], strictness{e.SeasonStrictness, e.Strictness})
		}
	}
	// has: the show o of this server has all of a linked file's episodes.
	has := func(o uuid.UUID, e gen.ListEpisodeNumbersRow) bool {
		if e.Season < 0 || e.Episode < 0 || e.Labelled {
			return false
		}
		for n := e.Episode; n <= min(e.Last, e.Episode+maxEpisodes); n++ {
			if !slices.ContainsFunc(have[episode{o, e.Season, n}], func(h strictness) bool {
				return h.season <= e.SeasonStrictness && h.episode <= e.Strictness
			}) {
				return false
			}
		}
		return true
	}
	wanted := map[uuid.UUID][]gen.ListEpisodeNumbersRow{}
	for _, e := range theirs {
		wanted[e.ShowID] = append(wanted[e.ShowID], e)
	}
	var whole []uuid.UUID
	for t, episodes := range wanted {
		if slices.ContainsFunc(shows[t], func(o uuid.UUID) bool {
			return !slices.ContainsFunc(episodes, func(e gen.ListEpisodeNumbersRow) bool { return !has(o, e) })
		}) {
			whole = append(whole, t)
		}
	}
	return whole, nil
}
