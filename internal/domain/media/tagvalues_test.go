package media

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

func TestTagValues(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	mine := TagValues{ID: a, ReleaseID: a, ReleaseGroupID: a, OriginalYear: 1976, DiscTotal: 2, ReleaseType: "album", Compilation: true}
	other := TagValues{ID: a, ReleaseID: b, ArtistID: b, OriginalYear: 1976, TrackTotal: 9, ReleaseType: "ep"}
	if got, want := mine.Except(other), (TagValues{ReleaseID: a, ReleaseGroupID: a, DiscTotal: 2, ReleaseType: "album", Compilation: true}); got != want {
		t.Errorf("without those of the other: %+v, want %+v", got, want)
	}
	if got, want := mine.Undisputed(other), (TagValues{ID: a, ReleaseGroupID: a, OriginalYear: 1976, DiscTotal: 2, Compilation: true}); got != want {
		t.Errorf("without disputed ones: %+v, want %+v", got, want)
	}
	if mine.ReleaseID != a || other.ReleaseID != b {
		t.Error("the values themselves were changed")
	}
	if got := (TagValues{}).Except(mine); got != (TagValues{}) {
		t.Errorf("nothing has something new: %+v", got)
	}
}

func TestItem_TagValues(t *testing.T) {
	ids := make([]uuid.UUID, 5)
	for i := range ids {
		ids[i] = uuid.New()
	}
	year, discs, songs, kind := 1976, 2, 9, "album"
	item := Item{MusicBrainzID: &ids[0], MusicBrainzReleaseID: &ids[1], MusicBrainzReleaseGroupID: &ids[2], MusicBrainzArtistID: &ids[3], MusicBrainzAlbumArtistID: &ids[4],
		OriginalYear: &year, DiscTotal: &discs, TrackTotal: &songs, ReleaseType: &kind, Compilation: true}
	got := item.TagValues()
	if want := (TagValues{ids[0], ids[1], ids[2], ids[3], ids[4], 1976, 2, 9, "album", true}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	for i, v := 0, reflect.ValueOf(got); i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Errorf("%s isn't read", v.Type().Field(i).Name)
		}
	}
	if got := (&Item{}).TagValues(); got != (TagValues{}) {
		t.Errorf("an item without any has %+v", got)
	}
}

// tagStore refuses to store values.
type tagStore struct {
	*mockQuerier
	err error
}

func (q *tagStore) SetTagValues(context.Context, uuid.UUID, TagValues) error { return q.err }
func (q *tagStore) SetArtistMusicBrainzID(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return true, q.err
}

func TestSetTagValues_DatabaseIsAway(t *testing.T) {
	q := &tagStore{newMockQuerier(), errors.New("connection lost")}
	svc := NewService(q, q, nil)
	if err := svc.SetTagValues(context.Background(), uuid.New(), TagValues{DiscTotal: 1}); !errors.Is(err, q.err) {
		t.Errorf("got %v, want the error", err)
	}
	if given, err := svc.SetArtistMusicBrainzID(context.Background(), uuid.New(), uuid.New()); given || !errors.Is(err, q.err) {
		t.Errorf("got %v, %v, want the error", given, err)
	}
}
