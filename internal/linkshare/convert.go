package linkshare

import (
	"encoding/json"
	"math"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
)

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// opt is NULL for the zero value.
func opt[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func number(n pgtype.Numeric) *float64 {
	f, err := n.Float64Value()
	if err != nil || !f.Valid || math.IsNaN(f.Float64) || math.IsInf(f.Float64, 0) {
		return nil
	}
	return &f.Float64
}

func numeric(f *float64) pgtype.Numeric {
	var n pgtype.Numeric
	if f != nil {
		_ = n.Scan(strconv.FormatFloat(*f, 'f', 6, 64))
	}
	return n
}

func uuidPtr(u pgtype.UUID) *uuid.UUID {
	if !u.Valid {
		return nil
	}
	id := uuid.UUID(u.Bytes)
	return &id
}

func pgUUID(u *uuid.UUID) pgtype.UUID {
	if u == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *u, Valid: true}
}

func pgTime(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func toItem(r gen.GetItemsToShareRow) item {
	it := item{
		ID: r.ID, Type: r.Type, Parent: uuidPtr(r.ParentID), ParentType: r.ParentType,
		Title: r.Title, SortTitle: r.SortTitle, OriginalTitle: deref(r.OriginalTitle), Year: deref(r.Year),
		Summary: deref(r.Summary), Tagline: deref(r.Tagline), Rating: number(r.Rating), Audience: number(r.AudienceRating),
		ContentRating: deref(r.ContentRating), DurationMS: deref(r.DurationMs), Genres: r.Genres, Tags: r.Tags, Kind: deref(r.Kind),
		TMDB: deref(r.TmdbID), TVDB: deref(r.TvdbID), IMDB: deref(r.ImdbID), AniList: deref(r.AnilistID), MAL: deref(r.MalID),
		Franchise: deref(r.FranchiseID), MBID: uuidPtr(r.MusicbrainzID), MBRelease: uuidPtr(r.MusicbrainzReleaseID),
		MBGroup: uuidPtr(r.MusicbrainzReleaseGroupID), MBArtist: uuidPtr(r.MusicbrainzArtistID), MBAlbumArt: uuidPtr(r.MusicbrainzAlbumArtistID),
		Index: r.Index, IndexEnd: deref(r.IndexEnd), Disc: deref(r.DiscNumber), DiscTotal: deref(r.DiscTotal), TrackTotal: deref(r.TrackTotal),
		FirstYear: deref(r.OriginalYear), Compilation: r.Compilation, ReleaseType: deref(r.ReleaseType),
		Lyrics: deref(r.LyricsPlain), SyncedLyric: deref(r.LyricsSynced), Added: r.CreatedAt.Time.UTC(), Updated: r.UpdatedAt.Time.UTC(),
	}
	if r.OriginallyAvailableAt.Valid {
		it.Released = r.OriginallyAvailableAt.Time.Format(time.DateOnly)
	}
	return it
}

func toFile(r gen.GetFilesToShareRow) file {
	f := file{
		ID: r.ID, Size: r.FileSize, Container: deref(r.Container), VideoCodec: deref(r.VideoCodec), AudioCodec: deref(r.AudioCodec),
		Width: deref(r.ResolutionW), Height: deref(r.ResolutionH), Bitrate: deref(r.Bitrate), HDR: deref(r.HdrType),
		FrameRate: number(r.FrameRate), DurationMS: deref(r.DurationMs), BitDepth: deref(r.BitDepth), SampleRate: deref(r.SampleRate),
		ChannelLayout: deref(r.ChannelLayout), Lossless: r.Lossless, TrackGain: number(r.ReplaygainTrackGain),
		TrackPeak: number(r.ReplaygainTrackPeak), AlbumGain: number(r.ReplaygainAlbumGain), AlbumPeak: number(r.ReplaygainAlbumPeak),
		GainSource: deref(r.ReplaygainSource), VideoBitDepth: deref(r.VideoBitDepth), DVProfile: r.DvProfile, Edition: deref(r.Edition),
		Part: r.PartIndex, VideoProfile: deref(r.VideoProfile), VideoLevel: deref(r.VideoLevel), Added: r.CreatedAt.Time.UTC(),
	}
	// Written by the scanner from the same fields; a row that isn't JSON
	// just has no streams to show.
	_ = json.Unmarshal(r.AudioStreams, &f.Audio)
	_ = json.Unmarshal(r.SubtitleStreams, &f.Subtitles)
	_ = json.Unmarshal(r.Chapters, &f.Chapters)
	return f
}

// jsonOrNull is the column value for a list: NULL when there is nothing.
func jsonOrNull[T any](list []T) []byte {
	if len(list) == 0 {
		return nil
	}
	b, err := json.Marshal(list)
	if err != nil {
		return nil
	}
	return b
}
