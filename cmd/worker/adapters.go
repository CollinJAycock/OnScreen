// cmd/worker/adapters.go — bridges gen.Queries to domain interfaces for the worker.
// Only the subset of adapter methods the worker needs lives here; the pure
// gen<->domain field conversions are shared with the server via internal/dbconv
// (the thin forwarders below delegate to it) so the two can never drift again.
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
	"github.com/onscreen/onscreen/internal/dbconv"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/itemlabel"
)

// ── Type conversion helpers ───────────────────────────────────────────────────

func pgtimeTZ(ts pgtype.Timestamptz) *time.Time {
	if !ts.Valid {
		return nil
	}
	t := ts.Time.UTC()
	return &t
}

// float64PtrToNumeric / intPtrToInt32Ptr delegate to dbconv. The worker's old
// intPtrToInt32Ptr copy silently wrapped on int32 overflow; dbconv's clamps and
// warns. Single home for these conversions, same as the row converters below.
func float64PtrToNumeric(f *float64) pgtype.Numeric { return dbconv.Float64PtrToNumeric(f) }
func intPtrToInt32Ptr(i *int) *int32                { return dbconv.IntPtrToInt32Ptr(i) }

// ── Media item / file conversions ─────────────────────────────────────────────
//
// These delegate to internal/dbconv, the single source of truth for the
// gen<->domain field mapping. Do NOT inline a copy here: the server and worker
// adapters each used to carry their own and they drifted (the worker silently
// dropped music + technical-metadata fields). Keep these as thin forwarders so
// they can never diverge again.

func itemFromGenFields(
	id, libraryID uuid.UUID, typ, title, sortTitle string,
	originalTitle *string, year *int32, summary, tagline *string,
	rating, audienceRating pgtype.Numeric, contentRating *string, durationMs *int64,
	genres, tags []string, tmdbID, tvdbID *int32, imdbID *string,
	parentID pgtype.UUID, idx *int32, posterPath, fanartPath, thumbPath *string,
	originallyAvailableAt pgtype.Date,
	createdAt, updatedAt, deletedAt pgtype.Timestamptz,
) media.Item {
	return dbconv.ItemFromGenFields(id, libraryID, typ, title, sortTitle,
		originalTitle, year, summary, tagline,
		rating, audienceRating, contentRating, durationMs,
		genres, tags, tmdbID, tvdbID, imdbID,
		parentID, idx, posterPath, fanartPath, thumbPath,
		originallyAvailableAt, createdAt, updatedAt, deletedAt)
}

func genGetItemRowToItem(r gen.GetMediaItemRow) media.Item { return dbconv.GenGetItemRowToItem(r) }
func genGetItemByTMDBIDRowToItem(r gen.GetMediaItemByTMDBIDRow) media.Item {
	return dbconv.GenGetItemByTMDBIDRowToItem(r)
}
func genCreateItemRowToItem(r gen.CreateMediaItemRow) media.Item {
	return dbconv.GenCreateItemRowToItem(r)
}
func genListItemsRowToItem(r gen.ListMediaItemsRow) media.Item {
	return dbconv.GenListItemsRowToItem(r)
}
func genListMissingArtRowToItem(r gen.ListMediaItemsMissingArtRow) media.Item {
	return dbconv.GenListMissingArtRowToItem(r)
}
func genListChildrenRowToItem(r gen.ListMediaItemChildrenRow) media.Item {
	return dbconv.GenListChildrenRowToItem(r)
}
func genSearchRowToItem(r gen.SearchMediaItemsRow) media.Item { return dbconv.GenSearchRowToItem(r) }
func genUpdateItemRowToItem(r gen.UpdateMediaItemMetadataRow) media.Item {
	return dbconv.GenUpdateItemRowToItem(r)
}
func createItemParamsToGen(p media.CreateItemParams) gen.CreateMediaItemParams {
	return dbconv.CreateItemParamsToGen(p)
}
func updateItemMetadataParamsToGen(p media.UpdateItemMetadataParams) gen.UpdateMediaItemMetadataParams {
	return dbconv.UpdateItemMetadataParamsToGen(p)
}
func genEditItemRowToItem(r gen.EditMediaItemMetadataRow) media.Item {
	return dbconv.GenEditItemRowToItem(r)
}
func editItemMetadataParamsToGen(p media.EditItemMetadataParams) gen.EditMediaItemMetadataParams {
	return dbconv.EditItemMetadataParamsToGen(p)
}
func genMediaFileToFile(f gen.MediaFile) media.File { return dbconv.GenMediaFileToFile(f) }
func createFileParamsToGen(p media.CreateFileParams) gen.CreateMediaFileParams {
	return dbconv.CreateFileParamsToGen(p)
}

