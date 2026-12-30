//go:build integration

package gen_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func bdPtr(v int32) *int32 { return &v }

// TestMediaFile_Integration_VideoBitDepthRoundTrip exercises the
// video_bit_depth column end-to-end against a real Postgres: it must survive
// CreateMediaFile's RETURNING, GetMediaFile's SELECT, and (critically for the
// re-probe backfill) UpdateMediaFileTechnicalMetadata. NULL on create must
// read back as nil.
func TestMediaFile_Integration_VideoBitDepthRoundTrip(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	q := gen.New(pool)

	libID := seedLibrary(ctx, t, q, "vbd")
	itemID := seedMediaItem(ctx, t, q, libID, "Bit Depth Movie")

	// Create with a 10-bit video stream → RETURNING must echo it.
	created, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID:   itemID,
		FilePath:      "/media/vbd-10.mkv",
		FileSize:      1,
		VideoBitDepth: bdPtr(10),
	})
	if err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}
	if created.VideoBitDepth == nil || *created.VideoBitDepth != 10 {
		t.Fatalf("CreateMediaFile RETURNING video_bit_depth = %v, want 10", created.VideoBitDepth)
	}

	// SELECT round-trip.
	got, err := q.GetMediaFile(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetMediaFile: %v", err)
	}
	if got.VideoBitDepth == nil || *got.VideoBitDepth != 10 {
		t.Fatalf("GetMediaFile video_bit_depth = %v, want 10", got.VideoBitDepth)
	}

	// Re-probe path: UpdateMediaFileTechnicalMetadata must persist a new depth
	// (e.g. an 8-bit re-encode replacing a mis-detected value).
	if err := q.UpdateMediaFileTechnicalMetadata(ctx, gen.UpdateMediaFileTechnicalMetadataParams{
		ID:            created.ID,
		VideoBitDepth: bdPtr(8),
	}); err != nil {
		t.Fatalf("UpdateMediaFileTechnicalMetadata: %v", err)
	}
	updated, err := q.GetMediaFile(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetMediaFile after update: %v", err)
	}
	if updated.VideoBitDepth == nil || *updated.VideoBitDepth != 8 {
		t.Fatalf("after re-probe update, video_bit_depth = %v, want 8", updated.VideoBitDepth)
	}

	// NULL on create reads back as nil (the common pre-backfill case).
	nullFile, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: itemID,
		FilePath:    "/media/vbd-null.mkv",
		FileSize:    1,
	})
	if err != nil {
		t.Fatalf("CreateMediaFile (null depth): %v", err)
	}
	if nullFile.VideoBitDepth != nil {
		t.Fatalf("unset video_bit_depth = %v, want nil", *nullFile.VideoBitDepth)
	}
}

func integStrPtr(s string) *string { return &s }

