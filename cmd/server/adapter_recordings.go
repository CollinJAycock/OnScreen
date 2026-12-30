package main

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
)

// The part of media.Querier that files DVR recordings under library items.

func (a *mediaAdapter) GetRecordingByFile(ctx context.Context, path string) (media.Recording, error) {
	r, err := a.q.GetRecordingByFile(ctx, &path)
	if err != nil {
		return media.Recording{}, err
	}
	return libraryRecording(r), nil
}

func (a *mediaAdapter) ListRecordingFiles(ctx context.Context, libraryID uuid.UUID) ([]media.RecordingFile, error) {
	rows, err := a.q.ListRecordingFiles(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]media.RecordingFile, len(rows))
	for i, r := range rows {
		out[i] = media.RecordingFile{
			LinkedItem:  r.LinkedItemID.Bytes,
			FileID:      r.FileID,
			FilePath:    r.FilePath,
			ItemID:      r.ItemID,
			ItemType:    r.ItemType,
			ItemTitle:   r.ItemTitle,
			ItemNamed:   r.ItemNamed,
			ItemDeleted: r.ItemDeleted,
			ItemFiles:   int(r.ItemFiles),
		}
		if r.RecordingID.Valid && r.Title != nil && r.Status != nil {
			out[i].Recording = libraryRecording(gen.GetRecordingByFileRow{
				ID: r.RecordingID.Bytes, Title: *r.Title, Subtitle: r.Subtitle,
				SeasonNum: r.SeasonNum, EpisodeNum: r.EpisodeNum, StartsAt: r.StartsAt, Status: *r.Status,
			})
		}
	}
	return out, nil
}

func (a *mediaAdapter) MoveRecordingFile(ctx context.Context, fileID, itemID uuid.UUID) error {
	return a.q.MoveRecordingFile(ctx, gen.MoveRecordingFileParams{ID: fileID, MediaItemID: itemID})
}

func (a *mediaAdapter) RenameRecordingItem(ctx context.Context, itemID uuid.UUID, itemType, title string, airedOn time.Time) error {
	return a.q.RenameRecordingItem(ctx, gen.RenameRecordingItemParams{
		ID: itemID, Type: itemType, Title: title, AiredOn: pgtype.Date{Time: airedOn, Valid: true},
	})
}

func (a *mediaAdapter) SetRecordingItem(ctx context.Context, recordingID, itemID uuid.UUID) error {
	return a.q.SetRecordingItem(ctx, gen.SetRecordingItemParams{ID: recordingID, ItemID: uuidPtrToPg(&itemID)})
}

func libraryRecording(r gen.GetRecordingByFileRow) media.Recording {
	out := media.Recording{
		ID:       r.ID,
		Title:    r.Title,
		Season:   int32PtrToIntPtr(r.SeasonNum),
		Episode:  int32PtrToIntPtr(r.EpisodeNum),
		StartsAt: r.StartsAt.Time,
		Status:   r.Status,
	}
	if r.Subtitle != nil {
		out.Subtitle = *r.Subtitle
	}
	return out
}

// scanRecording returns what an import does after it has added a recording: it
// asks for a scan of the folder, which reads the codecs. There may be no other
// for hours, as a scan leaves a running capture alone and nothing about the file
// changes after its import. Not for a folder outside the library, which no scan
// may read.
func scanRecording(libraryPaths func(ctx context.Context, id uuid.UUID) ([]string, error),
	scan func(ctx context.Context, id uuid.UUID, dir string) error) func(ctx context.Context, id uuid.UUID, path string) error {
	return func(ctx context.Context, id uuid.UUID, path string) error {
		roots, err := libraryPaths(ctx, id)
		if err != nil || !withinAny(roots, path) {
			return err
		}
		return scan(ctx, id, filepath.Dir(path))
	}
}

// withinAny reports whether path is one of the folders or inside one.
func withinAny(folders []string, path string) bool {
	path = filepath.Clean(path)
	for _, f := range folders {
		f = filepath.Clean(f)
		if path == f || strings.HasPrefix(path, strings.TrimSuffix(f, string(filepath.Separator))+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
