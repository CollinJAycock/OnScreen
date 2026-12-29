// Package scanner - musicscan implements the artist->album->track hierarchy
// creation for music library scanning. It reads audio tags, creates parent
// items (artist, album) as needed, and extracts embedded album artwork.
package scanner

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // register PNG decoder
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/dhowden/tag"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// collabArtistRE matches the tail portion of a collaboration-style artist tag
// like "Elton John & Bonnie Raitt", "Jay-Z feat. Rihanna",
// "The Black Eyed Peas, CL", "Beyonce / Jay-Z", or
// "Bo Diddley - Muddy Waters - Little Walter". Accepts comma, slash, "&",
// "and", "feat[.]?", "ft[.]?", "featuring", "with", and " - " (whitespace-
// bounded hyphen, so single-name hyphens like Jay-Z / Wu-Tang are
// unaffected). Stripping is applied only when the resulting primary
// already exists as a standalone artist in the library — otherwise
// legitimate band names like "Simon & Garfunkel" or "Nick Cave and the
// Bad Seeds" would be damaged.
var collabArtistRE = regexp.MustCompile(`(?i)(\s*,\s*|\s*/\s*|\s+(?:&|and|feat\.?|ft\.?|featuring|with)\s+|\s+-\s+).+$`)

// collabSecondaryRE captures the LAST name in a collab tag (everything
// after the final separator). Used as a fallback when the left-side
// primary doesn't match a library row but the right-side might —
// "X & Famous" rolls into Famous when X is a one-off feature.
var collabSecondaryRE = regexp.MustCompile(`(?i)^.+(\s*,\s*|\s*/\s*|\s+(?:&|and|feat\.?|ft\.?|featuring|with)\s+|\s+-\s+)`)

// lastFirstRE matches "Last, First" pairs commonly produced by classical/jazz
// taggers (e.g. "Dylan, Bob", "Mitchell, Joni"). Both halves must be a single
// token so genuine collab tags like "Beyonce, Jay-Z" aren't miscategorized —
// those still fall through to collabArtistRE via the comma branch.
var lastFirstRE = regexp.MustCompile(`^([^,\s]+),\s+([^,\s]+)$`)

// primaryArtistName strips a trailing collaborator from an artist string.
// Returns "" if no collab marker is found. Callers should verify the result
// exists as an artist before using it; see Scanner.resolveArtistTitle.
func primaryArtistName(s string) string {
	trimmed := collabArtistRE.ReplaceAllString(s, "")
	if trimmed == s {
		return ""
	}
	return strings.TrimSpace(trimmed)
}

// secondaryArtistName returns the LAST collaborator (everything after the
// final separator). Returns "" if no collab marker is found. Used by
// resolveArtistTitle as a fallback when the leading primary isn't in the
// library — fixes "Glen Campbell & Elton John" type rows where the famous
// guest is on the right.
func secondaryArtistName(s string) string {
	trimmed := collabSecondaryRE.ReplaceAllString(s, "")
	if trimmed == s {
		return ""
	}
	return strings.TrimSpace(trimmed)
}

// flipLastFirst rewrites "Last, First" to "First Last". Returns "" if the
// input doesn't match the pattern so callers can detect no-op cases.
func flipLastFirst(s string) string {
	m := lastFirstRE.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return m[2] + " " + m[1]
}

// resolveArtistTitle returns the artist title to use for a track's hierarchy.
// Three corrections are applied in order:
//  1. "Last, First" → "First Last" (e.g. "Dylan, Bob" → "Bob Dylan"), so
//     taggers that write surname-first don't shard the catalog.
//  2. Collab tag → LEFT primary, if it exists as a standalone artist
//     ("Elton John & Bonnie Raitt" → "Elton John").
//  3. Collab tag → RIGHT secondary, if the right-side name exists as a
//     standalone artist and the left didn't match. Catches "X & Famous"
//     rows where the canonical the library knows about is the guest.
//
// If none apply, the tag is returned unchanged so legitimate multi-name
// bands like "Simon & Garfunkel" are preserved.
func (s *Scanner) resolveArtistTitle(ctx context.Context, libraryID uuid.UUID, tagArtist string) string {
	if flipped := flipLastFirst(tagArtist); flipped != "" {
		tagArtist = flipped
	}
	if primary := primaryArtistName(tagArtist); primary != "" {
		if existing, err := s.media.FindTopLevelItem(ctx, libraryID, "artist", primary); err == nil && existing != nil {
			return existing.Title
		}
	}
	if secondary := secondaryArtistName(tagArtist); secondary != "" {
		if existing, err := s.media.FindTopLevelItem(ctx, libraryID, "artist", secondary); err == nil && existing != nil {
			return existing.Title
		}
	}
	return tagArtist
}