// TestMediaFile_Integration_IntegrityRoundTrip pins the integrity columns
// (migration 00018) end-to-end: the 'unchecked' default on create, the
// verdict write, the work-queue visibility flip, the CHECK constraint, and
// — critically — the reset back to 'unchecked' when the scanner re-writes
// technical metadata (file content changed → verdict stale).
func TestMediaFile_Integration_IntegrityRoundTrip(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	q := gen.New(pool)

	libID := seedLibrary(ctx, t, q, "integ")
	itemID := seedMediaItem(ctx, t, q, libID, "Integrity Movie")

	created, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: itemID,
		FilePath:    "/media/fake-release.mkv",
		FileSize:    1,
		VideoCodec:  integStrPtr("hevc"),
	})
	if err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}
	if created.IntegrityStatus != "unchecked" {
		t.Fatalf("default integrity_status = %q, want unchecked", created.IntegrityStatus)
	}
	if created.IntegrityCheckedAt.Valid || created.IntegrityDetail != nil {
		t.Fatalf("fresh row must have no probe timestamp/detail, got %v / %v",
			created.IntegrityCheckedAt, created.IntegrityDetail)
	}

	// Unchecked video file in a movie library → visible to the probe queue.
	lib := pgtype.UUID{Bytes: [16]byte(libID), Valid: true}
	queued, err := q.ListFilesForIntegrityCheck(ctx, gen.ListFilesForIntegrityCheckParams{LibraryID: lib, Lim: 10})
	if err != nil {
		t.Fatalf("ListFilesForIntegrityCheck: %v", err)
	}
	if len(queued) != 1 || queued[0].ID != created.ID {
		t.Fatalf("work queue = %d files, want the created file", len(queued))
	}

	// Record a damaged verdict → detail + timestamp persist, queue empties.
	if err := q.UpdateMediaFileIntegrity(ctx, gen.UpdateMediaFileIntegrityParams{
		ID:              created.ID,
		IntegrityStatus: "damaged",
		IntegrityDetail: integStrPtr("spot-decode failed at 50% (t=3600s): 0/5 frames decoded"),
	}); err != nil {
		t.Fatalf("UpdateMediaFileIntegrity: %v", err)
	}
	got, err := q.GetMediaFile(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetMediaFile: %v", err)
	}
	if got.IntegrityStatus != "damaged" || got.IntegrityDetail == nil || !got.IntegrityCheckedAt.Valid {
		t.Fatalf("after verdict: status=%q detail=%v checkedAt=%v", got.IntegrityStatus, got.IntegrityDetail, got.IntegrityCheckedAt)
	}
	n, err := q.CountFilesForIntegrityCheck(ctx, lib)
	if err != nil {
		t.Fatalf("CountFilesForIntegrityCheck: %v", err)
	}
	if n != 0 {
		t.Fatalf("queue after verdict = %d, want 0", n)
	}

	// Scanner re-writes technical metadata (content changed on disk) →
	// verdict resets to unchecked and the file re-enters the queue.
	if err := q.UpdateMediaFileTechnicalMetadata(ctx, gen.UpdateMediaFileTechnicalMetadataParams{
		ID:         created.ID,
		VideoCodec: integStrPtr("hevc"),
	}); err != nil {
		t.Fatalf("UpdateMediaFileTechnicalMetadata: %v", err)
	}
	reset, err := q.GetMediaFile(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetMediaFile after reset: %v", err)
	}
	if reset.IntegrityStatus != "unchecked" || reset.IntegrityCheckedAt.Valid || reset.IntegrityDetail != nil {
		t.Fatalf("technical-metadata update must reset the verdict, got status=%q checkedAt=%v detail=%v",
			reset.IntegrityStatus, reset.IntegrityCheckedAt, reset.IntegrityDetail)
	}
	if n, _ := q.CountFilesForIntegrityCheck(ctx, lib); n != 1 {
		t.Fatalf("queue after reset = %d, want 1", n)
	}

	// The CHECK constraint rejects values outside unchecked|ok|damaged.
	if err := q.UpdateMediaFileIntegrity(ctx, gen.UpdateMediaFileIntegrityParams{
		ID:              created.ID,
		IntegrityStatus: "banana",
	}); err == nil {
		t.Fatal("integrity_status CHECK constraint should reject unknown values")
	}
}

func dvPtr(v int16) *int16 { return &v }

