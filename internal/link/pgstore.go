package link

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// PGStore keeps links in PostgreSQL. Beside what the Manager needs (Store) it
// has what the admin page does.
type PGStore struct {
	pool *pgxpool.Pool
	q    *gen.Queries
}

// NewPGStore builds the store. pool must be the writable one.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{pool: pool, q: gen.New(pool)} }

func peerFromRow(l gen.Link) (Peer, error) {
	fp, err := ParseFingerprint(l.PeerFingerprint)
	if err != nil {
		return Peer{}, err
	}
	p := Peer{ID: l.ID, Name: l.PeerName, Label: l.Label, Fingerprint: fp, Status: l.Status, Kind: l.Kind, Addresses: l.Addresses,
		Learned: l.LearnedAddresses, LastAddress: l.LastAddress, Version: l.PeerVersion, CreatedAt: l.CreatedAt.Time.UTC()}
	if l.LastSeenAt.Valid {
		p.LastSeen = l.LastSeenAt.Time.UTC()
	}
	return p, nil
}

func one(l gen.Link, err error) (Peer, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return Peer{}, ErrNotFound
	}
	if err != nil {
		return Peer{}, err
	}
	return peerFromRow(l)
}

func affected(n int64, err error) error {
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

func strs(s []string) []string {
	if s == nil {
		return []string{} // the columns are NOT NULL
	}
	return s
}

func ts(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// Peers lists every link, oldest first.
func (s *PGStore) Peers(ctx context.Context) ([]Peer, error) {
	rows, err := s.q.ListLinks(ctx)
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	out := make([]Peer, 0, len(rows))
	for _, r := range rows {
		p, err := peerFromRow(r)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// UsableInvites implements Store.
func (s *PGStore) UsableInvites(ctx context.Context, now time.Time) ([]OpenInvite, error) {
	rows, err := s.q.ListUsableLinkInvites(ctx, gen.ListUsableLinkInvitesParams{Now: ts(now), UsedSince: ts(now.Add(-inviteRetry))})
	if err != nil {
		return nil, fmt.Errorf("list usable invites: %w", err)
	}
	out := make([]OpenInvite, len(rows))
	for i, r := range rows {
		out[i] = OpenInvite{ID: r.ID, SecretHash: r.SecretHash}
	}
	return out, nil
}

// SavePeer implements Store.
func (s *PGStore) SavePeer(ctx context.Context, p Peer) (Peer, error) {
	out, err := one(s.q.SaveLinkFromCode(ctx, gen.SaveLinkFromCodeParams{
		PeerFingerprint: p.Fingerprint[:], PeerName: p.Name, Addresses: strs(p.Addresses),
		LearnedAddresses: strs(p.Learned), LastAddress: p.LastAddress, Kind: kindOf(p),
	}))
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.ConstraintName == "links_one_main" {
		return Peer{}, ErrHasMain
	}
	if errors.Is(err, ErrNotFound) {
		return Peer{}, ErrOtherKind
	}
	return out, err
}

func kindOf(p Peer) string {
	if p.Kind == "" {
		return KindServer
	}
	return p.Kind
}

// ClaimInvite implements Store.
func (s *PGStore) ClaimInvite(ctx context.Context, id uuid.UUID, secret Secret, p Peer, now time.Time) (Peer, error) {
	var out Peer
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		inv, err := q.LockLinkInvite(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInviteInvalid
		}
		if err != nil {
			return err
		}
		if !secret.Matches(inv.SecretHash) || !now.Before(inv.ExpiresAt.Time) || inv.Kind != kindOf(p) {
			return ErrInviteInvalid
		}
		if inv.UsedBy != nil {
			by, err := ParseFingerprint(inv.UsedBy)
			if err != nil || by != p.Fingerprint || now.Sub(inv.UsedAt.Time) > inviteRetry {
				return ErrInviteInvalid
			}
		}
		if err := q.UseLinkInvite(ctx, gen.UseLinkInviteParams{ID: id, UsedBy: p.Fingerprint[:], Now: ts(now)}); err != nil {
			return err
		}
		if inv.Kind == KindOutpost {
			out, err = s.claimOutpost(ctx, q, inv, p, now)
			return err
		}
		out, err = one(q.SaveLinkFromInvite(ctx, gen.SaveLinkFromInviteParams{
			PeerFingerprint: p.Fingerprint[:], PeerName: p.Name, PeerVersion: p.Version,
			Addresses: strs(p.Addresses), LearnedAddresses: strs(p.Learned), Now: ts(now),
		}))
		if errors.Is(err, ErrNotFound) {
			return ErrInviteInvalid // it is an outpost of this server
		}
		return err
	})
	return out, err
}

// RecordSeen implements Store.
func (s *PGStore) RecordSeen(ctx context.Context, id uuid.UUID, seen Seen) error {
	return s.q.RecordLinkSeen(ctx, gen.RecordLinkSeenParams{ID: id, PeerName: seen.Name, PeerVersion: seen.Version,
		LearnedAddresses: strs(seen.Learned), LastAddress: seen.LastAddress, SeenAt: ts(seen.At)})
}

// Activate implements Store. A link that is already active stays so.
func (s *PGStore) Activate(ctx context.Context, id uuid.UUID) error {
	n, err := s.q.ActivateLink(ctx, id)
	if err != nil || n > 0 {
		return err
	}
	p, err := one(s.q.GetLink(ctx, id))
	if err == nil && p.Status != StatusActive {
		return ErrNotFound
	}
	return err
}

// End implements Store.
func (s *PGStore) End(ctx context.Context, id uuid.UUID) error {
	_, err := s.finish(ctx, func(q *gen.Queries) (gen.Link, error) { return q.EndLink(ctx, id) })
	return err
}

// finish ends or removes a link, together with what was shared over it and
// the invite it came from.
func (s *PGStore) finish(ctx context.Context, do func(*gen.Queries) (gen.Link, error)) (Peer, error) {
	var out Peer
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		var err error
		if out, err = one(do(q)); err != nil {
			return err
		}
		// Nothing stays shared: if the two link again, it starts empty.
		if err := q.DeleteLinkShares(ctx, out.ID); err != nil {
			return err
		}
		if err := q.DeleteLinkAccounts(ctx, out.ID); err != nil {
			return err
		}
		return q.DeleteLinkInvitesUsedBy(ctx, out.Fingerprint[:])
	})
	return out, err
}