// processMusicHierarchy reads tags from a music file and ensures the
// AlbumArtist -> Album -> Track hierarchy exists. Returns the track item and
// the parsed tags (so the caller can thread ReplayGain and other per-file
// audio-quality tags into the media_file insert).
//
// AlbumArtist is the binding key for the artist level — Artist changes
// per-track on compilations and classical recordings, but AlbumArtist is
// stable for the album. Picard-tagged libraries rely on this behaviour.
//
// former is the track that a known file is on, if no other file is.
func (s *Scanner) processMusicHierarchy(ctx context.Context, libraryID uuid.UUID, path string, roots []string, former *uuid.UUID) (*media.Item, *MusicTags, error) {
	tags, err := ReadMusicTagsStore(ctx, s.mediaStore(), path)
	if err != nil {
		return nil, nil, err
	}

	// 1. Find or create the artist (top-level, parent_id=null). Use the
	//    album artist so compilations group under one parent rather than
	//    fanning out to one artist per track.
	// A featured clause in the album artist tag ("Jay-Z feat. Rihanna",
	// common when ALBUMARTIST is missing and defaults to ARTIST) is a
	// credit on the track, not part of the artist the album hangs under.
	artistTitle := s.resolveArtistTitle(ctx, libraryID, albumArtistName(tags.AlbumArtist))
	artistParams := media.CreateItemParams{
		LibraryID: libraryID,
		Type:      "artist",
		Title:     artistTitle,
		SortTitle: sortTitle(artistTitle),
	}
	if tags.MBAlbumArtistID != uuid.Nil {
		artistParams.MusicBrainzID = &tags.MBAlbumArtistID
		artistParams.MusicBrainzArtistID = &tags.MBAlbumArtistID
	} else if tags.MBArtistID != uuid.Nil {
		artistParams.MusicBrainzID = &tags.MBArtistID
		artistParams.MusicBrainzArtistID = &tags.MBArtistID
	}
	artist, err := s.media.FindOrCreateHierarchyItem(ctx, artistParams)
	if err != nil {
		return nil, nil, err
	}

	// 2. Find or create the album (parent_id=artist.id).
	// When tags.Album is empty (untagged file) the album row would land
	// with title="" — multiple such files under one artist all collide
	// into the same nameless album, and the UI shows a row with no
	// title. Fall back to deriving a title from the file path: the
	// parent folder's basename is almost always the album folder name
	// for any sanely-organized library, and even on flat layouts where
	// the parent folder equals the artist's name, grouping still works
	// because every same-artist file lands in one bucket.
	albumTitle := albumTitleOrFallback(tags.Album, path, artistTitle)
	var albumYear *int
	if tags.Year != 0 {
		albumYear = &tags.Year
	}
	var origYear *int
	if tags.OriginalYear != 0 {
		origYear = &tags.OriginalYear
	}
	var discTotal *int
	if tags.DiscTotal > 0 {
		discTotal = &tags.DiscTotal
	}
	var trackTotal *int
	if tags.TrackTotal > 0 {
		trackTotal = &tags.TrackTotal
	}
	albumParams := media.CreateItemParams{
		LibraryID:    libraryID,
		Type:         "album",
		Title:        albumTitle,
		SortTitle:    sortTitle(albumTitle),
		Year:         albumYear,
		OriginalYear: origYear,
		ParentID:     &artist.ID,
		Genres:       tags.Genres,
		Compilation:  tags.Compilation,
		ReleaseType:  tags.ReleaseType,
		DiscTotal:    discTotal,
		TrackTotal:   trackTotal,
	}
	if tags.MBReleaseID != uuid.Nil {
		albumParams.MusicBrainzID = &tags.MBReleaseID
		albumParams.MusicBrainzReleaseID = &tags.MBReleaseID
	}
	if tags.MBReleaseGroupID != uuid.Nil {
		albumParams.MusicBrainzReleaseGroupID = &tags.MBReleaseGroupID
	}
	if tags.MBAlbumArtistID != uuid.Nil {
		albumParams.MusicBrainzAlbumArtistID = &tags.MBAlbumArtistID
	}
	album, err := s.media.FindOrCreateHierarchyItem(ctx, albumParams)
	if err != nil {
		return nil, nil, err
	}

	// 3. Find or create the track (parent_id=album.id, index=track number,
	// disc_number=disc number).
	var trackIndex, discNumber *int
	if tags.Track > 0 {
		trackIndex = &tags.Track
	}
	if tags.Disc > 0 {
		discNumber = &tags.Disc
	}
	trackParams := media.CreateItemParams{
		LibraryID:  libraryID,
		Type:       "track",
		Title:      tags.Title,
		SortTitle:  sortTitle(tags.Title),
		Year:       albumYear,
		ParentID:   &album.ID,
		Index:      trackIndex,
		DiscNumber: discNumber,
		Genres:     tags.Genres,
		FilePath:   path,
		FormerItem: former,
	}
	if tags.MBRecordingID != uuid.Nil {
		trackParams.MusicBrainzID = &tags.MBRecordingID
	}
	if tags.MBReleaseID != uuid.Nil {
		trackParams.MusicBrainzReleaseID = &tags.MBReleaseID
	}
	if tags.MBReleaseGroupID != uuid.Nil {
		trackParams.MusicBrainzReleaseGroupID = &tags.MBReleaseGroupID
	}
	if tags.MBArtistID != uuid.Nil {
		trackParams.MusicBrainzArtistID = &tags.MBArtistID
	}
	if tags.MBAlbumArtistID != uuid.Nil {
		trackParams.MusicBrainzAlbumArtistID = &tags.MBAlbumArtistID
	}
	track, err := s.media.FindOrCreateHierarchyItem(ctx, trackParams)
	if err != nil {
		return nil, nil, err
	}
	// Without a number, a song that is known is found by its file, and its title
	// can have been corrected.
	if former != nil && track.ID == *former && trackIndex == nil && tags.TagsRead {
		s.takesTitle(ctx, track, tags.Title)
	}
	// An existing track is returned as stored: one imported before its
	// number could be read (a Vorbis "02/12" tag, a number only in the
	// filename) or before discs were kept still has none. Fill it in now.
	fill := func(track *media.Item) bool {
		changed, err := s.fillTrackPosition(ctx, track, tags.Track, tags.Disc, "tags")
		if err != nil {
			s.logger.WarnContext(ctx, "fill track position failed",
				"path", path, "track_id", track.ID, "track", tags.Track, "disc", tags.Disc, "err", err)
		}
		return changed
	}
	// A folded row this file splits: found by its number, with no disc
	// stored, and this file's fill writes its disc. Only that makes the row
	// this file's to retitle (retitleTrack).
	splitsFold := track.Index != nil && track.DiscNumber == nil && tags.Disc > 0
	filled := fill(track)
	// Both files of a folded track can be resolving it at once (see
	// rereadFoldedTrack): the row has no disc yet, so each file finds it and
	// fills in its own disc, and the first fill wins. If the other file's
	// won, the row is that disc's track, not this file's: look again, now
	// that the row's disc rules it out.
	if s.discTakenByOtherFile(ctx, track, tags.Disc) {
		if track, err = s.media.FindOrCreateHierarchyItem(ctx, trackParams); err != nil {
			return nil, nil, err
		}
		splitsFold = track.Index != nil && track.DiscNumber == nil && tags.Disc > 0
		filled = fill(track)
	}
	// Only a folded row, and only by the file that split it: the row may
	// carry the other disc's title. Any other row keeps its title, which may
	// be one set in the metadata editor. A row that rightly holds two copies
	// already has its disc, so neither copy retitles it (their tags may name
	// it differently: "Song" and "Song (Remastered)"), and a file with no
	// disc tag never splits anything.
	if splitsFold && filled && s.wasFoldedTrack(libraryID, track.ID) {
		s.retitleTrack(ctx, track, tags)
	}

	// Featured artists and other credited performers (track_artists): the
	// album artist stays the track's artist, the rest are credits.
	tags.creditsStored = s.storeTrackCredits(ctx, libraryID, artist.ID, track, tags)

	// 4. Album art: prefer disk-side cover files (cover.jpg / folder.jpg /
	// album.jpg / front.jpg / poster.jpg), then fall back to embedded
	// tags. Plex and Jellyfin both do this — lots of ripped libraries
	// keep cover art as loose files in the album folder rather than
	// re-embedding it into every track, so an embedded-only reader
	// misses most of what's actually on disk.
	s.extractAlbumArt(ctx, album, path, roots, tags.AlbumArt)

	// 5. Artist art: look for artist.jpg / poster.jpg / folder.jpg in the
	// artist directory (one level up from the album). Skipped when the
	// artist already has a poster — an enricher pass (TheAudioDB) or
	// a prior disk-discovered file would have set it, and we don't
	// want to overwrite a curated image on every track re-scan.
	s.extractArtistArt(ctx, artist, path, roots)

	// 6. Lyrics: prefer a .lrc sidecar (usually synced / time-tagged)
	// then fall back to embedded USLT from the track's tags. Anything
	// written here skips the on-demand LRCLIB fetch at playback time —
	// a pre-populated library doesn't wait on the internet to show
	// lyrics. LRCLIB still runs as the fallback for tracks with
	// nothing local.
	s.extractLyrics(ctx, track, path, tags.Lyrics, roots)

	return track, tags, nil
}