// TestMediaFile_Integration_DynamicRange pins dv_profile (migration 00036) and
// the narrow re-classification write the scanner uses for files an older scan
// tagged 'dolby_vision': it changes hdr_type and dv_profile only, keeping the
// integrity verdict and scanned_at (the file's bytes didn't change), and every
// full-row read returns the profile.
func TestMediaFile_Integration_DynamicRange(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	q := gen.New(pool)

	libID := seedLibrary(ctx, t, q, "dv")
	itemID := seedMediaItem(ctx, t, q, libID, "Dolby Vision Movie")

	// An old-style row: tagged Dolby Vision, no profile.
	created, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: itemID,
		FilePath:    "/media/dv-p8-over-sdr.mkv",
		FileSize:    1,
		VideoCodec:  integStrPtr("hevc"),
		HdrType:     integStrPtr("dolby_vision"),
	})
	if err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}
	if created.DvProfile != nil {
		t.Fatalf("unset dv_profile = %v, want nil", *created.DvProfile)
	}
	if err := q.UpdateMediaFileIntegrity(ctx, gen.UpdateMediaFileIntegrityParams{
		ID: created.ID, IntegrityStatus: "ok",
	}); err != nil {
		t.Fatalf("UpdateMediaFileIntegrity: %v", err)
	}
	before, err := q.GetMediaFile(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetMediaFile: %v", err)
	}

	// Re-read: a profile 8 record over SDR video → SDR, profile 8.
	if err := q.UpdateMediaFileDynamicRange(ctx, gen.UpdateMediaFileDynamicRangeParams{
		ID: created.ID, HdrType: nil, DvProfile: dvPtr(8),
	}); err != nil {
		t.Fatalf("UpdateMediaFileDynamicRange: %v", err)
	}
	got, err := q.GetMediaFile(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetMediaFile after re-read: %v", err)
	}
	if got.HdrType != nil || got.DvProfile == nil || *got.DvProfile != 8 {
		t.Fatalf("after re-read hdr_type=%v dv_profile=%v, want nil / 8", got.HdrType, got.DvProfile)
	}
	if got.IntegrityStatus != "ok" || !got.IntegrityCheckedAt.Valid {
		t.Fatalf("re-read must keep the integrity verdict, got %q (checked %v)", got.IntegrityStatus, got.IntegrityCheckedAt.Valid)
	}
	if !got.ScannedAt.Time.Equal(before.ScannedAt.Time) {
		t.Fatalf("re-read must keep scanned_at: %v -> %v", before.ScannedAt.Time, got.ScannedAt.Time)
	}
	if got.VideoCodec == nil || *got.VideoCodec != "hevc" || got.FilePath != before.FilePath {
		t.Fatalf("re-read touched other columns: codec=%v path=%q", got.VideoCodec, got.FilePath)
	}

	// Every full-row read carries the profile.
	byPath, err := q.GetMediaFileByPath(ctx, created.FilePath)
	if err != nil || byPath.DvProfile == nil || *byPath.DvProfile != 8 {
		t.Fatalf("GetMediaFileByPath dv_profile = %v (err %v), want 8", byPath.DvProfile, err)
	}
	forItem, err := q.ListMediaFilesForItem(ctx, itemID)
	if err != nil || len(forItem) != 1 || forItem[0].DvProfile == nil || *forItem[0].DvProfile != 8 {
		t.Fatalf("ListMediaFilesForItem dv_profile wrong (err %v)", err)
	}
	inLib, err := q.ListActiveFilesForLibrary(ctx, libID)
	if err != nil || len(inLib) != 1 || inLib[0].DvProfile == nil || *inLib[0].DvProfile != 8 {
		t.Fatalf("ListActiveFilesForLibrary dv_profile wrong (err %v)", err)
	}

	// A new scan of changed content writes it through the full update too.
	if err := q.UpdateMediaFileTechnicalMetadata(ctx, gen.UpdateMediaFileTechnicalMetadataParams{
		ID: created.ID, VideoCodec: integStrPtr("hevc"), HdrType: integStrPtr("dolby_vision"), DvProfile: dvPtr(5),
	}); err != nil {
		t.Fatalf("UpdateMediaFileTechnicalMetadata: %v", err)
	}
	p5, err := q.GetMediaFile(ctx, created.ID)
	if err != nil || p5.DvProfile == nil || *p5.DvProfile != 5 || p5.HdrType == nil || *p5.HdrType != "dolby_vision" {
		t.Fatalf("after technical update hdr_type=%v dv_profile=%v (err %v), want dolby_vision / 5", p5.HdrType, p5.DvProfile, err)
	}

	// CreateMediaFile's RETURNING echoes a profile.
	withProfile, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: itemID,
		FilePath:    "/media/dv-p7.mkv",
		FileSize:    1,
		HdrType:     integStrPtr("hdr10"),
		DvProfile:   dvPtr(7),
	})
	if err != nil || withProfile.DvProfile == nil || *withProfile.DvProfile != 7 {
		t.Fatalf("CreateMediaFile RETURNING dv_profile = %v (err %v), want 7", withProfile.DvProfile, err)
	}
}

