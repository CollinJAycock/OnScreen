package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

type fakeSuspects struct{ queue []uuid.UUID }

func (f *fakeSuspects) PopIntegritySuspects(_ context.Context, n int) ([]uuid.UUID, error) {
	if n > len(f.queue) {
		n = len(f.queue)
	}
	out := f.queue[:n]
	f.queue = f.queue[n:]
	return out, nil
}

type fakeSuspectFiles struct {
	files   map[uuid.UUID]*media.File
	verdict map[uuid.UUID]string
}

func (f *fakeSuspectFiles) GetFile(_ context.Context, id uuid.UUID) (*media.File, error) {
	if file, ok := f.files[id]; ok {
		return file, nil
	}
	return nil, fmt.Errorf("get file %s: %w", id, media.ErrNotFound)
}

func (f *fakeSuspectFiles) SetFileIntegrity(_ context.Context, id uuid.UUID, status string, _ *string) error {
	f.verdict[id] = status
	return nil
}

// A flagged unchecked file gets the probe's verdict; one already judged, one
// that's gone, and one the probe can't read are left as they are; a batch
// takes at most three files.
func TestIntegritySuspectDrainer_DrainOnce(t *testing.T) {
	damaged, clean, judged, gone, unreadable, later := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	dur := int64(5_400_000)
	files := &fakeSuspectFiles{
		files: map[uuid.UUID]*media.File{
			damaged:    {ID: damaged, FilePath: "/m/damaged.mkv", DurationMS: &dur, IntegrityStatus: media.IntegrityUnchecked},
			clean:      {ID: clean, FilePath: "/m/clean.mkv", IntegrityStatus: media.IntegrityUnchecked},
			judged:     {ID: judged, FilePath: "/m/judged.mkv", IntegrityStatus: media.IntegrityOK},
			unreadable: {ID: unreadable, FilePath: "/m/unreadable.mkv", IntegrityStatus: media.IntegrityUnchecked},
			later:      {ID: later, FilePath: "/m/later.mkv", IntegrityStatus: media.IntegrityUnchecked},
		},
		verdict: map[uuid.UUID]string{},
	}
	var probed []string
	probe := func(_ context.Context, path string, durationMS int64) (string, *string, error) {
		probed = append(probed, path)
		switch path {
		case "/m/damaged.mkv":
			if durationMS != dur {
				t.Errorf("probe got duration %d, want %d", durationMS, dur)
			}
			d := "decode errors at 3 of 3 offsets"
			return media.IntegrityDamaged, &d, nil
		case "/m/unreadable.mkv":
			return "", nil, errors.New("ffmpeg: no such file")
		}
		return media.IntegrityOK, nil, nil
	}
	src := &fakeSuspects{queue: []uuid.UUID{damaged, judged, gone, clean, unreadable, later}}
	d := NewIntegritySuspectDrainer(src, files, probe, slog.Default())

	if n := d.DrainOnce(context.Background()); n != 1 {
		t.Errorf("first batch judged %d, want 1 (damaged; judged and gone skipped)", n)
	}
	if n := d.DrainOnce(context.Background()); n != 2 {
		t.Errorf("second batch judged %d, want 2 (clean, later; unreadable left)", n)
	}
	if got := files.verdict[damaged]; got != media.IntegrityDamaged {
		t.Errorf("damaged file verdict %q", got)
	}
	if got := files.verdict[clean]; got != media.IntegrityOK {
		t.Errorf("clean file verdict %q", got)
	}
	if _, ok := files.verdict[judged]; ok {
		t.Error("an already-judged file was probed again")
	}
	if _, ok := files.verdict[unreadable]; ok {
		t.Error("a probe that couldn't run recorded a verdict")
	}
	if len(probed) != 4 {
		t.Errorf("probed %v, want damaged, clean, unreadable, later", probed)
	}
	if n := d.DrainOnce(context.Background()); n != 0 {
		t.Errorf("empty queue judged %d", n)
	}
}
