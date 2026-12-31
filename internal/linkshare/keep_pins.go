package linkshare

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// MyOutpost is an outpost that somebody is on, as they see it on the main server.
type MyOutpost struct {
	ID   uuid.UUID
	Name string
	// Pinned: what was asked about is pinned there.
	Pinned bool
}

// MyOutposts lists the outposts somebody is on, and whether they pinned something there.
func (s *Share) MyOutposts(ctx context.Context, person uuid.UUID, what Pin) ([]MyOutpost, error) {
	rows, err := s.write.ListOutpostsOf(ctx, person)
	if err != nil {
		return nil, err
	}
	out := make([]MyOutpost, len(rows))
	for i, r := range rows {
		out[i] = MyOutpost{ID: r.ID, Name: r.Name}
		pins, err := s.write.ListOutpostPins(ctx, gen.ListOutpostPinsParams{LinkID: r.ID, UserID: pgtype.UUID{Bytes: person, Valid: true}})
		if err != nil {
			return nil, err
		}
		out[i].Pinned = slices.ContainsFunc(pins, func(p gen.OutpostPin) bool {
			return p.ItemID.Valid && p.ItemID.Bytes == what.Item || p.CollectionID.Valid && p.CollectionID.Bytes == what.Playlist
		})
	}
	return out, nil
}

// PinFor pins something on one of somebody's outposts from the main server, or takes that
// back. The caller has checked that a playlist is theirs.
func (s *Share) PinFor(ctx context.Context, person, outpost uuid.UUID, what Pin, on bool) error {
	mine, err := s.write.ListOutpostsOf(ctx, person)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(mine, func(o gen.ListOutpostsOfRow) bool { return o.ID == outpost }) {
		return ErrNotPinnable
	}
	refused, err := s.Pin(ctx, link.Peer{ID: outpost, Kind: link.KindOutpost}, person, what, on)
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
