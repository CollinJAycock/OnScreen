package linkshare

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// Sharing is what two linked servers share, for the admin's page.
type Sharing struct {
	Own    []OwnLibrary   `json:"own"`
	Theirs []TheirLibrary `json:"theirs"`
	// Play is what the other server's viewers may play from here.
	Play PlayLimits `json:"play"`
}

// OwnLibrary is a library of this server that can be shared.
type OwnLibrary struct {
	ID     uuid.UUID `json:"id"`
	Name   string    `json:"name"`
	Type   string    `json:"type"`
	Shared bool      `json:"shared"`
	Limits
}

// PlayLimits are for what the other server's viewers play from here. 0: no limit.
type PlayLimits struct {
	Streams int32 `json:"max_streams"` // at the same time
	Kbps    int32 `json:"max_kbps"`    // all of them together
	// Conversions is for how many of them this server converts something at a time.
	Conversions int32 `json:"max_conversions"`
}

// OK reports whether they can be set.
func (l PlayLimits) OK() bool {
	return l.Streams >= 0 && l.Streams <= 100 && l.Conversions >= 0 && l.Conversions <= 100 && (l.Kbps == 0 || l.Kbps >= 500 && l.Kbps <= 10_000_000)
}

// Limits narrow down what the other server sees of a library.
type Limits struct {
	// MaxRating: titles rated above it, or not at all, aren't shared. "" shares
	// everything.
	MaxRating     string   `json:"max_rating"`
	BlockedLabels []string `json:"blocked_labels"`
	// DirectOnly: nothing of it is converted for the other server.
	DirectOnly bool `json:"direct_only"`
	// Downloads: its viewers may take files with them.
	Downloads bool `json:"downloads"`
}

// TheirLibrary is a library the other server shares.
type TheirLibrary struct {
	Offer
	// LibraryID is the copy here, once an admin added it.
	LibraryID *uuid.UUID `json:"library_id,omitempty"`
	LocalName string     `json:"local_name,omitempty"`
	State     string     `json:"state,omitempty"`
	SyncedAt  *time.Time `json:"synced_at,omitempty"`
}

// ShareSetting shares one library.
type ShareSetting struct {
	LibraryID uuid.UUID `json:"library_id"`
	Limits
}

// SetPlayLimits changes what the other server's viewers may play from here. It counts for
// what is playing as well.
func (s *Syncer) SetPlayLimits(ctx context.Context, linkID uuid.UUID, l PlayLimits) error {
	_, err := s.q.SetLinkLimits(ctx, gen.SetLinkLimitsParams{ID: linkID, MaxStreams: l.Streams, MaxKbps: l.Kbps, MaxConversions: l.Conversions})
	return err
}

// Sharing returns both sides of a link.
func (s *Syncer) Sharing(ctx context.Context, linkID uuid.UUID) (Sharing, error) {
	out := Sharing{Own: []OwnLibrary{}, Theirs: []TheirLibrary{}}
	own, err := s.q.ListShareableLibraries(ctx, linkID)
	if err != nil {
		return out, fmt.Errorf("list own libraries: %w", err)
	}
	for _, l := range own {
		labels := l.BlockedLabels
		if labels == nil {
			labels = []string{}
		}
		out.Own = append(out.Own, OwnLibrary{ID: l.ID, Name: l.Name, Type: l.Type, Shared: l.Shared, Limits: Limits{deref(l.MaxRating), labels, l.DirectOnly, l.Downloads}})
	}
	play, err := s.q.GetLinkLimits(ctx, linkID)
	if err != nil {
		return out, fmt.Errorf("read the limits of a link: %w", err)
	}
	out.Play = PlayLimits{play.MaxStreams, play.MaxKbps, play.MaxConversions}
	offers, err := s.Offers(ctx, linkID)
	if err != nil {
		return out, err
	}
	here, err := s.q.ListLinkedLibraries(ctx)
	if err != nil {
		return out, fmt.Errorf("list linked libraries: %w", err)
	}
	here = slices.DeleteFunc(here, func(l gen.ListLinkedLibrariesRow) bool { return l.LinkID != linkID })
	for _, o := range offers {
		t := TheirLibrary{Offer: o}
		if i := slices.IndexFunc(here, func(l gen.ListLinkedLibrariesRow) bool { return l.LinkLibraryID == o.ID }); i >= 0 {
			t.fill(here[i])
			here = slices.Delete(here, i, i+1)
		}
		out.Theirs = append(out.Theirs, t)
	}
	// Added earlier and not shared any more.
	for _, l := range here {
		t := TheirLibrary{Offer: Offer{ID: l.LinkLibraryID, Name: l.Name, Type: l.Type}}
		t.fill(l)
		t.State = StateWithdrawn
		out.Theirs = append(out.Theirs, t)
	}
	return out, nil
}

func (t *TheirLibrary) fill(l gen.ListLinkedLibrariesRow) {
	t.LibraryID, t.LocalName, t.State = &l.ID, l.Name, l.LinkState
	if l.LinkSyncedAt.Valid {
		t.SyncedAt = &l.LinkSyncedAt.Time
	}
}

// SetShares replaces what is shared over a link, and tells the other server.
// Libraries that can't be shared are left out.
func (s *Syncer) SetShares(ctx context.Context, linkID uuid.UUID, shares []ShareSetting) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		if _, err := q.LockActiveLink(ctx, linkID); errors.Is(err, pgx.ErrNoRows) {
			return nil // it has ended meanwhile, and its shares with it
		} else if err != nil {
			return err
		}
		if err := q.DeleteLinkShares(ctx, linkID); err != nil {
			return err
		}
		for _, sh := range shares {
			labels := sh.BlockedLabels
			if labels == nil {
				labels = []string{}
			}
			if _, err := q.InsertLinkShare(ctx, gen.InsertLinkShareParams{LinkID: linkID, LibraryID: sh.LibraryID,
				MaxRating: opt(sh.MaxRating), BlockedLabels: labels, DirectOnly: sh.DirectOnly, Downloads: sh.Downloads}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("save shares: %w", err)
	}
	go s.Notify(context.WithoutCancel(ctx), linkID)
	return nil
}
