package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/itemlabel"
)

type mediaAdapter struct{ q *gen.Queries }

func (a *mediaAdapter) GetMediaItem(ctx context.Context, id uuid.UUID) (media.Item, error) {
	r, err := a.q.GetMediaItem(ctx, id)
	if err != nil {
		return media.Item{}, err
	}
	return genGetItemRowToItem(r), nil
}

func (a *mediaAdapter) GetMediaItemByTMDBID(ctx context.Context, libraryID uuid.UUID, tmdbID int) (media.Item, error) {
	id32 := int32(tmdbID)
	r, err := a.q.GetMediaItemByTMDBID(ctx, gen.GetMediaItemByTMDBIDParams{
		LibraryID: libraryID,
		TmdbID:    &id32,
	})
	if err != nil {
		return media.Item{}, err
	}
	return genGetItemByTMDBIDRowToItem(r), nil
}

func (a *mediaAdapter) ListMediaItems(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32) ([]media.Item, error) {
	rows, err := a.q.ListMediaItems(ctx, gen.ListMediaItemsParams{
		LibraryID: libraryID,
		Type:      itemType,
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.Item, len(rows))
	for i, r := range rows {
		out[i] = genListItemsRowToItem(r)
	}
	return out, nil
}

func (a *mediaAdapter) ListMediaItemsMissingArt(ctx context.Context, limit int32) ([]media.Item, error) {
	rows, err := a.q.ListMediaItemsMissingArt(ctx, limit)
	if err != nil {
		return nil, err
	}
	out := make([]media.Item, len(rows))
	for i, r := range rows {
		out[i] = genListMissingArtRowToItem(r)
	}
	return out, nil
}

// ListMediaItemsMissingArtDue backs the scheduled missing-art backfill's pool.
func (a *mediaAdapter) ListMediaItemsMissingArtDue(ctx context.Context, limit int32, retryAfter time.Duration) ([]media.ArtBackfillItem, error) {
	rows, err := a.q.ListMediaItemsMissingArtDue(ctx, gen.ListMediaItemsMissingArtDueParams{
		RetryAfterHours: int32(retryAfter / time.Hour),
		BatchLimit:      limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.ArtBackfillItem, len(rows))
	for i, r := range rows {
		out[i] = media.ArtBackfillItem{ID: r.ID, Title: r.Title}
	}
	return out, nil
}

// ListMusicToLookUp backs the scheduled lookup of albums and artists.
func (a *mediaAdapter) ListMusicToLookUp(ctx context.Context, limit int32, retryAfter time.Duration) ([]uuid.UUID, int, error) {
	rows, err := a.q.ListMusicToLookUp(ctx, gen.ListMusicToLookUpParams{
		RetryAfterHours: int32(retryAfter / time.Hour),
		BatchLimit:      limit,
	})
	if err != nil || len(rows) == 0 {
		return nil, 0, err
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids, int(rows[0].Due), nil
}

func (a *mediaAdapter) CountMediaItemsMissingArt(ctx context.Context) (int32, error) {
	return a.q.CountMediaItemsMissingArt(ctx)
}

func (a *mediaAdapter) ListTopLevelItemsWithArt(ctx context.Context, afterID uuid.UUID, limit int32) ([]media.ArtPathsItem, error) {
	rows, err := a.q.ListTopLevelItemsWithArt(ctx, gen.ListTopLevelItemsWithArtParams{
		AfterID:    afterID,
		BatchLimit: limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.ArtPathsItem, len(rows))
	for i, r := range rows {
		out[i] = media.ArtPathsItem{ID: r.ID, LibraryID: r.LibraryID, Type: r.Type, PosterPath: r.PosterPath, FanartPath: r.FanartPath}
	}
	return out, nil
}

func (a *mediaAdapter) ClearMediaItemArtPaths(ctx context.Context, id uuid.UUID, clearPoster, clearFanart bool) error {
	return a.q.ClearMediaItemArtPaths(ctx, gen.ClearMediaItemArtPathsParams{
		ID:          id,
		ClearPoster: clearPoster,
		ClearFanart: clearFanart,
	})
}

func (a *mediaAdapter) TouchItemsWithArt(ctx context.Context, libraryID uuid.UUID, pictures []media.ReplacedPicture) (int64, error) {
	p := gen.TouchItemsWithArtParams{LibraryID: libraryID, Paths: make([]string, len(pictures)), Written: make([]pgtype.Timestamptz, len(pictures))}
	for i, picture := range pictures {
		p.Paths[i], p.Written[i] = picture.Path, pgtype.Timestamptz{Time: picture.Written, Valid: true}
	}
	return a.q.TouchItemsWithArt(ctx, p)
}

func (a *mediaAdapter) MoveMediaItemArt(ctx context.Context, id uuid.UUID, to media.ArtPaths) error {
	return a.q.MoveMediaItemArt(ctx, gen.MoveMediaItemArtParams{
		ID:          id,
		PosterPath:  to.Poster,
		FanartPath:  to.Fanart,
		ThumbPath:   to.Thumb,
		LogoPath:    to.Logo,
		BannerPath:  to.Banner,
		DiscArtPath: to.DiscArt,
	})
}

func (a *mediaAdapter) CountUnmatchedTopLevelItems(ctx context.Context) (int32, error) {
	return a.q.CountUnmatchedTopLevelItems(ctx)
}

func (a *mediaAdapter) ListMediaItemChildren(ctx context.Context, parentID uuid.UUID) ([]media.Item, error) {
	rows, err := a.q.ListMediaItemChildren(ctx, pgtype.UUID{Bytes: [16]byte(parentID), Valid: true})
	if err != nil {
		return nil, err
	}
	out := make([]media.Item, len(rows))
	for i, r := range rows {
		out[i] = genListChildrenRowToItem(r)
	}
	return out, nil
}

func (a *mediaAdapter) CreateMediaItem(ctx context.Context, p media.CreateItemParams) (media.Item, error) {
	r, err := a.q.CreateMediaItem(ctx, createItemParamsToGen(p))
	if err != nil {
		return media.Item{}, err
	}
	return genCreateItemRowToItem(r), nil
}

func (a *mediaAdapter) UpdateMediaItemMetadata(ctx context.Context, p media.UpdateItemMetadataParams) (media.Item, error) {
	r, err := a.q.UpdateMediaItemMetadata(ctx, updateItemMetadataParamsToGen(p))
	if err != nil {
		return media.Item{}, err
	}
	return genUpdateItemRowToItem(r), nil
}

func (a *mediaAdapter) EditMediaItemMetadata(ctx context.Context, p media.EditItemMetadataParams) (media.Item, error) {
	r, err := a.q.EditMediaItemMetadata(ctx, editItemMetadataParamsToGen(p))
	if err != nil {
		return media.Item{}, err
	}
	return genEditItemRowToItem(r), nil
}

func (a *mediaAdapter) UpdateMediaItemLyrics(ctx context.Context, id uuid.UUID, plain, synced *string) error {
	return a.q.UpdateMediaItemLyrics(ctx, gen.UpdateMediaItemLyricsParams{
		ID:           id,
		LyricsPlain:  plain,
		LyricsSynced: synced,
	})
}

func (a *mediaAdapter) SetTrackNumber(ctx context.Context, id uuid.UUID, number, disc *int) error {
	return a.q.SetTrackNumber(ctx, gen.SetTrackNumberParams{ID: id, TrackIndex: intPtrToInt32Ptr(number), DiscNumber: intPtrToInt32Ptr(disc)})
}

func (a *mediaAdapter) SetYearAndGenres(ctx context.Context, id uuid.UUID, year *int, genres []string) error {
	return a.q.SetYearAndGenres(ctx, gen.SetYearAndGenresParams{ID: id, Year: intPtrToInt32Ptr(year), Genres: genres})
}

func (a *mediaAdapter) SetTagValues(ctx context.Context, id uuid.UUID, v media.TagValues) error {
	mbid := func(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: id != uuid.Nil} }
	number := func(n int) *int32 {
		if n == 0 {
			return nil
		}
		return intPtrToInt32Ptr(&n)
	}
	p := gen.SetTagValuesParams{
		ID:                        id,
		MusicbrainzID:             mbid(v.ID),
		MusicbrainzReleaseID:      mbid(v.ReleaseID),
		MusicbrainzReleaseGroupID: mbid(v.ReleaseGroupID),
		MusicbrainzArtistID:       mbid(v.ArtistID),
		MusicbrainzAlbumArtistID:  mbid(v.AlbumArtistID),
		OriginalYear:              number(v.OriginalYear),
		Compilation:               v.Compilation,
		DiscTotal:                 number(v.DiscTotal),
		TrackTotal:                number(v.TrackTotal),
	}
	if v.ReleaseType != "" {
		p.ReleaseType = &v.ReleaseType
	}
	return a.q.SetTagValues(ctx, p)
}

func (a *mediaAdapter) SetArtistMusicBrainzID(ctx context.Context, id, mbid uuid.UUID) (bool, error) {
	n, err := a.q.SetArtistMusicBrainzID(ctx, gen.SetArtistMusicBrainzIDParams{ID: id, Mbid: mbid})
	return n > 0, err
}

func (a *mediaAdapter) FillTrackPosition(ctx context.Context, id uuid.UUID, index, disc *int) (bool, error) {
	n, err := a.q.FillTrackPosition(ctx, gen.FillTrackPositionParams{
		ID:         id,
		TrackIndex: intPtrToInt32Ptr(index),
		DiscNumber: intPtrToInt32Ptr(disc),
	})
	return n > 0, err
}

func (a *mediaAdapter) ListFoldedTrackItemIDs(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	return a.q.ListFoldedTrackItemIDs(ctx, libraryID)
}

func (a *mediaAdapter) UpdateMediaItemTakenAt(ctx context.Context, id uuid.UUID, takenAt time.Time) error {
	return a.q.UpdateMediaItemTakenAt(ctx, gen.UpdateMediaItemTakenAtParams{ID: id, TakenAt: pgtype.Date{Time: takenAt, Valid: true}})
}

func (a *mediaAdapter) GetTrackDiscNumber(ctx context.Context, id uuid.UUID) (*int, error) {
	disc, err := a.q.GetTrackDiscNumber(ctx, id)
	if err != nil || disc == nil {
		return nil, err
	}
	d := int(*disc)
	return &d, nil
}

func (a *mediaAdapter) UpdateMediaItemDuration(ctx context.Context, id uuid.UUID, durationMS int64) error {
	return a.q.UpdateMediaItemDuration(ctx, gen.UpdateMediaItemDurationParams{ID: id, DurationMs: &durationMS})
}

func (a *mediaAdapter) UpdateMediaItemPosterPath(ctx context.Context, id uuid.UUID, posterPath string) error {
	return a.q.UpdateMediaItemPosterPath(ctx, gen.UpdateMediaItemPosterPathParams{ID: id, PosterPath: &posterPath})
}

func (a *mediaAdapter) UpdateMediaItemTitle(ctx context.Context, id uuid.UUID, title, sortTitle string) error {
	return a.q.UpdateMediaItemTitle(ctx, gen.UpdateMediaItemTitleParams{
		ID:        id,
		Title:     title,
		SortTitle: sortTitle,
	})
}

func (a *mediaAdapter) SetMediaItemKind(ctx context.Context, id uuid.UUID, kind string) error {
	return a.q.SetMediaItemKind(ctx, gen.SetMediaItemKindParams{
		ID:   id,
		Kind: kind,
	})
}

func (a *mediaAdapter) SetEpisodeIndexEnd(ctx context.Context, id uuid.UUID, indexEnd *int) (bool, error) {
	n, err := a.q.SetEpisodeIndexEnd(ctx, gen.SetEpisodeIndexEndParams{
		ID:       id,
		IndexEnd: intPtrToInt32Ptr(indexEnd),
	})
	return n > 0, err
}

func (a *mediaAdapter) SetShowEpisodeOrder(ctx context.Context, id uuid.UUID, order *string) (bool, error) {
	n, err := a.q.SetShowEpisodeOrder(ctx, gen.SetShowEpisodeOrderParams{
		ID:           id,
		EpisodeOrder: order,
	})
	return n > 0, err
}

func (a *mediaAdapter) ListShowsFollowingLibraryEpisodeOrder(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	return a.q.ListShowsFollowingLibraryEpisodeOrder(ctx, libraryID)
}

func (a *mediaAdapter) SoftDeleteMediaItem(ctx context.Context, id uuid.UUID) error {
	return a.q.SoftDeleteMediaItem(ctx, id)
}

func (a *mediaAdapter) SoftDeleteMediaItemIfAllFilesDeleted(ctx context.Context, id uuid.UUID) error {
	return a.q.SoftDeleteMediaItemIfAllFilesDeleted(ctx, id)
}

func (a *mediaAdapter) PurgeExpiredMissingFiles(ctx context.Context, fileIDs, itemIDs []uuid.UUID) (int64, error) {
	return a.q.PurgeExpiredMissingFiles(ctx, gen.PurgeExpiredMissingFilesParams{
		FileIds: fileIDs,
		ItemIds: itemIDs,
	})
}

func (a *mediaAdapter) RestoreMediaItemAncestry(ctx context.Context, id uuid.UUID) error {
	return a.q.RestoreMediaItemAncestry(ctx, id)
}

func (a *mediaAdapter) CountMediaItems(ctx context.Context, libraryID uuid.UUID, itemType string) (int64, error) {
	return a.q.CountMediaItems(ctx, gen.CountMediaItemsParams{
		LibraryID: libraryID,
		Type:      itemType,
	})
}

func (a *mediaAdapter) SearchMediaItems(ctx context.Context, libraryID uuid.UUID, query string, limit int32) ([]media.Item, error) {
	rows, err := a.q.SearchMediaItems(ctx, gen.SearchMediaItemsParams{
		LibraryID:   libraryID,
		Query:       query,
		PrefixQuery: media.PrefixTSQuery(query),
		MaxResults:  limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.Item, len(rows))
	for i, r := range rows {
		out[i] = genSearchRowToItem(r)
	}
	return out, nil
}

func (a *mediaAdapter) FindTopLevelItemByTitleYear(ctx context.Context, libraryID uuid.UUID, itemType, title string, year *int) (*media.Item, error) {
	row, err := a.q.FindTopLevelItemByTitleYear(ctx, gen.FindTopLevelItemByTitleYearParams{
		LibraryID: libraryID,
		Type:      itemType,
		Title:     title,
		Year:      intPtrToInt32Ptr(year),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	item := itemFromGenFields(row.ID, row.LibraryID, row.Type, row.Title, row.SortTitle,
		row.OriginalTitle, row.Year, row.Summary, row.Tagline,
		row.Rating, row.AudienceRating, row.ContentRating, row.DurationMs,
		row.Genres, row.Tags, row.TmdbID, row.TvdbID, row.ImdbID,
		row.ParentID, row.Index, row.PosterPath, row.FanartPath, row.ThumbPath,
		row.OriginallyAvailableAt, row.CreatedAt, row.UpdatedAt, row.DeletedAt)
	return &item, nil
}

// likeEscape neutralizes LIKE wildcards in a literal prefix so a folder named
// "100% Wolf" or "the_show" matches itself, not a pattern.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (a *mediaAdapter) ListShowsInFolder(ctx context.Context, libraryID uuid.UUID, folderPrefix string) ([]media.ShowFiles, error) {
	rows, err := a.q.ListShowsInFolder(ctx, gen.ListShowsInFolderParams{
		LibraryID:    libraryID,
		FolderPrefix: likeEscape(folderPrefix),
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.ShowFiles, len(rows))
	for i, r := range rows {
		out[i] = media.ShowFiles{ID: r.ID, Title: r.Title, OriginalTitle: r.OriginalTitle, FilePaths: r.FilePaths}
	}
	return out, nil
}

func (a *mediaAdapter) ListTitlesInFolder(ctx context.Context, libraryID uuid.UUID, folderPrefix string) ([]media.FolderTitle, error) {
	rows, err := a.q.ListTitlesInFolder(ctx, gen.ListTitlesInFolderParams{LibraryID: libraryID, FolderPrefix: likeEscape(folderPrefix)})
	if err != nil {
		return nil, err
	}
	out := make([]media.FolderTitle, len(rows))
	for i, r := range rows {
		out[i] = media.FolderTitle{ID: r.ID, Title: r.Title, OriginalTitle: r.OriginalTitle, Year: int32PtrToIntPtr(r.Year), FilePath: r.FilePath}
	}
	return out, nil
}

func (a *mediaAdapter) ListSharedArt(ctx context.Context) ([]media.SharedArt, error) {
	rows, err := a.q.ListSharedArt(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]media.SharedArt, len(rows))
	for i, r := range rows {
		out[i] = media.SharedArt{ItemID: r.ID, LibraryID: r.LibraryID, Kind: r.Kind, Path: r.Path, AttemptedAt: pgtimeTZ(r.LastEnrichAttemptedAt)}
	}
	return out, nil
}

func (a *mediaAdapter) ListShowFiles(ctx context.Context, libraryID uuid.UUID) ([]media.ShowFiles, error) {
	rows, err := a.q.ListShowFiles(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.ShowFiles, len(rows))
	for i, r := range rows {
		out[i] = media.ShowFiles{ID: r.ID, Title: r.Title, OriginalTitle: r.OriginalTitle, FilePaths: r.FilePaths, EpisodeIDs: r.EpisodeIds}
	}
	return out, nil
}

func (a *mediaAdapter) ListItemsWithSeveralFiles(ctx context.Context, libraryID uuid.UUID) ([]media.ItemFiles, error) {
	rows, err := a.q.ListItemsWithSeveralFiles(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.ItemFiles, len(rows))
	for i, r := range rows {
		out[i] = media.ItemFiles{ID: r.ID, Type: r.Type, Index: int32PtrToIntPtr(r.Index), FilePaths: r.FilePaths, FileHashes: r.FileHashes}
	}
	return out, nil
}

func (a *mediaAdapter) ListAlbumSongs(ctx context.Context, albums []uuid.UUID) ([]media.AlbumTrack, error) {
	rows, err := a.q.ListAlbumSongs(ctx, albums)
	if err != nil {
		return nil, err
	}
	number := func(n *int32) int {
		if n == nil {
			return 0
		}
		return int(*n)
	}
	out := make([]media.AlbumTrack, len(rows))
	for i, r := range rows {
		out[i] = media.AlbumTrack{AlbumID: r.AlbumID, TrackID: r.TrackID, AlbumSong: media.AlbumSong{
			Path: r.FilePath, Title: r.Title, Disc: number(r.DiscNumber), Number: number(r.Index), Year: number(r.Year),
			ReleaseGroup: r.MusicbrainzReleaseGroupID.Bytes, // all zero for NULL
		}}
		if ms := r.DurationMs; ms != nil {
			out[i].Length = func() time.Duration { return time.Duration(*ms) * time.Millisecond }
		}
	}
	return out, nil
}

func (a *mediaAdapter) ListAlbumsWithSongs(ctx context.Context, libraryID uuid.UUID, artist, title string, titles []string) ([]media.KnownAlbum, error) {
	rows, err := a.q.ListAlbumsWithSongs(ctx, gen.ListAlbumsWithSongsParams{LibraryID: libraryID, Artist: artist, Title: title, Titles: titles})
	if err != nil {
		return nil, err
	}
	out := make([]media.KnownAlbum, len(rows))
	for i, r := range rows {
		out[i] = media.KnownAlbum{ID: r.ID, Title: r.Title, ArtistID: r.ArtistID, Artist: r.Artist}
	}
	return out, nil
}

func (a *mediaAdapter) ListKnownFiles(ctx context.Context, paths []string) (map[string]bool, error) {
	rows, err := a.q.ListKnownFiles(ctx, paths)
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool, len(rows))
	for _, r := range rows {
		known[r.FilePath] = r.Renamed
	}
	return known, nil
}

func (a *mediaAdapter) ListUnevenAlbums(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	return a.q.ListUnevenAlbums(ctx, libraryID)
}

func (a *mediaAdapter) RemeasureAlbumsOf(ctx context.Context, paths []string) error {
	return a.q.RemeasureAlbumsOf(ctx, paths)
}

func (a *mediaAdapter) ListAlbumsDatedLikeAnother(ctx context.Context, libraryID uuid.UUID) ([]media.AlbumPair, error) {
	rows, err := a.q.ListAlbumsDatedLikeAnother(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.AlbumPair, len(rows))
	for i, r := range rows {
		out[i] = media.AlbumPair{ID: r.ID, OtherID: r.OtherID}
	}
	return out, nil
}

func (a *mediaAdapter) LeaveEventCollections(ctx context.Context, itemID uuid.UUID, events []string) error {
	return a.q.LeaveEventCollections(ctx, gen.LeaveEventCollectionsParams{MediaItemID: itemID, Events: events})
}

func (a *mediaAdapter) FindTopLevelItemsByTitleFlexible(ctx context.Context, libraryID uuid.UUID, itemType, title string) ([]media.Item, error) {
	rows, err := a.q.FindTopLevelItemsByTitleFlexible(ctx, gen.FindTopLevelItemsByTitleFlexibleParams{
		LibraryID: libraryID,
		Type:      itemType,
		Lower:     title,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.Item, len(rows))
	for i, r := range rows {
		out[i] = itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
			r.OriginalTitle, r.Year, r.Summary, r.Tagline,
			r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
			r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
			r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
			r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
	}
	return out, nil
}

func (a *mediaAdapter) ListDuplicateTopLevelItems(ctx context.Context, itemType string, libraryID *uuid.UUID) ([]media.DuplicatePair, error) {
	var libParam pgtype.UUID
	if libraryID != nil {
		libParam = pgtype.UUID{Bytes: [16]byte(*libraryID), Valid: true}
	}
	rows, err := a.q.ListDuplicateTopLevelItems(ctx, gen.ListDuplicateTopLevelItemsParams{
		Type:      itemType,
		LibraryID: libParam,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.DuplicatePair, len(rows))
	for i, r := range rows {
		out[i] = media.DuplicatePair{LoserID: r.LoserID, SurvivorID: r.SurvivorID}
	}
	return out, nil
}

func (a *mediaAdapter) ListDuplicateChildItems(ctx context.Context, itemType string, parentID *uuid.UUID) ([]media.DuplicatePair, error) {
	var parentParam pgtype.UUID
	if parentID != nil {
		parentParam = pgtype.UUID{Bytes: [16]byte(*parentID), Valid: true}
	}
	rows, err := a.q.ListDuplicateChildItems(ctx, gen.ListDuplicateChildItemsParams{
		Type:     itemType,
		ParentID: parentParam,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.DuplicatePair, len(rows))
	for i, r := range rows {
		out[i] = media.DuplicatePair{LoserID: r.LoserID, SurvivorID: r.SurvivorID}
	}
	return out, nil
}

func (a *mediaAdapter) RestoreMergedAudiobooks(ctx context.Context, libraryID uuid.UUID) ([]string, error) {
	rows, err := a.q.RestoreMergedAudiobooks(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Author
	}
	return out, nil
}

func (a *mediaAdapter) ForceReimportAudiobookFiles(ctx context.Context, libraryID uuid.UUID, authors []string) (int64, error) {
	return a.q.ForceReimportAudiobookFiles(ctx, gen.ForceReimportAudiobookFilesParams{LibraryID: libraryID, Authors: authors})
}

func (a *mediaAdapter) ListAudiobooksOfOneTitle(ctx context.Context, libraryID uuid.UUID) ([]media.ShelvedBook, error) {
	rows, err := a.q.ListAudiobooksOfOneTitle(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.ShelvedBook, len(rows))
	for i, r := range rows {
		out[i] = media.ShelvedBook{
			ID: r.ID, Author: r.Author, Series: r.Series, AuthorID: r.AuthorID.Bytes, SeriesID: r.SeriesID.Bytes, // all zero for NULL
			FirstAuthor: r.FirstAuthor, Year: int32PtrToIntPtr(r.Year), TitleKey: r.TitleKey,
		}
	}
	return out, nil
}

func (a *mediaAdapter) ListAudiobooksOfOneFolder(ctx context.Context, libraryID uuid.UUID) ([]media.DuplicatePair, error) {
	rows, err := a.q.ListAudiobooksOfOneFolder(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.DuplicatePair, len(rows))
	for i, r := range rows {
		out[i] = media.DuplicatePair{LoserID: r.LoserID, SurvivorID: r.SurvivorID}
	}
	return out, nil
}

func (a *mediaAdapter) ListSpreadAudiobooks(ctx context.Context, libraryID uuid.UUID) ([]media.AudiobookFile, error) {
	rows, err := a.q.ListSpreadAudiobooks(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.AudiobookFile, len(rows))
	for i, r := range rows {
		out[i] = media.AudiobookFile{BookID: r.BookID, ItemID: r.ItemID, FileID: r.FileID, Number: int32PtrToIntPtr(r.Index), Path: r.FilePath, Since: r.CreatedAt.Time}
	}
	return out, nil
}

func (a *mediaAdapter) ListAudiobookNamesakes(ctx context.Context, libraryID uuid.UUID, titles []string) ([]media.ShelvedBook, error) {
	rows, err := a.q.ListAudiobookNamesakes(ctx, gen.ListAudiobookNamesakesParams{LibraryID: libraryID, Titles: titles})
	if err != nil {
		return nil, err
	}
	out := make([]media.ShelvedBook, len(rows))
	for i, r := range rows {
		out[i] = media.ShelvedBook{
			ID: r.ID, Author: r.Author, Series: r.Series, AuthorID: r.AuthorID.Bytes, SeriesID: r.SeriesID.Bytes,
			FirstAuthor: r.FirstAuthor, SeriesRetitled: r.SeriesRetitled, HiddenAt: r.DeletedAt.Time, // zero for NULL
		}
		for _, number := range r.HiddenChapters {
			out[i].HiddenChapters = append(out[i].HiddenChapters, int(number))
		}
	}
	return out, nil
}

func (a *mediaAdapter) ListRetitledBooks(ctx context.Context, libraryID uuid.UUID) ([]media.RetitledBook, error) {
	rows, err := a.q.ListRetitledBooks(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.RetitledBook, len(rows))
	for i, r := range rows {
		out[i] = media.RetitledBook{ID: r.RetitledID, Type: r.RetitledType, FirstAuthor: r.FirstAuthor,
			File: media.AudiobookFile{BookID: r.BookID, FileID: r.FileID, Path: r.FilePath, Since: r.CreatedAt.Time}}
	}
	return out, nil
}

func (a *mediaAdapter) RestoreAudiobookChapters(ctx context.Context, bookID uuid.UUID, going []uuid.UUID) error {
	return a.q.RestoreAudiobookChapters(ctx, gen.RestoreAudiobookChaptersParams{BookID: bookID, Going: going})
}

func (a *mediaAdapter) ListPhantomAudiobooks(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	return a.q.ListPhantomAudiobooks(ctx, libraryID)
}

func (a *mediaAdapter) ListEmptyBookAuthors(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	return a.q.ListEmptyBookAuthors(ctx, libraryID)
}

func (a *mediaAdapter) ListCollabArtistMerges(ctx context.Context, libraryID *uuid.UUID) ([]media.DuplicatePair, error) {
	var libParam pgtype.UUID
	if libraryID != nil {
		libParam = pgtype.UUID{Bytes: [16]byte(*libraryID), Valid: true}
	}
	rows, err := a.q.ListCollabArtistMerges(ctx, libParam)
	if err != nil {
		return nil, err
	}
	out := make([]media.DuplicatePair, len(rows))
	for i, r := range rows {
		out[i] = media.DuplicatePair{LoserID: r.LoserID, SurvivorID: r.SurvivorID}
	}
	return out, nil
}

func (a *mediaAdapter) ReparentMediaItem(ctx context.Context, id uuid.UUID, newParent *uuid.UUID) error {
	var p pgtype.UUID
	if newParent != nil {
		p = pgtype.UUID{Bytes: [16]byte(*newParent), Valid: true}
	}
	return a.q.ReparentMediaItem(ctx, gen.ReparentMediaItemParams{ID: id, ParentID: p})
}

func (a *mediaAdapter) MoveEpisode(ctx context.Context, id, seasonID uuid.UUID, title string) error {
	return a.q.MoveEpisode(ctx, gen.MoveEpisodeParams{ID: id, SeasonID: pgtype.UUID{Bytes: seasonID, Valid: true}, Title: title})
}

func (a *mediaAdapter) RefileMusicItem(ctx context.Context, id uuid.UUID, p media.CreateItemParams) error {
	return a.q.RefileMusicItem(ctx, gen.RefileMusicItemParams{
		ID:                        id,
		ParentID:                  uuidPtrToPgtype(p.ParentID),
		Title:                     p.Title,
		SortTitle:                 p.SortTitle,
		Index:                     intPtrToInt32Ptr(p.Index),
		DiscNumber:                intPtrToInt32Ptr(p.DiscNumber),
		MusicbrainzID:             uuidPtrToPgtype(p.MusicBrainzID),
		MusicbrainzReleaseID:      uuidPtrToPgtype(p.MusicBrainzReleaseID),
		MusicbrainzReleaseGroupID: uuidPtrToPgtype(p.MusicBrainzReleaseGroupID),
		MusicbrainzArtistID:       uuidPtrToPgtype(p.MusicBrainzArtistID),
		MusicbrainzAlbumArtistID:  uuidPtrToPgtype(p.MusicBrainzAlbumArtistID),
	})
}

func (a *mediaAdapter) RefileBookItem(ctx context.Context, id uuid.UUID, p media.CreateItemParams) error {
	return a.q.RefileBookItem(ctx, gen.RefileBookItemParams{
		ID:            id,
		ParentID:      uuidPtrToPgtype(p.ParentID),
		Title:         p.Title,
		SortTitle:     p.SortTitle,
		OriginalTitle: p.OriginalTitle,
		Number:        intPtrToInt32Ptr(p.Number),
	})
}

func (a *mediaAdapter) IsBookRenamed(ctx context.Context, older, newer uuid.UUID) (bool, error) {
	return a.q.IsBookRenamed(ctx, gen.IsBookRenamedParams{OlderID: older, NewerID: newer})
}

func (a *mediaAdapter) MoveListening(ctx context.Context, from, to uuid.UUID) error {
	return a.q.MoveListening(ctx, gen.MoveListeningParams{FromID: from, ToID: to})
}

func (a *mediaAdapter) ListFilePathsBelow(ctx context.Context, itemID uuid.UUID) ([]string, error) {
	return a.q.ListFilePathsBelow(ctx, itemID)
}

func (a *mediaAdapter) RenameArtist(ctx context.Context, id uuid.UUID, p media.CreateItemParams) (bool, error) {
	n, err := a.q.RenameArtist(ctx, gen.RenameArtistParams{
		ID:                  id,
		Title:               p.Title,
		SortTitle:           p.SortTitle,
		MusicbrainzID:       uuidPtrToPgtype(p.MusicBrainzID),
		MusicbrainzArtistID: uuidPtrToPgtype(p.MusicBrainzArtistID),
	})
	return n > 0, err
}

func (a *mediaAdapter) IsArtistRenamed(ctx context.Context, older, newer uuid.UUID) (bool, error) {
	return a.q.IsArtistRenamed(ctx, gen.IsArtistRenamedParams{OlderID: older, NewerID: newer})
}

func (a *mediaAdapter) ListRetitledArtists(ctx context.Context, libraryID uuid.UUID) ([]media.RetitledArtist, error) {
	rows, err := a.q.ListRetitledArtists(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	var artists []media.RetitledArtist
	for _, r := range rows {
		if n := len(artists); n == 0 || artists[n-1].ID != r.ID {
			artists = append(artists, media.RetitledArtist{ID: r.ID})
		}
		last := &artists[len(artists)-1]
		last.FilePaths = append(last.FilePaths, r.FilePath)
	}
	return artists, nil
}

func (a *mediaAdapter) ReparentMediaFilesByItem(ctx context.Context, fromItemID, toItemID uuid.UUID) error {
	return a.q.ReparentMediaFilesByItem(ctx, gen.ReparentMediaFilesByItemParams{
		MediaItemID:   fromItemID,
		MediaItemID_2: toItemID,
	})
}

func (a *mediaAdapter) GetMediaFile(ctx context.Context, id uuid.UUID) (media.File, error) {
	f, err := a.q.GetMediaFile(ctx, id)
	if err != nil {
		return media.File{}, err
	}
	return genMediaFileToFile(f), nil
}

func (a *mediaAdapter) GetMediaFileByPath(ctx context.Context, path string) (media.File, error) {
	f, err := a.q.GetMediaFileByPath(ctx, path)
	if err != nil {
		return media.File{}, err
	}
	return genMediaFileToFile(f), nil
}

func (a *mediaAdapter) ListRememberedItems(ctx context.Context, libraryID uuid.UUID) ([]media.RememberedItem, error) {
	rows, err := a.q.ListRememberedItems(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.RememberedItem, len(rows))
	for i, r := range rows {
		out[i] = media.RememberedItem{
			ID: r.ID, Type: r.Type, Title: r.Title, OriginalTitle: r.OriginalTitle, Year: int32PtrToIntPtr(r.Year),
			Index: int32PtrToIntPtr(r.Index), DiscNumber: int32PtrToIntPtr(r.DiscNumber), TMDBID: int32PtrToIntPtr(r.TmdbID),
			DurationMS: r.DurationMs, TitleEdited: r.TitleEdited, FilePaths: r.FilePaths,
		}
		if r.MusicbrainzReleaseGroupID.Valid {
			group := uuid.UUID(r.MusicbrainzReleaseGroupID.Bytes)
			out[i].ReleaseGroup = &group
		}
		if r.ParentID.Valid {
			parent := uuid.UUID(r.ParentID.Bytes)
			out[i].ParentID = &parent
		}
	}
	return out, nil
}

func (a *mediaAdapter) ListItemFilePaths(ctx context.Context, libraryID uuid.UUID, itemType string) ([]media.RememberedItem, error) {
	rows, err := a.q.ListItemFilePaths(ctx, gen.ListItemFilePathsParams{LibraryID: libraryID, Type: itemType})
	if err != nil {
		return nil, err
	}
	out := make([]media.RememberedItem, len(rows))
	for i, r := range rows {
		out[i] = media.RememberedItem{ID: r.ID, Type: r.Type, TMDBID: int32PtrToIntPtr(r.TmdbID), FilePaths: r.FilePaths}
	}
	return out, nil
}

func (a *mediaAdapter) ListVersionsOfItems(ctx context.Context, itemIDs []uuid.UUID) ([]media.FileRef, error) {
	rows, err := a.q.ListVersionsOfItems(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	out := make([]media.FileRef, len(rows))
	for i, r := range rows {
		out[i] = media.FileRef{ID: r.ID, MediaItemID: r.MediaItemID, FilePath: r.FilePath}
	}
	return out, nil
}

func (a *mediaAdapter) ListFilesWithHash(ctx context.Context, libraryID uuid.UUID, hash, pathEnd string) ([]media.File, error) {
	rows, err := a.q.ListFilesWithHash(ctx, gen.ListFilesWithHashParams{LibraryID: libraryID, FileHash: &hash, PathEnd: pathEnd})
	if err != nil {
		return nil, err
	}
	out := make([]media.File, len(rows))
	for i, r := range rows {
		out[i] = media.File{ID: r.ID, MediaItemID: r.MediaItemID, FilePath: r.FilePath, Status: r.Status}
	}
	return out, nil
}

func (a *mediaAdapter) MoveMissingFile(ctx context.Context, id uuid.UUID, oldPath, newPath string) (media.File, error) {
	f, err := a.q.MoveMissingFile(ctx, gen.MoveMissingFileParams{ID: id, OldPath: oldPath, NewPath: newPath})
	if err != nil {
		return media.File{}, err
	}
	return genMediaFileToFile(f), nil
}

func (a *mediaAdapter) ListMediaFilesForItem(ctx context.Context, itemID uuid.UUID) ([]media.File, error) {
	fs, err := a.q.ListMediaFilesForItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	out := make([]media.File, len(fs))
	for i, f := range fs {
		out[i] = genMediaFileToFile(f)
	}
	return out, nil
}

func (a *mediaAdapter) CreateMediaFile(ctx context.Context, p media.CreateFileParams) (media.File, error) {
	f, err := a.q.CreateMediaFile(ctx, createFileParamsToGen(p))
	if err != nil {
		return media.File{}, err
	}
	return genMediaFileToFile(f), nil
}

func (a *mediaAdapter) UpdateMediaFilePath(ctx context.Context, id uuid.UUID, newPath string) error {
	return a.q.UpdateMediaFilePath(ctx, gen.UpdateMediaFilePathParams{ID: id, FilePath: newPath})
}

// ClearActiveFileHashesForReprobe NULLs file_hash on active files (optionally
// scoped to one library) so the next scan re-probes them and re-persists
// technical metadata. Backs the reprobe-metadata maintenance endpoint.
func (a *mediaAdapter) ClearActiveFileHashesForReprobe(ctx context.Context, libraryID *uuid.UUID) (int64, error) {
	var libParam pgtype.UUID
	if libraryID != nil {
		libParam = pgtype.UUID{Bytes: [16]byte(*libraryID), Valid: true}
	}
	return a.q.ClearActiveFileHashesForReprobe(ctx, libParam)
}

func (a *mediaAdapter) UpdateMediaFileTechnicalMetadata(ctx context.Context, id uuid.UUID, p media.CreateFileParams) error {
	return a.q.UpdateMediaFileTechnicalMetadata(ctx, gen.UpdateMediaFileTechnicalMetadataParams{
		ID:              id,
		Container:       p.Container,
		VideoCodec:      p.VideoCodec,
		AudioCodec:      p.AudioCodec,
		ResolutionW:     intPtrToInt32Ptr(p.ResolutionW),
		ResolutionH:     intPtrToInt32Ptr(p.ResolutionH),
		Bitrate:         p.Bitrate,
		HdrType:         p.HDRType,
		DvProfile:       intPtrToInt16Ptr(p.DVProfile),
		FrameRate:       float64PtrToNumeric(p.FrameRate),
		AudioStreams:    p.AudioStreams,
		SubtitleStreams: p.SubtitleStreams,
		Chapters:        p.Chapters,
		DurationMs:      p.DurationMS,
		VideoBitDepth:   intPtrToInt32Ptr(p.VideoBitDepth),
		VideoProfile:    p.VideoProfile,
		VideoLevel:      intPtrToInt32Ptr(p.VideoLevel),
		Edition:         p.Edition,
		PartIndex:       intPtrToInt16Ptr(p.PartIndex),
		FileSize:        p.FileSize,
		FileHash:        p.FileHash,
	})
}

func (a *mediaAdapter) UpdateMediaFileSize(ctx context.Context, id uuid.UUID, size int64) error {
	return a.q.UpdateMediaFileSize(ctx, gen.UpdateMediaFileSizeParams{ID: id, FileSize: size})
}

func (a *mediaAdapter) UpdateMediaFileNaming(ctx context.Context, id uuid.UUID, edition *string, partIndex *int) error {
	return a.q.UpdateMediaFileNaming(ctx, gen.UpdateMediaFileNamingParams{
		ID:        id,
		Edition:   edition,
		PartIndex: intPtrToInt16Ptr(partIndex),
	})
}

func (a *mediaAdapter) UpdateMediaFileReplayGain(ctx context.Context, id uuid.UUID, rg media.ReplayGain) error {
	return a.q.UpdateMediaFileReplayGain(ctx, gen.UpdateMediaFileReplayGainParams{
		ID:                  id,
		ReplaygainTrackGain: float64PtrToNumeric(rg.TrackGain),
		ReplaygainTrackPeak: float64PtrToNumeric(rg.TrackPeak),
		ReplaygainAlbumGain: float64PtrToNumeric(rg.AlbumGain),
		ReplaygainAlbumPeak: float64PtrToNumeric(rg.AlbumPeak),
		ReplaygainSource:    rg.Source,
	})
}

func (a *mediaAdapter) UpdateMediaFileDynamicRange(ctx context.Context, id uuid.UUID, hdrType *string, dvProfile *int) error {
	return a.q.UpdateMediaFileDynamicRange(ctx, gen.UpdateMediaFileDynamicRangeParams{
		ID:        id,
		HdrType:   hdrType,
		DvProfile: intPtrToInt16Ptr(dvProfile),
	})
}

func (a *mediaAdapter) UpdateMediaFileIntegrity(ctx context.Context, id uuid.UUID, status string, detail *string) error {
	return a.q.UpdateMediaFileIntegrity(ctx, gen.UpdateMediaFileIntegrityParams{
		ID:              id,
		IntegrityStatus: status,
		IntegrityDetail: detail,
	})
}

func (a *mediaAdapter) ListFilesForIntegrityCheck(ctx context.Context, libraryID *uuid.UUID, limit int32) ([]media.File, error) {
	var libParam pgtype.UUID
	if libraryID != nil {
		libParam = pgtype.UUID{Bytes: [16]byte(*libraryID), Valid: true}
	}
	fs, err := a.q.ListFilesForIntegrityCheck(ctx, gen.ListFilesForIntegrityCheckParams{
		LibraryID: libParam,
		Lim:       limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.File, len(fs))
	for i, f := range fs {
		out[i] = genMediaFileToFile(f)
	}
	return out, nil
}

func (a *mediaAdapter) CountFilesForIntegrityCheck(ctx context.Context, libraryID *uuid.UUID) (int64, error) {
	var libParam pgtype.UUID
	if libraryID != nil {
		libParam = pgtype.UUID{Bytes: [16]byte(*libraryID), Valid: true}
	}
	return a.q.CountFilesForIntegrityCheck(ctx, libParam)
}

func (a *mediaAdapter) MarkMediaFileMissing(ctx context.Context, id uuid.UUID) error {
	return a.q.MarkMediaFileMissing(ctx, id)
}

func (a *mediaAdapter) MarkMediaFileActive(ctx context.Context, id uuid.UUID) error {
	return a.q.MarkMediaFileActive(ctx, id)
}

func (a *mediaAdapter) ClearMediaFileScannedAt(ctx context.Context, id uuid.UUID) error {
	return a.q.ClearMediaFileScannedAt(ctx, id)
}

func (a *mediaAdapter) HardDeleteMediaFile(ctx context.Context, id uuid.UUID) (int64, error) {
	return a.q.HardDeleteMediaFile(ctx, id)
}

func (a *mediaAdapter) UpdateMediaFileItemID(ctx context.Context, id uuid.UUID, itemID uuid.UUID) error {
	return a.q.UpdateMediaFileItemID(ctx, gen.UpdateMediaFileItemIDParams{ID: id, MediaItemID: itemID})
}

func (a *mediaAdapter) ListActiveFilesForLibrary(ctx context.Context, libraryID uuid.UUID) ([]media.File, error) {
	fs, err := a.q.ListActiveFilesForLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.File, len(fs))
	for i, f := range fs {
		out[i] = genMediaFileToFile(f)
	}
	return out, nil
}

func (a *mediaAdapter) ListFileScanSnapshotsForLibrary(ctx context.Context, libraryID uuid.UUID) ([]media.FileScanSnapshot, error) {
	rows, err := a.q.ListFileScanSnapshotsForLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.FileScanSnapshot, len(rows))
	for i, r := range rows {
		out[i] = media.FileScanSnapshot{
			ID:             r.ID,
			MediaItemID:    r.MediaItemID,
			FilePath:       r.FilePath,
			FileSize:       r.FileSize,
			FileHash:       r.FileHash,
			Status:         r.Status,
			ScannedAt:      r.ScannedAt.Time,
			DurationMS:     r.DurationMs,
			HDRType:        r.HdrType,
			DVProfile:      snapshotSmallInt(r.DvProfile),
			Edition:        r.Edition,
			PartIndex:      snapshotSmallInt(r.PartIndex),
			CreditsScanned: r.CreditsScanned,
			Probed:         r.Probed,
		}
	}
	return out, nil
}

func (a *mediaAdapter) ListActiveFileRefsForLibrary(ctx context.Context, libraryID uuid.UUID) ([]media.FileRef, error) {
	rows, err := a.q.ListActiveFileRefsForLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.FileRef, len(rows))
	for i, r := range rows {
		out[i] = media.FileRef{ID: r.ID, MediaItemID: r.MediaItemID, FilePath: r.FilePath}
	}
	return out, nil
}

// snapshotSmallInt widens a nullable smallint column (dv_profile, part_index)
// to the domain's *int.
func snapshotSmallInt(v *int16) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

func (a *mediaAdapter) GetMediaItemEnrichAttemptedAt(ctx context.Context, id uuid.UUID) (*time.Time, error) {
	ts, err := a.q.GetMediaItemEnrichAttemptedAt(ctx, id)
	if err != nil {
		return nil, err
	}
	return pgtimeTZ(ts), nil
}

func (a *mediaAdapter) TouchMediaItemEnrichAttempt(ctx context.Context, id uuid.UUID) error {
	return a.q.TouchMediaItemEnrichAttempt(ctx, id)
}

func (a *mediaAdapter) ClearMediaItemEnrichAttempt(ctx context.Context, id uuid.UUID) error {
	return a.q.ClearMediaItemEnrichAttempt(ctx, id)
}

func (a *mediaAdapter) SoftDeleteItemsWithNoActiveFiles(ctx context.Context, libraryID uuid.UUID) error {
	return a.q.SoftDeleteItemsWithNoActiveFiles(ctx, libraryID)
}

func (a *mediaAdapter) SoftDeleteEmptyContainerItems(ctx context.Context, libraryID uuid.UUID) error {
	return a.q.SoftDeleteEmptyContainerItems(ctx, libraryID)
}

func (a *mediaAdapter) SoftDeleteItemsWithNoActiveFilesIn(ctx context.Context, libraryID uuid.UUID, itemIDs []uuid.UUID) error {
	return a.q.SoftDeleteItemsWithNoActiveFilesIn(ctx, gen.SoftDeleteItemsWithNoActiveFilesInParams{LibraryID: libraryID, ItemIds: itemIDs})
}

func (a *mediaAdapter) SoftDeleteEmptyContainerItemsIn(ctx context.Context, libraryID uuid.UUID, itemIDs []uuid.UUID) error {
	return a.q.SoftDeleteEmptyContainerItemsIn(ctx, gen.SoftDeleteEmptyContainerItemsInParams{LibraryID: libraryID, ItemIds: itemIDs})
}

func (a *mediaAdapter) ListDuplicateTopLevelItemsIn(ctx context.Context, itemType string, libraryID uuid.UUID, itemIDs []uuid.UUID) ([]media.DuplicatePair, error) {
	rows, err := a.q.ListDuplicateTopLevelItemsIn(ctx, gen.ListDuplicateTopLevelItemsInParams{
		ItemType: itemType, LibraryID: libraryID, ItemIds: itemIDs,
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.DuplicatePair, len(rows))
	for i, r := range rows {
		out[i] = media.DuplicatePair{LoserID: r.LoserID, SurvivorID: r.SurvivorID}
	}
	return out, nil
}

func (a *mediaAdapter) ListScopeAncestors(ctx context.Context, libraryID uuid.UUID, itemType string, itemIDs []uuid.UUID) ([]uuid.UUID, error) {
	return a.q.ListScopeAncestors(ctx, gen.ListScopeAncestorsParams{LibraryID: libraryID, ItemType: itemType, ItemIds: itemIDs})
}

func (a *mediaAdapter) UpsertEventCollection(ctx context.Context, libraryID uuid.UUID, name string) (uuid.UUID, error) {
	row, err := a.q.UpsertEventCollection(ctx, gen.UpsertEventCollectionParams{
		LibraryID: pgtype.UUID{Bytes: [16]byte(libraryID), Valid: true},
		Name:      name,
	})
	if err != nil {
		return uuid.Nil, err
	}
	return row.ID, nil
}

func (a *mediaAdapter) AddItemToCollection(ctx context.Context, collectionID, mediaItemID uuid.UUID) error {
	_, err := a.q.AddCollectionItem(ctx, gen.AddCollectionItemParams{
		CollectionID: collectionID,
		MediaItemID:  mediaItemID,
	})
	// AddCollectionItem uses ON CONFLICT DO NOTHING, so the RETURNING
	// clause yields no row when the pair already exists. pgx surfaces
	// that as ErrNoRows; treat it as a successful no-op since the
	// caller's intent ("ensure this item is in the collection") is
	// already satisfied.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func (a *mediaAdapter) ListEventCollectionsForLibrary(ctx context.Context, libraryID uuid.UUID) ([]media.EventCollection, error) {
	rows, err := a.q.ListEventCollectionsForLibrary(ctx, pgtype.UUID{Bytes: [16]byte(libraryID), Valid: true})
	if err != nil {
		return nil, err
	}
	out := make([]media.EventCollection, 0, len(rows))
	for _, r := range rows {
		var libID uuid.UUID
		if r.LibraryID.Valid {
			libID = uuid.UUID(r.LibraryID.Bytes)
		}
		out = append(out, media.EventCollection{
			ID:         r.ID,
			LibraryID:  libID,
			Name:       r.Name,
			PosterPath: r.PosterPath,
		})
	}
	return out, nil
}

func (a *mediaAdapter) UpsertPhotoMetadata(ctx context.Context, p media.PhotoMetadataParams) error {
	return a.q.UpsertPhotoMetadata(ctx, photoMetadataParamsToGen(p))
}

func (a *mediaAdapter) GetPhotoMetadata(ctx context.Context, itemID uuid.UUID) (*media.PhotoMetadata, error) {
	row, err := a.q.GetPhotoMetadata(ctx, itemID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, media.ErrNotFound
		}
		return nil, err
	}
	out := &media.PhotoMetadata{
		ItemID:        row.ItemID,
		CameraMake:    row.CameraMake,
		CameraModel:   row.CameraModel,
		LensModel:     row.LensModel,
		FocalLengthMM: row.FocalLengthMm,
		Aperture:      row.Aperture,
		ShutterSpeed:  row.ShutterSpeed,
		ISO:           row.Iso,
		Flash:         row.Flash,
		Orientation:   row.Orientation,
		Width:         row.Width,
		Height:        row.Height,
		GPSLat:        row.GpsLat,
		GPSLon:        row.GpsLon,
		GPSAlt:        row.GpsAlt,
	}
	if row.TakenAt.Valid {
		t := row.TakenAt.Time
		out.TakenAt = &t
	}
	return out, nil
}

func (a *mediaAdapter) ListPhotosByLibrary(ctx context.Context, p media.ListPhotosParams) ([]media.PhotoListItem, error) {
	rows, err := a.q.ListPhotosByLibrary(ctx, gen.ListPhotosByLibraryParams{
		LibraryID:     p.LibraryID,
		Limit:         p.Limit,
		Offset:        p.Offset,
		From:          tsOrNull(p.From),
		To:            tsOrNull(p.To),
		MaxRatingRank: intPtrToInt32Ptr(p.MaxRatingRank),
		BlockedLabels: p.Labels.BlockedArg(),
		AllowedLabels: p.Labels.AllowedArg(),
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.PhotoListItem, len(rows))
	for i, r := range rows {
		item := media.PhotoListItem{
			ID:          r.ID,
			LibraryID:   r.LibraryID,
			Title:       r.Title,
			PosterPath:  r.PosterPath,
			CameraMake:  r.CameraMake,
			CameraModel: r.CameraModel,
			Width:       r.Width,
			Height:      r.Height,
			Orientation: r.Orientation,
		}
		if r.CreatedAt.Valid {
			item.CreatedAt = r.CreatedAt.Time
		}
		if r.UpdatedAt.Valid {
			item.UpdatedAt = r.UpdatedAt.Time
		}
		if r.TakenAt.Valid {
			t := r.TakenAt.Time
			item.TakenAt = &t
		}
		out[i] = item
	}
	return out, nil
}

func (a *mediaAdapter) CountPhotosByLibrary(ctx context.Context, p media.ListPhotosParams) (int64, error) {
	return a.q.CountPhotosByLibrary(ctx, gen.CountPhotosByLibraryParams{
		LibraryID:     p.LibraryID,
		From:          tsOrNull(p.From),
		To:            tsOrNull(p.To),
		MaxRatingRank: intPtrToInt32Ptr(p.MaxRatingRank),
		BlockedLabels: p.Labels.BlockedArg(),
		AllowedLabels: p.Labels.AllowedArg(),
	})
}

func (a *mediaAdapter) ListPhotoTimelineBuckets(ctx context.Context, libraryID uuid.UUID, maxRatingRank *int, labels itemlabel.Filter) ([]media.PhotoTimelineBucket, error) {
	rows, err := a.q.ListPhotoTimelineBuckets(ctx, gen.ListPhotoTimelineBucketsParams{
		LibraryID:     libraryID,
		MaxRatingRank: intPtrToInt32Ptr(maxRatingRank),
		BlockedLabels: labels.BlockedArg(),
		AllowedLabels: labels.AllowedArg(),
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.PhotoTimelineBucket, len(rows))
	for i, r := range rows {
		out[i] = media.PhotoTimelineBucket{
			Year:  r.Year,
			Month: r.Month,
			Count: r.Count,
		}
	}
	return out, nil
}

func (a *mediaAdapter) ListPhotoMapPoints(ctx context.Context, p media.ListPhotoMapPointsParams) ([]media.PhotoMapPoint, error) {
	rows, err := a.q.ListPhotoMapPoints(ctx, gen.ListPhotoMapPointsParams{
		LibraryID:     p.LibraryID,
		Limit:         p.Limit,
		MinLat:        p.MinLat,
		MaxLat:        p.MaxLat,
		MinLon:        p.MinLon,
		MaxLon:        p.MaxLon,
		MaxRatingRank: intPtrToInt32Ptr(p.MaxRatingRank),
		BlockedLabels: p.Labels.BlockedArg(),
		AllowedLabels: p.Labels.AllowedArg(),
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.PhotoMapPoint, 0, len(rows))
	for _, r := range rows {
		// gps_lat/lon are NOT NULL filtered in SQL — but the generated row
		// still types them as *float64 because the column is nullable. Skip
		// the row defensively if either is unexpectedly nil rather than
		// dereferencing a nil pointer.
		if r.GpsLat == nil || r.GpsLon == nil {
			continue
		}
		var takenAt *time.Time
		if r.TakenAt.Valid {
			t := r.TakenAt.Time
			takenAt = &t
		}
		out = append(out, media.PhotoMapPoint{
			ID:         r.ID,
			LibraryID:  r.LibraryID,
			Title:      r.Title,
			PosterPath: r.PosterPath,
			Lat:        *r.GpsLat,
			Lon:        *r.GpsLon,
			TakenAt:    takenAt,
			CreatedAt:  r.CreatedAt.Time,
		})
	}
	return out, nil
}

func (a *mediaAdapter) CountPhotoMapPoints(ctx context.Context, libraryID uuid.UUID, maxRatingRank *int, labels itemlabel.Filter) (int64, error) {
	return a.q.CountPhotoMapPoints(ctx, gen.CountPhotoMapPointsParams{
		LibraryID:     libraryID,
		MaxRatingRank: intPtrToInt32Ptr(maxRatingRank),
		BlockedLabels: labels.BlockedArg(),
		AllowedLabels: labels.AllowedArg(),
	})
}

// tsOrNull converts an optional time pointer into the pgtype.Timestamptz
// that sqlc.narg generates as the bind parameter. nil → invalid (NULL).
func tsOrNull(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

func photoMetadataParamsToGen(p media.PhotoMetadataParams) gen.UpsertPhotoMetadataParams {
	out := gen.UpsertPhotoMetadataParams{
		ItemID:        p.ItemID,
		CameraMake:    p.CameraMake,
		CameraModel:   p.CameraModel,
		LensModel:     p.LensModel,
		FocalLengthMm: p.FocalLengthMM,
		Aperture:      p.Aperture,
		ShutterSpeed:  p.ShutterSpeed,
		Iso:           p.ISO,
		Flash:         p.Flash,
		Orientation:   p.Orientation,
		Width:         p.Width,
		Height:        p.Height,
		GpsLat:        p.GPSLat,
		GpsLon:        p.GPSLon,
		GpsAlt:        p.GPSAlt,
		RawExif:       p.RawEXIF,
	}
	if p.TakenAt != nil {
		out.TakenAt = pgtype.Timestamptz{Time: *p.TakenAt, Valid: true}
	}
	return out
}

func (a *mediaAdapter) ListMissingFilesOlderThan(ctx context.Context, libraryID uuid.UUID, before time.Time) ([]media.File, error) {
	fs, err := a.q.ListMissingFilesOlderThan(ctx, gen.ListMissingFilesOlderThanParams{
		LibraryID: libraryID, MissingSince: pgtype.Timestamptz{Time: before, Valid: true},
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.File, len(fs))
	for i, f := range fs {
		out[i] = genMediaFileToFile(f)
	}
	return out, nil
}

// filteredListing names the generated query ListMediaItemsFiltered pages
// through for f's sort and direction; an unknown sort lists by title.
// MediaItemPositionFiltered counts the rows of the same query, so the two
// can't disagree on which listing a sort means.
func filteredListing(f media.FilterParams) string {
	sort := f.Sort
	if sort == "" {
		sort = "title"
	}
	switch sort + "_" + boolDir(f.SortAsc) {
	case "title_desc":
		return "ListMediaItemsByTitleDesc"
	case "year_asc":
		return "ListMediaItemsByYear"
	case "year_desc":
		return "ListMediaItemsByYearDesc"
	case "rating_desc":
		return "ListMediaItemsByRating"
	case "rating_asc":
		return "ListMediaItemsByRatingAsc"
	case "created_at_desc":
		return "ListMediaItemsByDateAdded"
	case "created_at_asc":
		return "ListMediaItemsByDateAddedAsc"
	case "taken_at_desc":
		return "ListMediaItemsByTakenAt"
	case "taken_at_asc":
		return "ListMediaItemsByTakenAtAsc"
	case "artist_asc":
		return "ListMediaItemsByParentTitle"
	case "artist_desc":
		return "ListMediaItemsByParentTitleDesc"
	default: // title_asc and anything unknown
		return "ListMediaItemsByTitle"
	}
}

// filteredListingParams are the arguments every ListMediaItemsBy* query
// takes (their Params types all convert from this one).
func filteredListingParams(libraryID uuid.UUID, itemType string, limit, offset int32, f media.FilterParams) gen.ListMediaItemsByTitleParams {
	return gen.ListMediaItemsByTitleParams{
		LibraryID:     libraryID,
		Type:          itemType,
		Limit:         limit,
		Offset:        offset,
		Genre:         f.Genre,
		YearMin:       intPtrToInt32Ptr(f.YearMin),
		YearMax:       intPtrToInt32Ptr(f.YearMax),
		RatingMin:     float64PtrToNumeric(f.RatingMin),
		MaxRatingRank: intPtrToInt32Ptr(f.MaxRatingRank),
		BlockedLabels: f.Labels.BlockedArg(),
		AllowedLabels: f.Labels.AllowedArg(),
		Watch:         watchFilterPtr(f.Watch),
		WatchUserID:   f.WatchUserID,
	}
}

func (a *mediaAdapter) ListMediaItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32, f media.FilterParams) ([]media.Item, error) {
	p := filteredListingParams(libraryID, itemType, limit, offset, f)

	switch listing := filteredListing(f); listing {
	case "ListMediaItemsByTitle":
		rows, err := a.q.ListMediaItemsByTitle(ctx, p)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredTitleRowToItem), nil

	case "ListMediaItemsByTitleDesc":
		dp := gen.ListMediaItemsByTitleDescParams(p)
		rows, err := a.q.ListMediaItemsByTitleDesc(ctx, dp)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredTitleDescRowToItem), nil

	case "ListMediaItemsByYear":
		yp := gen.ListMediaItemsByYearParams(p)
		rows, err := a.q.ListMediaItemsByYear(ctx, yp)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredYearRowToItem), nil

	case "ListMediaItemsByYearDesc":
		ydp := gen.ListMediaItemsByYearDescParams(p)
		rows, err := a.q.ListMediaItemsByYearDesc(ctx, ydp)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredYearDescRowToItem), nil

	case "ListMediaItemsByRating":
		rp := gen.ListMediaItemsByRatingParams(p)
		rows, err := a.q.ListMediaItemsByRating(ctx, rp)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredRatingRowToItem), nil

	case "ListMediaItemsByRatingAsc":
		rap := gen.ListMediaItemsByRatingAscParams(p)
		rows, err := a.q.ListMediaItemsByRatingAsc(ctx, rap)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredRatingAscRowToItem), nil

	case "ListMediaItemsByDateAdded":
		dap := gen.ListMediaItemsByDateAddedParams(p)
		rows, err := a.q.ListMediaItemsByDateAdded(ctx, dap)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredDateAddedRowToItem), nil

	case "ListMediaItemsByDateAddedAsc":
		daap := gen.ListMediaItemsByDateAddedAscParams(p)
		rows, err := a.q.ListMediaItemsByDateAddedAsc(ctx, daap)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredDateAddedAscRowToItem), nil

	case "ListMediaItemsByTakenAt":
		tap := gen.ListMediaItemsByTakenAtParams(p)
		rows, err := a.q.ListMediaItemsByTakenAt(ctx, tap)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredTakenAtRowToItem), nil

	case "ListMediaItemsByTakenAtAsc":
		taap := gen.ListMediaItemsByTakenAtAscParams(p)
		rows, err := a.q.ListMediaItemsByTakenAtAsc(ctx, taap)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredTakenAtAscRowToItem), nil

	case "ListMediaItemsByParentTitle":
		pp := gen.ListMediaItemsByParentTitleParams(p)
		rows, err := a.q.ListMediaItemsByParentTitle(ctx, pp)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredParentTitleRowToItem), nil

	case "ListMediaItemsByParentTitleDesc":
		pdp := gen.ListMediaItemsByParentTitleDescParams(p)
		rows, err := a.q.ListMediaItemsByParentTitleDesc(ctx, pdp)
		if err != nil {
			return nil, err
		}
		return convertFilteredRows(rows, genFilteredParentTitleDescRowToItem), nil

	default:
		return nil, fmt.Errorf("list media items filtered: no case for %s", listing)
	}
}