// fillTrackPosition stores trackNum / disc on track where the track has
// none (0 means unknown and is never written), and updates track to match.
// Fill-only: a number the track already has is left alone. source names
// where the numbers came from, for the log. An error means nothing was
// written — typically because another track in the album already holds
// that position (idx_media_items_parent_type_index). The bool reports whether
// this call wrote anything.
func (s *Scanner) fillTrackPosition(ctx context.Context, track *media.Item, trackNum, disc int, source string) (bool, error) {
	var index, discNumber *int
	if track.Index == nil && trackNum > 0 {
		index = &trackNum
	}
	if track.DiscNumber == nil && disc > 0 {
		discNumber = &disc
	}
	if index == nil && discNumber == nil {
		return false, nil
	}
	changed, err := s.media.FillTrackPosition(ctx, track.ID, index, discNumber)
	if err != nil || !changed {
		return false, err
	}
	if index != nil {
		track.Index = index
	}
	if discNumber != nil {
		track.DiscNumber = discNumber
	}
	s.logger.DebugContext(ctx, "track position filled",
		"track_id", track.ID, "track", trackNum, "disc", disc, "source", source)
	return true, nil
}

// discTakenByOtherFile reports whether track, which this file's tags place
// on disc, turned out to be stored on another disc: the fill found no disc
// on the row it was handed, yet wrote none, because a file of another disc
// filled the row in between. Costs a read only in that case — a row that
// already had a disc, or took this file's, answers from memory.
//
// A file with no disc tag counts as disc 1, as the rest of the album sees
// it. The stored disc is read on the primary (StoredTrackDisc): the other
// file's fill is milliseconds old, and a replica would not show it.
func (s *Scanner) discTakenByOtherFile(ctx context.Context, track *media.Item, disc int) bool {
	if track.DiscNumber != nil {
		return false
	}
	stored, err := s.media.StoredTrackDisc(ctx, track.ID)
	if err != nil || stored == nil {
		return false
	}
	return *stored != max(disc, 1)
}