// TestMediaFile_Integration_Naming pins edition / part_index (migration
// 00045): written on create and by the full technical update, read back by
// every full-row read, and rewritten by the narrow naming update the scanner
// uses for unchanged files — which, like the dynamic-range re-read, keeps the
// integrity verdict and scanned_at.
func TestMediaFile_Integration_Naming(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	q := gen.New(pool)

	libID := seedLibrary(ctx, t, q, "naming")
	itemID := seedMediaItem(ctx, t, q, libID, "Stacked Movie")

	cd1, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: itemID, FilePath: "/media/Movie (2001) - Director's Cut cd1.mkv", FileSize: 1,
		Edition: integStrPtr("Director's Cut"), PartIndex: dvPtr(1),
	})
	if err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}
	if cd1.Edition == nil || *cd1.Edition != "Director's Cut" || cd1.PartIndex == nil || *cd1.PartIndex != 1 {
		t.Fatalf("RETURNING edition=%v part=%v", cd1.Edition, cd1.PartIndex)
	}

	// A row scanned before the migration: both NULL, then healed by name.
	old, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: itemID, FilePath: "/media/Movie (2001) cd2.mkv", FileSize: 1,
	})
	if err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}
	if old.Edition != nil || old.PartIndex != nil {
		t.Fatalf("unset naming = %v / %v, want NULL", old.Edition, old.PartIndex)
	}
	if err := q.UpdateMediaFileIntegrity(ctx, gen.UpdateMediaFileIntegrityParams{ID: old.ID, IntegrityStatus: "ok"}); err != nil {
		t.Fatalf("UpdateMediaFileIntegrity: %v", err)
	}
	before, _ := q.GetMediaFile(ctx, old.ID)
	if err := q.UpdateMediaFileNaming(ctx, gen.UpdateMediaFileNamingParams{ID: old.ID, PartIndex: dvPtr(2)}); err != nil {
		t.Fatalf("UpdateMediaFileNaming: %v", err)
	}
	healed, err := q.GetMediaFile(ctx, old.ID)
	if err != nil || healed.PartIndex == nil || *healed.PartIndex != 2 || healed.Edition != nil {
		t.Fatalf("after naming update part=%v edition=%v (err %v)", healed.PartIndex, healed.Edition, err)
	}
	if healed.IntegrityStatus != "ok" || !healed.ScannedAt.Time.Equal(before.ScannedAt.Time) {
		t.Fatalf("naming update must keep the verdict and scanned_at: %q, %v -> %v",
			healed.IntegrityStatus, before.ScannedAt.Time, healed.ScannedAt.Time)
	}

	// The full technical update writes naming too (and may clear it).
	if err := q.UpdateMediaFileTechnicalMetadata(ctx, gen.UpdateMediaFileTechnicalMetadataParams{
		ID: cd1.ID, Edition: integStrPtr("Extended"),
	}); err != nil {
		t.Fatalf("UpdateMediaFileTechnicalMetadata: %v", err)
	}
	got, err := q.GetMediaFileByPath(ctx, cd1.FilePath)
	if err != nil || got.Edition == nil || *got.Edition != "Extended" || got.PartIndex != nil {
		t.Fatalf("after technical update edition=%v part=%v (err %v)", got.Edition, got.PartIndex, err)
	}
	forItem, err := q.ListMediaFilesForItem(ctx, itemID)
	if err != nil || len(forItem) != 2 {
		t.Fatalf("ListMediaFilesForItem: %d files (err %v)", len(forItem), err)
	}
	inLib, err := q.ListActiveFilesForLibrary(ctx, libID)
	if err != nil || len(inLib) != 2 {
		t.Fatalf("ListActiveFilesForLibrary: %d files (err %v)", len(inLib), err)
	}
}

