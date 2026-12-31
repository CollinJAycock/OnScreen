package linkshare

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// MyOutpost is an outpost that somebody looks after, as they see it on the main server.
type MyOutpost struct {
	ID   uuid.UUID
	Name string
	// Pinned: what was asked about is picked for it.
	Pinned bool
}

// MyOutposts lists the outposts somebody looks after, and whether something is picked for
// them.
func (s *Share) MyOutposts(ctx context.Context, person uuid.UUID, what Pin) ([]MyOutpost, error) {
	rows, err := s.write.ListOutpostsLookedAfter(ctx, person)
	if err != nil {
		return nil, err
	}
	out := make([]MyOutpost, len(rows))
	for i, r := range rows {
		out[i] = MyOutpost{ID: r.ID, Name: r.Name}
		pins, err := s.write.ListOutpostPins(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		out[i].Pinned = slices.ContainsFunc(pins, func(p gen.ListOutpostPinsRow) bool {
			return p.ItemID.Valid && p.ItemID.Bytes == what.Item || p.CollectionID.Valid && p.CollectionID.Bytes == what.Playlist
		})
	}
	return out, nil
}

// PinFor picks something for an outpost that somebody looks after, from the main server, or
// takes it off. The caller has checked that a playlist is theirs.
func (s *Share) PinFor(ctx context.Context, person, outpost uuid.UUID, what Pin, on bool) error {
	mine, err := s.write.ListOutpostsLookedAfter(ctx, person)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(mine, func(o gen.ListOutpostsLookedAfterRow) bool { return o.ID == outpost }) {
		return ErrNotPinnable
	}
	p := link.Peer{ID: outpost, Kind: link.KindOutpost}
	if !on {
		var items []uuid.UUID
		if what.Item != uuid.Nil {
			items = []uuid.UUID{what.Item}
		}
		return s.Unpin(ctx, p, items, what.Playlist)
	}
	refused, err := s.Pin(ctx, p, person, what)
	switch {
	case err != nil:
		return err
	case refused == refusedTooMany:
		return ErrTooManyPins
	case refused != "":
		return ErrNotPinnable
	}
	return nil
}