// retitleTrack gives track the title its file's tags carry, when the track
// sits at exactly the position the tags name but under another title.
//
// Found by its number, a track comes back as stored. On an album an older
// scanner folded (see rereadFoldedTrack), a disc 1 row held disc 2's file
// too and may carry disc 2's title; once the fold splits, the row is disc
// 1's by its disc but not yet by its name. Called only for such a row
// (wasFoldedTrack), and only by the file whose fill just gave it its disc:
// any other track's title may have been set in the metadata editor, and a
// re-read (a changed file, a metadata reprobe) must not undo that. Titles that match once folded (media.SameTitle: case,
// punctuation, a leading article) are left alone, and so is a row whose disc
// isn't known to be the tags' disc.
func (s *Scanner) retitleTrack(ctx context.Context, track *media.Item, tags *MusicTags) {
	if tags.Track <= 0 || tags.Title == "" || track.Index == nil || *track.Index != tags.Track {
		return
	}
	if tags.Disc > 0 {
		// A row with no disc may still be the other disc's (see
		// discTakenByOtherFile): only a stored disc counts.
		if track.DiscNumber == nil || *track.DiscNumber != tags.Disc {
			return
		}
	} else if media.TrackDisc(track.DiscNumber) != 1 {
		return
	}
	if media.SameTitle(track.Title, tags.Title) {
		return
	}
	st := sortTitle(tags.Title)
	if err := s.media.UpdateItemTitle(ctx, track.ID, tags.Title, st); err != nil {
		s.logger.WarnContext(ctx, "retitle track failed", "track_id", track.ID, "title", tags.Title, "err", err)
		return
	}
	s.logger.InfoContext(ctx, "track retitled from its tags",
		"track_id", track.ID, "from", track.Title, "to", tags.Title)
	// Keep the returned item in step with the stored row.
	track.Title, track.SortTitle = tags.Title, st
}

// healUnchangedTrack gives a track that has no track number one, for a file
// the scan is otherwise skipping because it hasn't changed. Tracks imported
// before the scanner could read "N/M" Vorbis numbers, or before it fell back
// to the filename's number, would otherwise never get one: their files are
// unchanged, so the tag read that would supply it never runs again.
//
// The number comes from the path first ("07 - Title.flac", "2-07 Title.flac",
// "CD2/07 - Title.flac"), which costs no I/O. That is only trusted on its own
// when it can't misplace the track: it names the disc, or the album is known
// to hold one disc — and the database agrees, i.e. no other track in the
// album already holds that position. Otherwise the file's tags are read,
// once: a file whose tags can't place it either is remembered in
// unnumberedTracks so later scans skip it. No hash, no ffprobe, and the file
// stays skipped either way.
func (s *Scanner) healUnchangedTrack(ctx context.Context, item *media.Item, file *media.File, path string) {
	if item == nil || item.Type != "track" {
		return
	}
	if item.Index != nil {
		s.healUnchangedTrackDisc(ctx, item, file, path)
		return
	}
	if _, seen := s.unnumberedTracks.Load(file.ID); seen {
		return
	}
	if pos := parseMusicPath(path); pos.Track > 0 && (pos.Disc > 0 || s.albumIsSingleDisc(ctx, item)) {
		if _, err := s.fillTrackPosition(ctx, item, pos.Track, pos.Disc, "path"); err == nil {
			return
		}
		// Taken by another track: the name is wrong or leaves out the
		// disc. The tags settle it.
	}
	tags, err := ReadMusicTagsStore(ctx, s.mediaStore(), path)
	if err != nil || tags.Track == 0 {
		s.unnumberedTracks.Store(file.ID, struct{}{})
		return
	}
	if _, err := s.fillTrackPosition(ctx, item, tags.Track, tags.Disc, "tags"); err != nil {
		s.logger.WarnContext(ctx, "track number not filled; another track in the album holds it",
			"path", path, "track_id", item.ID, "track", tags.Track, "disc", tags.Disc, "err", err)
		s.unnumberedTracks.Store(file.ID, struct{}{})
	}
}

