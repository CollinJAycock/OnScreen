package link

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// Errors about households.
var (
	// ErrNoAccounts: an outpost needs at least one account.
	ErrNoAccounts = errors.New("link: an outpost needs at least one account")
	// ErrAccount: one that doesn't exist (any more), or a profile.
	ErrAccount = errors.New("link: not an account that can be on an outpost")
)

// maxAccounts is how many accounts one household may have.
const maxAccounts = 20

// Household is who an outpost is for. Profiles come with their accounts.
type Household struct {
	Accounts []uuid.UUID
	// Caretaker, one of the accounts, looks after the box in the home. Nobody
	// does if it is uuid.Nil.
	Caretaker uuid.UUID
}

// OutpostAccount is one account of a household, for the admin.
type OutpostAccount struct {
	ID        uuid.UUID
	Username  string
	Profiles  int
	Caretaker bool
	Admin     bool // only from Candidates
}

// check sorts out a household before it is saved.
func (h Household) check() error {
	seen := map[uuid.UUID]bool{}
	for _, id := range h.Accounts {
		if id == uuid.Nil || seen[id] {
			return ErrAccount
		}
		seen[id] = true
	}
	switch {
	case len(seen) == 0:
		return ErrNoAccounts
	case len(seen) > maxAccounts, h.Caretaker != uuid.Nil && !seen[h.Caretaker]:
		return ErrAccount
	}
	return nil
}

func (h Household) save(insert func(id uuid.UUID, caretaker bool) (int64, error)) error {
	for _, id := range h.Accounts {
		if n, err := insert(id, id == h.Caretaker); err != nil {
			return err
		} else if n == 0 {
			return ErrAccount
		}
	}
	return nil
}

// CreateOutpostInvite makes a setup code's invite, with the household it is for.
func (s *PGStore) CreateOutpostInvite(ctx context.Context, secret Secret, by uuid.UUID, expires time.Time, h Household) (Invite, error) {
	if err := h.check(); err != nil {
		return Invite{}, err
	}
	_ = s.q.DeleteOldLinkInvites(ctx)
	var out Invite
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		r, err := q.CreateLinkInvite(ctx, gen.CreateLinkInviteParams{SecretHash: secret.Hash(),
			CreatedBy: pgtype.UUID{Bytes: by, Valid: by != uuid.Nil}, ExpiresAt: ts(expires), Kind: KindOutpost})
		if err != nil {
			return fmt.Errorf("create setup code: %w", err)
		}
		out = inviteFromRow(r)
		return h.save(func(id uuid.UUID, caretaker bool) (int64, error) {
			return q.InsertInviteAccount(ctx, gen.InsertInviteAccountParams{InviteID: r.ID, UserID: id, Caretaker: caretaker})
		})
	})
	return out, err
}

// SetHousehold replaces the accounts of an outpost.
func (s *PGStore) SetHousehold(ctx context.Context, id uuid.UUID, h Household) error {
	if err := h.check(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		if l, err := q.LockActiveLink(ctx, id); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		} else if l.Kind != KindOutpost {
			return ErrNotFound
		}
		if err := q.DeleteLinkAccounts(ctx, id); err != nil {
			return err
		}
		return h.save(func(user uuid.UUID, caretaker bool) (int64, error) {
			return q.InsertLinkAccount(ctx, gen.InsertLinkAccountParams{LinkID: id, UserID: user, Caretaker: caretaker})
		})
	})
}

// Households returns the accounts of every outpost, by the id of its link, and
// those of the setup codes that weren't used yet, by the id of the invite.
func (s *PGStore) Households(ctx context.Context) (map[uuid.UUID][]OutpostAccount, error) {
	rows, err := s.q.ListOutpostAccounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list households: %w", err)
	}
	out := map[uuid.UUID][]OutpostAccount{}
	for _, r := range rows {
		out[r.OwnerID] = append(out[r.OwnerID], OutpostAccount{ID: r.ID, Username: r.Username, Profiles: int(r.Profiles), Caretaker: r.Caretaker})
	}
	return out, nil
}

// Candidates returns who can be on an outpost.
func (s *PGStore) Candidates(ctx context.Context) ([]OutpostAccount, error) {
	rows, err := s.q.ListHouseholdCandidates(ctx)
	if err != nil {
		return nil, fmt.Errorf("list accounts for outposts: %w", err)
	}
	out := make([]OutpostAccount, len(rows))
	for i, r := range rows {
		out[i] = OutpostAccount{ID: r.ID, Username: r.Username, Profiles: int(r.Profiles), Admin: r.IsAdmin}
	}
	return out, nil
}

// claimOutpost records an outpost that used its setup code.
func (s *PGStore) claimOutpost(ctx context.Context, q *gen.Queries, inv gen.LinkInvite, p Peer, now time.Time) (Peer, error) {
	// The answer got lost, and it asks again: the household may have been
	// changed since.
	if inv.UsedBy != nil {
		if out, err := one(q.GetActiveOutpost(ctx, p.Fingerprint[:])); !errors.Is(err, ErrNotFound) {
			return out, err
		}
	}
	out, err := one(q.SaveOutpostFromInvite(ctx, gen.SaveOutpostFromInviteParams{
		PeerFingerprint: p.Fingerprint[:], PeerName: p.Name, PeerVersion: p.Version, Now: ts(now)}))
	if err != nil {
		return Peer{}, err
	}
	if err := q.ForgetRemovedOutpost(ctx, p.Fingerprint[:]); err != nil {
		return Peer{}, err
	}
	// Whatever it was before: only this household, and nothing shared by hand.
	if err := q.DeleteLinkShares(ctx, out.ID); err != nil {
		return Peer{}, err
	}
	if err := q.DeleteLinkAccounts(ctx, out.ID); err != nil {
		return Peer{}, err
	}
	n, err := q.TakeInviteAccounts(ctx, gen.TakeInviteAccountsParams{LinkID: out.ID, InviteID: inv.ID})
	if err != nil {
		return Peer{}, err
	}
	if n == 0 { // all of its accounts were deleted since
		return Peer{}, ErrInviteInvalid
	}
	return out, nil
}
