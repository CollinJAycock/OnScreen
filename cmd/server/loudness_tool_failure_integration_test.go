//go:build integration

// A recorded loudness tool failure (the per-file timeout) keeps its file out
// of the loudness queue for loudness.ToolFailureRetryAfter, then lets it be
// measured again; an ffmpeg verdict on the file, or a good measurement,
// stays current however old it is.
//
// Run with: go test -tags "dev integration" -run Integration ./cmd/server/...
package main

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/loudness"
	"github.com/onscreen/onscreen/internal/scheduler"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestIntegration_Music_LoudnessToolFailureExpires(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := musicLibrary(t, q, t.TempDir())
	artist, err := q.CreateMediaItem(ctx, gen.CreateMediaItemParams{LibraryID: lib.ID, Type: "artist", Title: "A", SortTitle: "a", Genres: []string{}, Tags: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	newAlbum := func(title string) uuid.UUID {
		al, err := q.CreateMediaItem(ctx, gen.CreateMediaItemParams{LibraryID: lib.ID, Type: "album", Title: title, SortTitle: title, Genres: []string{}, Tags: []string{},
			ParentID: pgtype.UUID{Bytes: artist.ID, Valid: true}})
		if err != nil {
			t.Fatal(err)
		}
		return al.ID
	}
	stalled := newAlbum("Stalled")
	junk := newAlbum("Junk")
	good := newAlbum("Good")
	_, stalledFile := musicTrack(t, q, lib.ID, stalled, "stalled", 1, 100, 200000)
	_, junkFile := musicTrack(t, q, lib.ID, junk, "junk", 1, 100, 200000)
	_, goodFile := musicTrack(t, q, lib.ID, good, "good", 1, 100, 200000)

	store := loudnessStore{q: q}
	record := func(fileID uuid.UUID, m loudness.Measurement) {
		t.Helper()
		f, err := q.GetMediaFile(ctx, fileID)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RecordLoudness(ctx, scheduler.LoudnessFile{ID: f.ID, Size: f.FileSize, Hash: f.FileHash, DurationMS: f.DurationMs}, m); err != nil {
			t.Fatalf("RecordLoudness: %v", err)
		}
	}
	lufs := -14.0
	record(stalledFile, loudness.Measurement{Error: loudness.ToolFailurePrefix + "timed out"})
	record(junkFile, loudness.Measurement{Error: "Invalid data found when processing input"})
	record(goodFile, loudness.Measurement{IntegratedLUFS: &lufs})

	queued := func() map[uuid.UUID]bool {
		t.Helper()
		ids, err := store.ListAlbumsNeedingLoudness(ctx, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		m := map[uuid.UUID]bool{}
		for _, id := range ids {
			m[id] = true
		}
		n, err := store.CountAlbumsNeedingLoudness(ctx, nil)
		if err != nil || int(n) != len(m) {
			t.Errorf("count = %d %v, list = %d: the two queries disagree", n, err, len(m))
		}
		return m
	}
	measured := func(albumID uuid.UUID) bool {
		t.Helper()
		files, err := store.ListAlbumLoudnessFiles(ctx, albumID)
		if err != nil || len(files) != 1 {
			t.Fatalf("ListAlbumLoudnessFiles = %v %v", files, err)
		}
		return files[0].Measured
	}

	// Fresh: nothing queued, every file counts as measured.
	if got := queued(); len(got) != 0 {
		t.Fatalf("queue right after recording = %v, want empty (a fresh tool failure holds)", got)
	}
	if !measured(stalled) {
		t.Error("fresh tool failure not treated as a current measurement")
	}

	// Age every record past the retry window: only the tool failure expires.
	if _, err := pool.Exec(ctx, `UPDATE media_file_loudness SET analyzed_at = NOW() - make_interval(hours => $1::int)`,
		int(loudness.ToolFailureRetryAfter.Hours())+1); err != nil {
		t.Fatal(err)
	}
	got := queued()
	if !got[stalled] || got[junk] || got[good] || len(got) != 1 {
		t.Errorf("queue after the retry window = %v, want only the stalled album", got)
	}
	if measured(stalled) {
		t.Error("expired tool failure still treated as a current measurement")
	}
	if !measured(junk) || !measured(good) {
		t.Error("an ffmpeg verdict or a good measurement expired with age")
	}
}