// healUnchangedTrackDisc gives a numbered track with no disc the one its
// fused file name names ("215-…" as track 15: disc 2; see discFromFusedName),
// for a file the scan is otherwise skipping. A set named that way was
// imported with no discs at all, and the fold heal (rereadFoldedTrack) only
// re-reads tracks holding several files: a later disc's tracks past the end
// of every other disc held one file each, so they stayed on disc 1. Disc 1
// itself is what no disc already means, so only 2 and up are written; the
// name and the row's number are all it takes, and the file stays skipped.
//
// Only a track holding this file alone. A folded track (several discs'
// files on one row) is the fold heal's to split by re-reading them; a
// directory scan, which doesn't load the fold list, wrote one file's disc
// onto such a row under another disc's title. Each file is weighed once per
// process: one that gives no disc isn't listed again every scan.
func (s *Scanner) healUnchangedTrackDisc(ctx context.Context, item *media.Item, file *media.File, path string) {
	if item.DiscNumber != nil || item.Index == nil || file == nil {
		return
	}
	// The name alone rules out almost every track, disc 1's among them,
	// before anything is read.
	if d, _ := fusedDisc(filepath.Base(path), *item.Index); d < 2 {
		return
	}
	if _, seen := s.fusedDiscChecked.LoadOrStore(file.ID, struct{}{}); seen {
		return
	}
	files, err := s.media.GetFiles(ctx, item.ID)
	if err != nil {
		return
	}
	active := 0
	for _, f := range files {
		if f.Status == "active" {
			active++
		}
	}
	if active != 1 {
		return
	}
	disc := discFromFusedName(ctx, s.mediaStore(), path, *item.Index)
	if disc < 2 {
		return
	}
	if _, err := s.fillTrackPosition(ctx, item, 0, disc, "fused name"); err != nil {
		s.logger.WarnContext(ctx, "disc not filled from the file name; another track holds the position",
			"path", path, "track_id", item.ID, "disc", disc, "track", *item.Index, "err", err)
	}
}

// albumIsSingleDisc reports whether track's album is known to hold one disc,
// so that a track number without a disc places the track. Only an album
// whose tags said one disc counts. An album with no disc count (disc_total
// NULL: its tags didn't say, or the album row came first from a file without
// a DISCNUMBER tag) may span several: trusting the number there put a disc 2
// file whose name sorts first ("01 - Ace.flac", DISCNUMBER=2) on disc 1's
// track 1, which disc 1's own track 1 could then not take. An album that
// can't be read doesn't count either.
func (s *Scanner) albumIsSingleDisc(ctx context.Context, track *media.Item) bool {
	if track.ParentID == nil {
		return false
	}
	album, err := s.media.GetItem(ctx, *track.ParentID)
	if err != nil {
		return false
	}
	return album.DiscTotal != nil && *album.DiscTotal == 1
}

// albumArtFilenames lists the on-disk cover-art filenames we check (in
// order) in an album's directory. Matches Plex + Jellyfin + MusicBrainz
// Picard's defaults. Checked case-insensitively against the real
// directory listing so "Cover.JPG" and "Folder.jpeg" still match.
var albumArtFilenames = []string{
	"cover.jpg", "cover.jpeg", "cover.png",
	"folder.jpg", "folder.jpeg", "folder.png",
	"album.jpg", "album.jpeg", "album.png",
	"front.jpg", "front.jpeg", "front.png",
	"poster.jpg", "poster.jpeg", "poster.png",
}

// artistArtFilenames lists the on-disk artist-portrait filenames we
// check in the artist directory. Restricted to "artist.jpg" only —
// the historic "folder.jpg" / "poster.jpg" / "cover.jpg" fallbacks
// are ambiguous: they're album covers in flat-album layouts, library
// art in shared-parent layouts, and only artist portraits in the
// dedicated-artist-folder case. The QA bug — every artist showing
// AC/DC's image — was every flat-album artist reading the same
// folder.jpg from the music library root and copying its bytes as
// their personal portrait. Drop the ambiguous filenames; users with
// per-artist portraits can rename to artist.jpg (the Plex/Jellyfin
// convention) or rely on TheAudioDB enrichment to fetch a real
// portrait by MusicBrainz id.
var artistArtFilenames = []string{
	"artist.jpg", "artist.jpeg", "artist.png",
}

