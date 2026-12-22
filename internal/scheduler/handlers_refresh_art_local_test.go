package scheduler

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// The dangling-art sweep tells "poster.jpg was deleted" (clear it, refetch)
// from "the whole folder is gone" (an unmounted volume: leave it) by statting
// the poster's folder through the artwork media store. When Local.Stat refused
// every non-regular target, directories included, the folder probe never saw
// a folder on local disk, so no dangling poster was ever cleared. This runs
// the sweep against the real local store, directly and behind a Provider (the
// way cmd/server wires it).
func TestRefreshMissingArtHandler_LocalStoreFolderProbe(t *testing.T) {
	for name, store := range map[string]mediastore.Store{
		"Local":    mediastore.Local{},
		"Provider": mediastore.NewProvider(mediastore.Local{}),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			mkdir := func(rel string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			mkdir("Dangling (2020)")
			mkdir("Present (2021)")
			if err := os.WriteFile(filepath.Join(root, "Present (2021)", "poster.jpg"), []byte("jpeg"), 0o644); err != nil {
				t.Fatal(err)
			}
			// A directory where the poster should be serves nothing (the
			// artwork route refuses it): dangling, like a deleted poster.
			mkdir("Odd (2023)/poster.jpg")
			// A file where the folder should be is no evidence of a folder.
			if err := os.WriteFile(filepath.Join(root, "NotAFolder (2024)"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}

			dangling, present, gone := "Dangling (2020)/poster.jpg", "Present (2021)/poster.jpg", "Unmounted (2022)/poster.jpg"
			dirPoster, fileFolder := "Odd (2023)/poster.jpg", "NotAFolder (2024)/poster.jpg"
			ver := &stubArtVerifier{items: []media.ArtPathsItem{
				{ID: seqID(1), Type: "movie", PosterPath: &dangling},
				{ID: seqID(2), Type: "movie", PosterPath: &present},
				{ID: seqID(3), Type: "movie", PosterPath: &gone},
				{ID: seqID(4), Type: "movie", PosterPath: &dirPoster},
				{ID: seqID(5), Type: "movie", PosterPath: &fileFolder},
			}}
			enr := &stubMissingArtEnricher{}
			h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, enr, slog.Default()).
				WithArtVerification(ver, oneLib(root), store.Stat, func() bool { return mediastore.IsLocal(store) })

			if _, err := h.Run(context.Background(), nil); err != nil {
				t.Fatalf("Run: %v", err)
			}
			for _, id := range []byte{1, 4} {
				if got, want := ver.cleared[seqID(id)], [2]bool{true, false}; got != want {
					t.Errorf("item %d (no poster file in a present folder): cleared %v, want %v", id, got, want)
				}
			}
			if _, ok := ver.cleared[seqID(2)]; ok {
				t.Error("present poster was cleared")
			}
			for _, id := range []byte{3, 5} {
				if _, ok := ver.cleared[seqID(id)]; ok {
					t.Errorf("item %d (no folder) was cleared; it must stay unverifiable", id)
				}
			}
			if len(enr.called) != 2 || enr.called[0] != seqID(1) || enr.called[1] != seqID(4) {
				t.Errorf("EnrichItem calls = %v, want only the two dangling items", enr.called)
			}
		})
	}
}