// MediaItemPosition is itemID's row in ListMediaItems (the unfiltered
// title listing) and that listing's total, CountMediaItems: the total the
// listing's own pages report.
func (a *mediaAdapter) MediaItemPosition(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID) (media.ListPosition, error) {
	off, err := a.q.PositionInListMediaItems(ctx, libraryID, itemType, itemID)
	if err != nil {
		return media.ListPosition{}, positionErr(err)
	}
	total, err := a.CountMediaItems(ctx, libraryID, itemType)
	if err != nil {
		return media.ListPosition{}, err
	}
	return media.ListPosition{Offset: off, Total: total}, nil
}

// MediaItemPositionFiltered is itemID's row in what ListMediaItemsFiltered
// lists for f (the same query, filters and sort), and that listing's total,
// CountMediaItemsFiltered: the total the listing's own pages report.
func (a *mediaAdapter) MediaItemPositionFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID, f media.FilterParams) (media.ListPosition, error) {
	off, err := a.q.PositionInFilteredListing(ctx, filteredListing(f), filteredListingParams(libraryID, itemType, 0, 0, f), itemID)
	if err != nil {
		return media.ListPosition{}, positionErr(err)
	}
	total, err := a.CountMediaItemsFiltered(ctx, libraryID, itemType, f)
	if err != nil {
		return media.ListPosition{}, err
	}
	return media.ListPosition{Offset: off, Total: total}, nil
}

func positionErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return media.ErrNotFound
	}
	return err
}

func boolDir(asc bool) string {
	if asc {
		return "asc"
	}
	return "desc"
}

func convertFilteredRows[T any](rows []T, conv func(T) media.Item) []media.Item {
	out := make([]media.Item, len(rows))
	for i, r := range rows {
		out[i] = conv(r)
	}
	return out
}

func genFilteredTitleRowToItem(r gen.ListMediaItemsByTitleRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredTitleDescRowToItem(r gen.ListMediaItemsByTitleDescRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredYearRowToItem(r gen.ListMediaItemsByYearRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredYearDescRowToItem(r gen.ListMediaItemsByYearDescRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredRatingRowToItem(r gen.ListMediaItemsByRatingRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredRatingAscRowToItem(r gen.ListMediaItemsByRatingAscRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredDateAddedRowToItem(r gen.ListMediaItemsByDateAddedRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredDateAddedAscRowToItem(r gen.ListMediaItemsByDateAddedAscRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredTakenAtRowToItem(r gen.ListMediaItemsByTakenAtRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredTakenAtAscRowToItem(r gen.ListMediaItemsByTakenAtAscRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredParentTitleRowToItem(r gen.ListMediaItemsByParentTitleRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}
func genFilteredParentTitleDescRowToItem(r gen.ListMediaItemsByParentTitleDescRow) media.Item {
	return itemFromGenFields(r.ID, r.LibraryID, r.Type, r.Title, r.SortTitle,
		r.OriginalTitle, r.Year, r.Summary, r.Tagline,
		r.Rating, r.AudienceRating, r.ContentRating, r.DurationMs,
		r.Genres, r.Tags, r.TmdbID, r.TvdbID, r.ImdbID,
		r.ParentID, r.Index, r.PosterPath, r.FanartPath, r.ThumbPath,
		r.OriginallyAvailableAt, r.CreatedAt, r.UpdatedAt, r.DeletedAt)
}

func (a *mediaAdapter) CountMediaItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, f media.FilterParams) (int64, error) {
	return a.q.CountMediaItemsFiltered(ctx, countFilteredParams(libraryID, itemType, f))
}

func (a *mediaAdapter) ListMediaItemLetters(ctx context.Context, libraryID uuid.UUID, itemType string, f media.FilterParams) ([]media.LetterIndex, error) {
	rows, err := a.q.ListMediaItemLetters(ctx, gen.ListMediaItemLettersParams(countFilteredParams(libraryID, itemType, f)))
	if err != nil {
		return nil, err
	}
	out := make([]media.LetterIndex, len(rows))
	for i, r := range rows {
		out[i] = media.LetterIndex{Letter: r.Letter, FirstRow: r.FirstRow, LastRow: r.LastRow, Count: r.Count}
	}
	return out, nil
}

// countFilteredParams is the filter set CountMediaItemsFiltered and
// ListMediaItemLetters share (the listing's, without sort and page).
func countFilteredParams(libraryID uuid.UUID, itemType string, f media.FilterParams) gen.CountMediaItemsFilteredParams {
	return gen.CountMediaItemsFilteredParams{
		LibraryID:     libraryID,
		Type:          itemType,
		Genre:         f.Genre,
		YearMin:       intPtrToInt32Ptr(f.YearMin),
		YearMax:       intPtrToInt32Ptr(f.YearMax),
		RatingMin:     float64PtrToNumeric(f.RatingMin),
		MaxRatingRank: intPtrToInt32Ptr(f.MaxRatingRank),
		BlockedLabels: f.Labels.BlockedArg(),
		AllowedLabels: f.Labels.AllowedArg(),
		Watch:         watchFilterPtr(f.Watch),
		WatchUserID:   f.WatchUserID,
	}
}

// watchFilterPtr maps FilterParams.Watch ("" = no filter) onto the nullable
// sqlc.narg('watch') the listing queries test with IS NULL.
func watchFilterPtr(w string) *string {
	if w == "" {
		return nil
	}
	return &w
}

func (a *mediaAdapter) ListDistinctGenres(ctx context.Context, libraryID uuid.UUID) ([]string, error) {
	return a.q.ListDistinctGenres(ctx, libraryID)
}

func (a *mediaAdapter) ListGenresWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, maxRatingRank *int, labels itemlabel.Filter) ([]media.GenreCount, error) {
	rows, err := a.q.ListGenresWithCounts(ctx, gen.ListGenresWithCountsParams{
		LibraryID: libraryID, Type: itemType, MaxRatingRank: intPtrToInt32Ptr(maxRatingRank),
		BlockedLabels: labels.BlockedArg(), AllowedLabels: labels.AllowedArg(),
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.GenreCount, len(rows))
	for i, r := range rows {
		out[i] = media.GenreCount{Genre: r.Genre, Count: r.Count}
	}
	return out, nil
}

func (a *mediaAdapter) ListYearsWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, maxRatingRank *int, labels itemlabel.Filter) ([]media.YearCount, error) {
	rows, err := a.q.ListYearsWithCounts(ctx, gen.ListYearsWithCountsParams{
		LibraryID: libraryID, Type: itemType, MaxRatingRank: intPtrToInt32Ptr(maxRatingRank),
		BlockedLabels: labels.BlockedArg(), AllowedLabels: labels.AllowedArg(),
	})
	if err != nil {
		return nil, err
	}
	out := make([]media.YearCount, len(rows))
	for i, r := range rows {
		out[i] = media.YearCount{Year: r.Year, Count: r.Count}
	}
	return out, nil
}