// extractAlbumArt writes the album's poster to {album.id}-poster.jpg in
// the album directory. Source order: on-disk cover files first
// (cover.jpg / folder.jpg / front.jpg / poster.jpg / album.jpg),
// then the track's embedded picture tag when hasEmbedded is true.
// Returns the relative poster path, or "" when no source is available.
//
// The filename is qualified by album ID so that flat libraries — where
// every album under an artist keeps its tracks directly in the artist
// folder — don't overwrite each other's poster. Using an unqualified
// "poster.jpg" here was the cause of "every album has the same art" on
// flat layouts: whichever album scanned last won the filename, and the
// DB then pointed every album at that one file.
func (s *Scanner) extractAlbumArt(ctx context.Context, album *media.Item, filePath string, roots []string, hasEmbedded bool) string {
	absDir := filepath.Dir(filePath)

	// Embedded art FIRST when the file carries it. Disk art (cover.jpg /
	// folder.jpg) is per-DIRECTORY: when a single artist folder contains
	// tracks for multiple albums (flat layout, e.g.
	// "/music/AC+DC/Album1-track1.flac" + "/music/AC+DC/Album2-track1.flac"),
	// every album in that folder would inherit the same source bytes.
	// Embedded art is per-track and unambiguous, so it wins when present.
	// Disk art remains the fallback for libraries where the rips don't
	// carry embedded covers (most lossless flac rips do; some legacy mp3
	// rips don't).
	var artData []byte
	if hasEmbedded {
		if data, err := s.readEmbeddedArt(ctx, filePath); err == nil && len(data) > 0 {
			artData = data
		}
	}
	if len(artData) == 0 {
		if data, ok := s.findArt(ctx, absDir, albumArtFilenames, roots); ok {
			artData = data
		}
	}
	if len(artData) == 0 {
		return ""
	}

	// Store the poster in the same directory as the music file, keyed by
	// the album's UUID to avoid cross-album collisions in flat layouts.
	posterFile := filepath.Join(absDir, album.ID.String()+"-poster.jpg")

	// Compute a path relative to the library root for DB storage.
	// The /artwork/* route resolves this against library scan_paths.
	relPath := ""
	for _, root := range roots {
		if rel, err := filepath.Rel(root, posterFile); err == nil && !strings.HasPrefix(rel, "..") {
			relPath = filepath.ToSlash(rel)
			break
		}
	}
	if relPath == "" {
		// Fallback: use album-dir/{id}-poster.jpg (may not resolve correctly).
		relPath = filepath.ToSlash(filepath.Join(filepath.Base(absDir), album.ID.String()+"-poster.jpg"))
	}

	// If the ID-qualified poster already exists, just ensure the DB path is correct.
	if s.posterExists(ctx, posterFile) {
		if album.PosterPath == nil || *album.PosterPath != relPath {
			s.updateAlbumPoster(ctx, album, relPath)
		}
		return relPath
	}

	// The embedded art may be PNG or JPEG. We always write JPEG for consistency.
	// Try to decode as an image and re-encode; if that fails write raw bytes.
	var outData []byte
	img, imgErr := decodeImageBytes(artData)
	if imgErr == nil {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err == nil {
			outData = buf.Bytes()
		}
	}
	if outData == nil {
		// Could not re-encode — write the raw bytes (may be JPEG already).
		outData = artData
	}

	if err := s.writePoster(ctx, posterFile, outData); err != nil {
		s.logger.WarnContext(ctx, "failed to write album art",
			"album_id", album.ID, "err", err)
		return ""
	}

	s.updateAlbumPoster(ctx, album, relPath)
	return relPath
}

// updateAlbumPoster sets the album's poster_path in the database.
func (s *Scanner) updateAlbumPoster(ctx context.Context, album *media.Item, relPath string) {
	// Normalize to forward slashes for cross-platform consistency.
	relPath = filepath.ToSlash(relPath)
	// Only the poster: UpdateItemMetadata would also blank the album's
	// genres and summary. A split fold's CD1 and CD2 files each set their
	// own folder's cover, so this runs on the heal's re-reads.
	if err := s.media.UpdateItemPosterPath(ctx, album.ID, relPath); err != nil {
		s.logger.WarnContext(ctx, "failed to update album poster_path",
			"album_id", album.ID, "err", err)
	}
}

