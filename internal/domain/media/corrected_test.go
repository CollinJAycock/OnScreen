package media

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// renamingShelf has the artists' and the songs' side of an albumShelf.
type renamingShelf struct {
	*albumShelf
	refuses bool // RenameArtist
	err     error
}

func (q *renamingShelf) RenameArtist(ctx context.Context, id uuid.UUID, p CreateItemParams) (bool, error) {
	if q.refuses || q.err != nil {
		return false, q.err
	}
	return q.albumShelf.RenameArtist(ctx, id, p)
}

func (q *renamingShelf) RefileMusicItem(ctx context.Context, id uuid.UUID, p CreateItemParams) error {
	if q.err != nil {
		return q.err
	}
	return q.albumShelf.RefileMusicItem(ctx, id, p)
}

// A song, album or artist whose tags were corrected keeps its item, and gets the title and
// the place of the new one.
func TestFindOrCreateHierarchyItem_Corrected(t *testing.T) {
	parent, number := uuid.New(), 7
	for _, tc := range []struct {
		name      string
		p         CreateItemParams
		corrected bool
		locked    []string
		refuses   bool
		err       error
		same      bool
		title     string
	}{
		{name: "a song", p: CreateItemParams{Type: "track", Title: "New", ParentID: &parent, Index: &number}, corrected: true, same: true, title: "New"},
		{name: "an album", p: CreateItemParams{Type: "album", Title: "New", ParentID: &parent}, corrected: true, same: true, title: "New"},
		{name: "an artist", p: CreateItemParams{Type: "artist", Title: "New"}, corrected: true, same: true, title: "New"},
		{name: "an artist whom songs of others name", p: CreateItemParams{Type: "artist", Title: "New"}, corrected: true, refuses: true, title: "New"},
		{name: "an artist whom an admin has named", p: CreateItemParams{Type: "artist", Title: "New"}, corrected: true, locked: []string{FieldTitle}, refuses: true, same: true, title: "Old"},
		{name: "another album", p: CreateItemParams{Type: "album", Title: "New", ParentID: &parent}, title: "New"},
		{name: "the database is away", p: CreateItemParams{Type: "album", Title: "New", ParentID: &parent}, corrected: true, err: errors.New("connection lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shelf, _ := newAlbumShelf()
			q := &renamingShelf{albumShelf: shelf, refuses: tc.refuses, err: tc.err}
			svc := NewService(q, q, nil)
			old := Item{ID: uuid.New(), Type: tc.p.Type, Title: "Old", LockedFields: tc.locked}
			q.items[old.ID] = old
			tc.p.Corrected = func() *Item {
				if tc.corrected {
					return &old
				}
				return nil
			}
			got, err := svc.FindOrCreateHierarchyItem(context.Background(), tc.p)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Errorf("got %v, %v, want the error", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (got.ID == old.ID) != tc.same || got.Title != tc.title {
				t.Errorf("the same item: %v, called %q; want %v, %q", got.ID == old.ID, got.Title, tc.same, tc.title)
			}
			if tc.p.ParentID != nil && (got.ParentID == nil || *got.ParentID != parent) || tc.p.Index != nil && (got.Index == nil || *got.Index != number) {
				t.Errorf("it isn't in its place: %+v", got)
			}
		})
	}
}

// Some songs of an album had the new title at the last scan already, and got an album for
// it. Now that all have it, the older album takes it too, and the clean-up puts them together.
func TestFindAlbum_CorrectedInTwoSteps(t *testing.T) {
	first, rest := filesIn("/m/Blue", 1994, "1 A", "2 B"), filesIn("/m/Blue", 1994, "3 C", "4 D")
	for _, tc := range []struct {
		name      string
		corrected bool
		newer     bool // the album that has the title already
		moves     bool
	}{
		{"all have it now", true, true, true},
		{"not all have it", false, true, false},
		{"the album that has it is the older one", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, svc := newAlbumShelf()
			own, other := q.album("Weezer [Remastered]", 1994, rest), q.album("Weezer", 1994, first)
			created := map[uuid.UUID]time.Time{own: time.Unix(1000, 0), other: time.Unix(2000, 0)}
			if !tc.newer {
				created[other] = time.Unix(500, 0)
			}
			for id, at := range created {
				it := q.items[id]
				it.CreatedAt = at
				q.items[id] = it
			}
			p := q.from("Weezer", "blue", append(rest, first...))
			p.FormerItem = &own
			p.Corrected = func() *Item {
				it := q.items[own]
				if tc.corrected {
					return &it
				}
				return nil
			}
			got, err := svc.FindOrCreateHierarchyItem(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[bool]uuid.UUID{true: own, false: other}[tc.moves]; got.ID != want || got.Title != "Weezer" {
				t.Errorf("the songs are on %q (the older one: %v), want the older one: %v", got.Title, got.ID == own, tc.moves)
			}
		})
	}
}