// Approve lets in a peer that used one of our invites.
func (s *PGStore) Approve(ctx context.Context, id uuid.UUID) error {
	return affected(s.q.ApproveLink(ctx, id))
}

// Update changes this admin's own name and addresses for a peer.
func (s *PGStore) Update(ctx context.Context, id uuid.UUID, label string, addresses []string) (Peer, error) {
	return one(s.q.UpdateLink(ctx, gen.UpdateLinkParams{ID: id, Label: label, Addresses: strs(addresses)}))
}

// Peer returns one link.
func (s *PGStore) Peer(ctx context.Context, id uuid.UUID) (Peer, error) {
	return one(s.q.GetLink(ctx, id))
}

// Remove ends a link from this side and forgets the peer.
func (s *PGStore) Remove(ctx context.Context, id uuid.UUID) (Peer, error) {
	return s.finish(ctx, func(q *gen.Queries) (gen.Link, error) {
		l, err := q.DeleteLink(ctx, id)
		if err != nil || l.Kind != KindOutpost {
			return l, err
		}
		return l, q.RememberRemovedOutpost(ctx, l.PeerFingerprint)
	})
}

// Removed implements Store.
func (s *PGStore) Removed(ctx context.Context) ([]Fingerprint, error) {
	rows, err := s.q.ListRemovedOutposts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list removed outposts: %w", err)
	}
	out := make([]Fingerprint, 0, len(rows))
	for _, r := range rows {
		if fp, err := ParseFingerprint(r); err == nil {
			out = append(out, fp)
		}
	}
	return out, nil
}

// Invite is one that hasn't been used yet.
type Invite struct {
	ID        uuid.UUID
	Kind      string // what it is for: KindServer or KindOutpost
	CreatedAt time.Time
	ExpiresAt time.Time
}

func inviteFromRow(r gen.LinkInvite) Invite {
	return Invite{ID: r.ID, Kind: r.Kind, CreatedAt: r.CreatedAt.Time.UTC(), ExpiresAt: r.ExpiresAt.Time.UTC()}
}

// CreateInvite stores a new invite and clears out long-expired ones.
func (s *PGStore) CreateInvite(ctx context.Context, secret Secret, by uuid.UUID, expires time.Time) (Invite, error) {
	_ = s.q.DeleteOldLinkInvites(ctx)
	r, err := s.q.CreateLinkInvite(ctx, gen.CreateLinkInviteParams{SecretHash: secret.Hash(),
		CreatedBy: pgtype.UUID{Bytes: by, Valid: by != uuid.Nil}, ExpiresAt: ts(expires), Kind: KindServer})
	if err != nil {
		return Invite{}, fmt.Errorf("create invite: %w", err)
	}
	return inviteFromRow(r), nil
}

// OpenInvites lists the invites that could still be used.
func (s *PGStore) OpenInvites(ctx context.Context) ([]Invite, error) {
	rows, err := s.q.ListOpenLinkInvites(ctx)
	if err != nil {
		return nil, fmt.Errorf("list invites: %w", err)
	}
	out := make([]Invite, 0, len(rows))
	for _, r := range rows {
		out = append(out, inviteFromRow(r))
	}
	return out, nil
}

// DeleteInvite withdraws an unused invite.
func (s *PGStore) DeleteInvite(ctx context.Context, id uuid.UUID) error {
	return affected(s.q.DeleteLinkInvite(ctx, id))
}
