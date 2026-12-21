package scanner

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// A watcher or arr scan of one folder used to run the library-wide empty-item
// cleanup and dedupe. It now runs both over the items it touched only.
func TestDirectoryScan_ScopesCleanupAndDedupe(t *testing.T) {
	const n = 3
	u := newUnchangedShow(t, n)
	dir := filepath.Join(u.root, "The Show", "Season 01")
	if _, err := u.scanner().ScanDirectory(context.Background(), u.libraryID, "show", dir, []string{u.root}); err != nil {
		t.Fatalf("ScanDirectory: %v", err)
	}
	if u.svc.cleanupCalls != 0 {
		t.Errorf("directory scan ran the library-wide cleanup %d times", u.svc.cleanupCalls)
	}
	if len(u.svc.scopedCleanupArgs) != 1 {
		t.Fatalf("scoped cleanup calls = %d, want 1", len(u.svc.scopedCleanupArgs))
	}
	scope := u.svc.scopedCleanupArgs[0]
	for _, ep := range u.episodes {
		if !slices.Contains(scope, ep.ID) {
			t.Errorf("cleanup scope %v misses touched episode %s", scope, ep.ID)
		}
	}
	if len(scope) != n {
		t.Errorf("cleanup scope has %d items, want the %d episodes", len(scope), n)
	}
	if len(u.svc.dedupeCalls) != 1 {
		t.Fatalf("dedupe calls = %+v, want one scoped show dedupe", u.svc.dedupeCalls)
	}
	if c := u.svc.dedupeCalls[0]; c.itemType != "show" || c.scope == nil || len(c.scope) != n {
		t.Errorf("dedupe call = %+v, want a scoped show dedupe over the %d episodes", c, n)
	}
}

// A full scan keeps the library-wide passes.
func TestFullScan_KeepsLibraryWideCleanupAndDedupe(t *testing.T) {
	u := newUnchangedShow(t, 2)
	if _, err := u.scanner().ScanLibrary(context.Background(), u.libraryID, "show", []string{u.root}); err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if u.svc.cleanupCalls != 1 || len(u.svc.scopedCleanupArgs) != 0 {
		t.Errorf("full scan cleanup: library-wide %d, scoped %d; want 1, 0",
			u.svc.cleanupCalls, len(u.svc.scopedCleanupArgs))
	}
	if len(u.svc.dedupeCalls) != 1 || u.svc.dedupeCalls[0].scope != nil {
		t.Errorf("full scan dedupe calls = %+v, want one library-wide", u.svc.dedupeCalls)
	}
}

// A directory scan whose files all failed touched nothing: no cleanup, no
// dedupe.
func TestDedupeScope_EmptyScopeIsNoOp(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	for _, typ := range []string{"show", "movie", "music", "audiobook"} {
		s.dedupeScope(context.Background(), uuid.New(), typ, nil)
	}
	if len(svc.dedupeCalls) != 0 {
		t.Errorf("empty scope ran %d dedupe calls", len(svc.dedupeCalls))
	}
}

// Music: the album pass runs once per touched artist (found through the
// touched tracks' ancestry), not once per artist in the library. The collab
// merge stays library-wide.
func TestDedupeScope_MusicAlbumsOnlyUnderTouchedArtists(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()
	mk := func(typ string, parent *uuid.UUID) *media.Item {
		it := &media.Item{ID: uuid.New(), LibraryID: libID, Type: typ, Title: typ, ParentID: parent}
		svc.items[it.ID] = it
		return it
	}
	touchedArtist := mk("artist", nil)
	album := mk("album", &touchedArtist.ID)
	track := mk("track", &album.ID)
	for i := 0; i < 50; i++ { // the rest of the library
		a := mk("artist", nil)
		mk("album", &a.ID)
	}

	s.dedupeScope(context.Background(), libID, "music", []uuid.UUID{track.ID})

	var albumCalls []uuid.UUID
	var types []string
	for _, c := range svc.dedupeCalls {
		types = append(types, c.itemType)
		if c.itemType == "album" {
			albumCalls = append(albumCalls, c.libraryID) // the mock stores the parent here
		}
	}
	if len(albumCalls) != 1 || albumCalls[0] != touchedArtist.ID {
		t.Errorf("album dedupe ran under %v, want only the touched artist %s", albumCalls, touchedArtist.ID)
	}
	if !slices.Contains(types, "collab-artist") {
		t.Errorf("scoped music dedupe skipped the collab merge: %v", types)
	}
	for _, c := range svc.dedupeCalls {
		if c.itemType == "artist" && c.scope == nil {
			t.Errorf("artist dedupe ran library-wide in a scoped pass")
		}
	}
}

func TestOutermostDirs(t *testing.T) {
	sep := string(filepath.Separator)
	a := filepath.Join("lib", "Artist")
	b := filepath.Join("lib", "Artist", "Album 1")
	c := filepath.Join("lib", "Other")
	got := outermostDirs([]string{b, a, c, a + sep, c})
	want := []string{a, c}
	if !slices.Equal(got, want) {
		t.Errorf("outermostDirs = %q, want %q", got, want)
	}
	// Object-store keys nest with "/" whatever the OS.
	got = outermostDirs([]string{"music/Artist/Album", "music/Artist", "music/Artistry"})
	if !slices.Equal(got, []string{"music/Artist", "music/Artistry"}) {
		t.Errorf("outermostDirs(keys) = %q", got)
	}
}