// extractArtistArt copies a disk-side artist portrait into the artist's
// directory as {artist.id}-poster.jpg and updates the artist's
// poster_path. The lookup directory is the PARENT of the album
// directory — i.e. the artist folder in a nested layout. On a flat
// layout where the artist folder IS the album folder, the lookup
// still runs but only matches "artist.jpg" (the unambiguous one);
// "folder.jpg" / "poster.jpg" there belong to the album and are
// passed over.
//
// Skipped when the artist already has a poster_path — that's either
// a previously-discovered disk file or TheAudioDB enricher output,
// and we don't want to re-copy on every track rescan or overwrite
// a curated portrait.
func (s *Scanner) extractArtistArt(ctx context.Context, artist *media.Item, filePath string, roots []string) string {
	// Skip when the artist already has a valid poster on disk. If
	// poster_path is set but the file is missing (e.g. a prior
	// TheAudioDB match didn't actually land bytes on disk), treat
	// it as unset so this scan gets a chance to find a local cover
	// and self-heal the broken reference.
	if artist.PosterPath != nil && *artist.PosterPath != "" {
		if resolveArtworkPath(*artist.PosterPath, roots) != "" {
			return ""
		}
	}

	albumDir := filepath.Dir(filePath)
	artistDir := filepath.Dir(albumDir)

	// On flat layouts the artist directory is the same as the album
	// directory, so cover.jpg / folder.jpg / poster.jpg there is
	// album art — not artist art. Restrict the candidates to the
	// unambiguous "artist.jpg" to avoid stealing the album's cover.
	candidates := artistArtFilenames
	if artistDir == albumDir {
		candidates = []string{"artist.jpg", "artist.jpeg", "artist.png"}
	}

	// Skip disk lookup when artistDir IS a library scan root. In that
	// layout every artist sits in their own folder UNDER the root, so
	// looking *in* the root would find shared/library-wide images and
	// hand the same bytes to every artist (real bug from QA: every
	// artist showed the same portrait because /music/folder.jpg got
	// re-copied as `<artist.id>-poster.jpg` for hundreds of artists).
	// "artist.jpg" at the library root is still ambiguous (whose
	// portrait?), so the carve-out applies regardless of the candidate
	// list narrowed above.
	cleanArtistDir := filepath.Clean(artistDir)
	for _, root := range roots {
		if filepath.Clean(root) == cleanArtistDir {
			return ""
		}
	}

	artData, ok := s.findArt(ctx, artistDir, candidates, roots)
	if !ok {
		return ""
	}

	posterFile := filepath.Join(artistDir, artist.ID.String()+"-poster.jpg")

	relPath := ""
	for _, root := range roots {
		if rel, err := filepath.Rel(root, posterFile); err == nil && !strings.HasPrefix(rel, "..") {
			relPath = filepath.ToSlash(rel)
			break
		}
	}
	if relPath == "" {
		relPath = filepath.ToSlash(filepath.Join(filepath.Base(artistDir), artist.ID.String()+"-poster.jpg"))
	}

	// If an ID-qualified portrait already exists (left over from a prior scan),
	// just make sure the DB is pointing at it.
	if s.posterExists(ctx, posterFile) {
		if artist.PosterPath == nil || *artist.PosterPath != relPath {
			s.updateArtistPoster(ctx, artist, relPath)
		}
		return relPath
	}

	var outData []byte
	if img, imgErr := decodeImageBytes(artData); imgErr == nil {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err == nil {
			outData = buf.Bytes()
		}
	}
	if outData == nil {
		outData = artData
	}

	if err := s.writePoster(ctx, posterFile, outData); err != nil {
		s.logger.WarnContext(ctx, "failed to write artist art",
			"artist_id", artist.ID, "err", err)
		return ""
	}

	s.updateArtistPoster(ctx, artist, relPath)
	return relPath
}

// updateArtistPoster sets the artist's poster_path in the database.
func (s *Scanner) updateArtistPoster(ctx context.Context, artist *media.Item, relPath string) {
	relPath = filepath.ToSlash(relPath)
	// Only the poster: UpdateItemMetadata would also blank the artist's
	// biography and genres.
	if err := s.media.UpdateItemPosterPath(ctx, artist.ID, relPath); err != nil {
		s.logger.WarnContext(ctx, "failed to update artist poster_path",
			"artist_id", artist.ID, "err", err)
	}
}

// resolveArtworkPath joins relPath against each root and returns the
// first absolute path that exists on disk, or "" when none do. Used
// to tell a valid poster_path (file present, nothing to do) from a
// stale one (file missing — a prior download failed but the DB still
// advertises the reference).
func resolveArtworkPath(relPath string, roots []string) string {
	if relPath == "" {
		return ""
	}
	for _, root := range roots {
		abs := filepath.Join(root, filepath.FromSlash(relPath))
		if info, err := os.Stat(abs); err == nil && !info.IsDir() && info.Size() > 0 {
			return abs
		}
	}
	return ""
}

// extractLyrics persists a track's lyrics from local sources: a .lrc
// sidecar in the album directory (preferred — typically contains
// time-tagged lines for karaoke-style display) and embedded USLT from
// the track's tag as a fallback (plain text only; dhowden/tag doesn't
// parse SYLT into LRC). Skips the write when both sources are empty —
// the playback-time LRCLIB fetch will still get a shot then.
//
// Sidecar path: same directory as the audio file, same base name,
// ".lrc" extension (case-insensitive). `/Music/Artist/Album/01 - Song.flac`
// → `/Music/Artist/Album/01 - Song.lrc`. This matches foobar2000,
// MusicBee, and MusicBrainz Picard conventions.
func (s *Scanner) extractLyrics(ctx context.Context, track *media.Item, filePath, embedded string, roots []string) {
	if track == nil {
		return
	}

	synced := readLRCSidecar(filePath, roots)
	plain := strings.TrimSpace(embedded)
	if plain == "" && synced == "" {
		return
	}

	var plainPtr, syncedPtr *string
	if plain != "" {
		plainPtr = &plain
	}
	if synced != "" {
		syncedPtr = &synced
	}
	if err := s.media.UpdateItemLyrics(ctx, track.ID, plainPtr, syncedPtr); err != nil {
		s.logger.WarnContext(ctx, "failed to persist lyrics",
			"track_id", track.ID, "err", err)
	}
}