// TestMediaFile_Integration_FileSize pins the two writes that change the size
// of a known file. The full update stores it with the hash and the streams (it
// left the size out up to v3.2.1), and takes the hash as given, NULL included.
//
// The narrow correction, for a row whose hash matches the file and whose size
// doesn't, changes nothing else on the row; it corrects the size intro
// detection recorded for the same content, and leaves a record of other
// content alone.
func TestMediaFile_Integration_FileSize(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	q := gen.New(pool)

	libID := seedLibrary(ctx, t, q, "size")
	itemID := seedMediaItem(ctx, t, q, libID, "Replaced Movie")
	created, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: itemID, FilePath: "/media/replaced.mkv", FileSize: 100, FileHash: integStrPtr("h1"),
	})
	if err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}
	get := func() gen.MediaFile {
		t.Helper()
		f, err := q.GetMediaFile(ctx, created.ID)
		if err != nil {
			t.Fatalf("GetMediaFile: %v", err)
		}
		return f
	}

	update := gen.UpdateMediaFileTechnicalMetadataParams{ID: created.ID, VideoCodec: integStrPtr("hevc"), FileSize: 200}
	if err := q.UpdateMediaFileTechnicalMetadata(ctx, update); err != nil {
		t.Fatalf("UpdateMediaFileTechnicalMetadata: %v", err)
	}
	if got := get(); got.FileSize != 200 || got.FileHash != nil {
		t.Fatalf("after an update without a hash: size %d hash %v, want 200 and none", got.FileSize, got.FileHash)
	}
	update.FileSize, update.FileHash = 300, integStrPtr("h3")
	if err := q.UpdateMediaFileTechnicalMetadata(ctx, update); err != nil {
		t.Fatalf("UpdateMediaFileTechnicalMetadata: %v", err)
	}
	if got := get(); got.FileSize != 300 || got.FileHash == nil || *got.FileHash != "h3" {
		t.Fatalf("after an update with a hash: size %d hash %v, want 300 and h3", got.FileSize, got.FileHash)
	}

	if err := q.UpdateMediaFileIntegrity(ctx, gen.UpdateMediaFileIntegrityParams{ID: created.ID, IntegrityStatus: "ok"}); err != nil {
		t.Fatalf("UpdateMediaFileIntegrity: %v", err)
	}
	attemptSize := func(hash string) int64 {
		t.Helper()
		if err := q.UpsertIntroEpisodeAttempt(ctx, gen.UpsertIntroEpisodeAttemptParams{
			EpisodeID: itemID, FileID: created.ID, FileSize: 300, FileHash: hash,
		}); err != nil {
			t.Fatalf("UpsertIntroEpisodeAttempt: %v", err)
		}
		if err := q.UpdateMediaFileSize(ctx, gen.UpdateMediaFileSizeParams{ID: created.ID, FileSize: 400}); err != nil {
			t.Fatalf("UpdateMediaFileSize: %v", err)
		}
		var size int64
		if err := pool.QueryRow(ctx, `SELECT file_size FROM intro_detection_episode_attempts WHERE episode_id = $1`, itemID).Scan(&size); err != nil {
			t.Fatal(err)
		}
		return size
	}
	want := get()
	want.FileSize = 400
	if got := attemptSize("h3"); got != 400 {
		t.Errorf("intro detection's record of the same content has size %d, want 400", got)
	}
	if got := get(); !reflect.DeepEqual(got, want) {
		t.Errorf("the correction changed more than the size:\n got %+v\nwant %+v", got, want)
	}
	if got := attemptSize("of the file before"); got != 300 {
		t.Errorf("intro detection's record of other content was changed to size %d", got)
	}
}

// ClearMediaFileScannedAt changes scanned_at alone, to a time before any
// file's date, so the scanner's mtime + size skip can't pass over the file.
func TestMediaFile_Integration_ClearScannedAt(t *testing.T) {
	ctx := context.Background()
	q := gen.New(testdb.New(t))
	itemID := seedMediaItem(ctx, t, q, seedLibrary(ctx, t, q, "recheck"), "Fresh Movie")
	want, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: itemID, FilePath: "/media/fresh.mkv", FileSize: 100, FileHash: integStrPtr("h1"), VideoCodec: integStrPtr("hevc"),
	})
	if err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}
	if err := q.ClearMediaFileScannedAt(ctx, want.ID); err != nil {
		t.Fatalf("ClearMediaFileScannedAt: %v", err)
	}
	got, err := q.GetMediaFile(ctx, want.ID)
	if err != nil {
		t.Fatalf("GetMediaFile: %v", err)
	}
	if got.ScannedAt.Time.Unix() != 0 {
		t.Errorf("scanned_at = %v, want the epoch", got.ScannedAt.Time)
	}
	want.ScannedAt = got.ScannedAt
	if !reflect.DeepEqual(got, want) {
		t.Errorf("more than scanned_at changed:\n got %+v\nwant %+v", got, want)
	}
}