// ── mediaAdapter ──────────────────────────────────────────────────────────────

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

func (a *mediaAdapter) FillTrackPosition(ctx context.Context, id uuid.UUID, index, disc *int) (bool, error) {
	n, err := a.q.FillTrackPosition(ctx, gen.FillTrackPositionParams{
		ID:         id,
		TrackIndex: dbconv.IntPtrToInt32Ptr(index),
		DiscNumber: dbconv.IntPtrToInt32Ptr(disc),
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

func (a *mediaAdapter) FindShowByFolderPrefix(ctx context.Context, libraryID uuid.UUID, folderPrefix string) (*media.Item, error) {
	row, err := a.q.FindShowByFolderPrefix(ctx, gen.FindShowByFolderPrefixParams{
		FolderPrefix: likeEscape(folderPrefix),
		LibraryID:    libraryID,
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

func (a *mediaAdapter) ListPrefixDuplicateTopLevelItems(ctx context.Context, itemType string, libraryID *uuid.UUID) ([]media.DuplicatePair, error) {
	var libParam pgtype.UUID
	if libraryID != nil {
		libParam = pgtype.UUID{Bytes: [16]byte(*libraryID), Valid: true}
	}
	rows, err := a.q.ListPrefixDuplicateTopLevelItems(ctx, gen.ListPrefixDuplicateTopLevelItemsParams{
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

func (a *mediaAdapter) ListLibraryAudiobookDuplicates(ctx context.Context, libraryID uuid.UUID) ([]media.DuplicatePair, error) {
	rows, err := a.q.ListLibraryAudiobookDuplicates(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.DuplicatePair, len(rows))
	for i, r := range rows {
		out[i] = media.DuplicatePair{LoserID: r.LoserID, SurvivorID: r.SurvivorID}
	}
	return out, nil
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

func (a *mediaAdapter) GetMediaFileByHash(ctx context.Context, hash string) (media.File, error) {
	f, err := a.q.GetMediaFileByHash(ctx, &hash)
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
		DvProfile:       dbconv.IntPtrToInt16Ptr(p.DVProfile),
		FrameRate:       float64PtrToNumeric(p.FrameRate),
		AudioStreams:    p.AudioStreams,
		SubtitleStreams: p.SubtitleStreams,
		Chapters:        p.Chapters,
		DurationMs:      p.DurationMS,
		VideoBitDepth:   intPtrToInt32Ptr(p.VideoBitDepth),
		VideoProfile:    p.VideoProfile,
		VideoLevel:      intPtrToInt32Ptr(p.VideoLevel),
		Edition:         p.Edition,
		PartIndex:       dbconv.IntPtrToInt16Ptr(p.PartIndex),
	})
}

func (a *mediaAdapter) UpdateMediaFileNaming(ctx context.Context, id uuid.UUID, edition *string, partIndex *int) error {
	return a.q.UpdateMediaFileNaming(ctx, gen.UpdateMediaFileNamingParams{
		ID:        id,
		Edition:   edition,
		PartIndex: dbconv.IntPtrToInt16Ptr(partIndex),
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
		DvProfile: dbconv.IntPtrToInt16Ptr(dvProfile),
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

func (a *mediaAdapter) HardDeleteMediaFile(ctx context.Context, id uuid.UUID) (int64, error) {
	return a.q.HardDeleteMediaFile(ctx, id)
}

func (a *mediaAdapter) UpdateMediaFileHash(ctx context.Context, id uuid.UUID, hash string) error {
	return a.q.UpdateMediaFileHash(ctx, gen.UpdateMediaFileHashParams{ID: id, FileHash: &hash})
}

func (a *mediaAdapter) UpdateMediaFileItemID(ctx context.Context, id uuid.UUID, itemID uuid.UUID) error {
	return a.q.UpdateMediaFileItemID(ctx, gen.UpdateMediaFileItemIDParams{ID: id, MediaItemID: itemID})
}

func (a *mediaAdapter) ListMissingFilesOlderThan(ctx context.Context, before time.Time) ([]media.File, error) {
	fs, err := a.q.ListMissingFilesOlderThan(ctx, pgtype.Timestamptz{Time: before, Valid: true})
	if err != nil {
		return nil, err
	}
	out := make([]media.File, len(fs))
	for i, f := range fs {
		out[i] = genMediaFileToFile(f)
	}
	return out, nil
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

func (a *mediaAdapter) DeleteMissingFilesByLibrary(ctx context.Context, libraryID uuid.UUID) (int64, error) {
	return a.q.DeleteMissingFilesByLibrary(ctx, libraryID)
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

func (a *mediaAdapter) ListPrefixDuplicateTopLevelItemsIn(ctx context.Context, itemType string, libraryID uuid.UUID, itemIDs []uuid.UUID) ([]media.DuplicatePair, error) {
	rows, err := a.q.ListPrefixDuplicateTopLevelItemsIn(ctx, gen.ListPrefixDuplicateTopLevelItemsInParams{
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
	// AddCollectionItem uses ON CONFLICT DO NOTHING; pgx surfaces the
	// no-row case as ErrNoRows. Treat as a successful no-op.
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
	return a.q.UpsertPhotoMetadata(ctx, out)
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

// Stub methods for media.Querier — worker doesn't need filtered listing.
func (a *mediaAdapter) ListMediaItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32, f media.FilterParams) ([]media.Item, error) {
	return a.ListMediaItems(ctx, libraryID, itemType, limit, offset)
}
func (a *mediaAdapter) CountMediaItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, f media.FilterParams) (int64, error) {
	return a.CountMediaItems(ctx, libraryID, itemType)
}
func (a *mediaAdapter) ListMediaItemLetters(ctx context.Context, libraryID uuid.UUID, itemType string, f media.FilterParams) ([]media.LetterIndex, error) {
	return nil, nil
}
func (a *mediaAdapter) MediaItemPosition(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID) (media.ListPosition, error) {
	return media.ListPosition{}, media.ErrNotFound
}
func (a *mediaAdapter) MediaItemPositionFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID, f media.FilterParams) (media.ListPosition, error) {
	return media.ListPosition{}, media.ErrNotFound
}
func (a *mediaAdapter) ListDistinctGenres(ctx context.Context, libraryID uuid.UUID) ([]string, error) {
	return nil, nil
}

func (a *mediaAdapter) ListGenresWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, _ *int, _ itemlabel.Filter) ([]media.GenreCount, error) {
	return nil, nil
}

func (a *mediaAdapter) ListYearsWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, _ *int, _ itemlabel.Filter) ([]media.YearCount, error) {
	return nil, nil
}

// Photo browse queries — worker doesn't surface photo lists, but the
// interface is shared with the server adapter so we stub them.
func (a *mediaAdapter) ListPhotosByLibrary(ctx context.Context, _ media.ListPhotosParams) ([]media.PhotoListItem, error) {
	return nil, nil
}
func (a *mediaAdapter) CountPhotosByLibrary(ctx context.Context, _ media.ListPhotosParams) (int64, error) {
	return 0, nil
}
func (a *mediaAdapter) ListPhotoTimelineBuckets(ctx context.Context, _ uuid.UUID, _ *int, _ itemlabel.Filter) ([]media.PhotoTimelineBucket, error) {
	return nil, nil
}
func (a *mediaAdapter) ListPhotoMapPoints(ctx context.Context, _ media.ListPhotoMapPointsParams) ([]media.PhotoMapPoint, error) {
	return nil, nil
}
func (a *mediaAdapter) CountPhotoMapPoints(ctx context.Context, _ uuid.UUID, _ *int, _ itemlabel.Filter) (int64, error) {
	return 0, nil
}

// ── sessionCleanupAdapter ─────────────────────────────────────────────────────

// sessionCleanupAdapter wraps gen.Queries to implement worker.SessionCleanupService.
// The server's retention_purge task runs the same idempotent delete, so a
// deployment running both just deletes nothing on the second pass.
type sessionCleanupAdapter struct{ q *gen.Queries }

func (a *sessionCleanupAdapter) DeleteExpiredSessions(ctx context.Context) error {
	if _, err := a.q.DeleteExpiredSessions(ctx); err != nil {
		return fmt.Errorf("delete expired sessions: %w", err)
	}
	return nil
}