// readLRCSidecar looks for <basename>.lrc next to the audio file and
// returns its contents. Case-insensitive match on the ".lrc"
// extension — ripper tools vary. Returns "" when no sidecar exists,
// the file is unreadable, over maxLRCSidecarBytes, or the content is
// empty. roots are the library's roots: a sidecar linked outside them is
// skipped (see readSidecarFile).
func readLRCSidecar(audioPath string, roots []string) string {
	dir := filepath.Dir(audioPath)
	base := strings.TrimSuffix(filepath.Base(audioPath), filepath.Ext(audioPath))

	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	wantBase := strings.ToLower(base) + ".lrc"
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.ToLower(e.Name()) != wantBase {
			continue
		}
		data, err := readSidecarFile(filepath.Join(dir, e.Name()), maxLRCSidecarBytes, roots)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}
	return ""
}

// findArtOnDisk scans dir for any of the candidate filenames and
// returns the contents of the first hit. Matching is case-insensitive
// because ripped libraries are inconsistent — "Cover.jpg", "FOLDER.JPG",
// and "folder.JPEG" all coexist in the wild. A single ReadDir beats
// one os.Stat per candidate by an order of magnitude when the list
// has ~15 entries. A candidate linked outside roots (the library's
// roots) is skipped like an unreadable one (see readSidecarFile).
func findArtOnDisk(dir string, candidates, roots []string) ([]byte, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	// Build a lowercased name → real DirEntry index so we can honor
	// the caller's candidate priority order while matching
	// case-insensitively.
	byLower := make(map[string]os.DirEntry, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		byLower[strings.ToLower(e.Name())] = e
	}
	for _, c := range candidates {
		e, ok := byLower[strings.ToLower(c)]
		if !ok {
			continue
		}
		// Bounded: a candidate past maxSidecarArtBytes is skipped like an
		// empty one, so the next candidate still gets its turn.
		data, err := readSidecarFile(filepath.Join(dir, e.Name()), maxSidecarArtBytes, roots)
		if err != nil || len(data) == 0 {
			continue
		}
		return data, true
	}
	return nil, false
}

// readEmbeddedArtwork extracts the raw bytes of the first embedded picture
// from an audio file using dhowden/tag.

// albumTitleOrFallback returns tagged when non-empty, otherwise derives
// a title from the file path. The parent directory's basename works for
// 99% of layouts: hierarchical "/Artist/Album/track.flac" produces the
// album name; flat "/Artist/track.flac" produces the artist name, which
// at least keeps every untagged file under one (artist-named) bucket
// instead of collapsing into a nameless album that collides with every
// other untagged album. Last-ditch "Untitled" if even that fails.
func albumTitleOrFallback(tagged, filePath, artistTitle string) string {
	if strings.TrimSpace(tagged) != "" {
		return tagged
	}
	parent := filepath.Base(filepath.Dir(filePath))
	if parent != "" && parent != "." && parent != string(filepath.Separator) {
		// Don't return the artist name verbatim — give the user a hint
		// that this row is filling in for a missing tag, while still
		// keeping the bucket distinct from other artists' untagged
		// albums.
		if strings.EqualFold(parent, artistTitle) {
			return "Untitled Album"
		}
		return parent
	}
	return "Untitled Album"
}

// sortTitle produces a lowercased sort key, stripping leading articles.
func sortTitle(title string) string {
	lower := strings.ToLower(title)
	for _, article := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(lower, article) {
			return strings.TrimPrefix(lower, article)
		}
	}
	return lower
}

// readTagFrom reads audio tags from an io.ReadSeeker.
// This is a thin wrapper around tag.ReadFrom to allow test stubbing.
var readTagFrom = func(r io.ReadSeeker) (tag.Metadata, error) {
	return tag.ReadFrom(r)
}

// maxDecodePixels caps the DECODED resolution of a scanner image decode.
//
// Go's image/png and image/jpeg allocate the full bitmap from the header
// before reading pixel data, so a few-hundred-byte file declaring
// 60000x60000 immediately demands ~14 GB. Every sibling decode path already
// enforces this ceiling (internal/artwork/resize.go, internal/photoimage);
// the scanner's did not, and it is fed by embedded tags and on-disk files
// that arrive with the media — i.e. attacker-influenced input.
//
// 100 MP matches internal/photoimage.maxImagePixels; real cover art is
// orders of magnitude below it.
const maxDecodePixels = 100_000_000 // 100 MP

// decodeImageBytes decodes raw image bytes (JPEG or PNG) into an image.Image.
//
// The dimension guard lives HERE rather than at the call sites so all five
// callers inherit it. Every caller already treats a decode error as "fall
// through to the raw bytes", so rejecting an oversized image is
// behaviour-preserving.
func decodeImageBytes(data []byte) (image.Image, error) {
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		if int64(cfg.Width)*int64(cfg.Height) > maxDecodePixels {
			return nil, fmt.Errorf("image dimensions too large: %dx%d exceeds %d px",
				cfg.Width, cfg.Height, maxDecodePixels)
		}
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}
