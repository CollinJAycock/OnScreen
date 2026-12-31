package link

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Link states, as stored and shown.
const (
	// StatusAwaitingApproval: the other server used our invite, and an admin
	// here must approve it. It can't connect yet.
	StatusAwaitingApproval = "awaiting_approval"
	// StatusAwaitingPeer: an admin here used their invite; they must approve.
	StatusAwaitingPeer = "awaiting_peer"
	// StatusActive: both sides agreed.
	StatusActive = "active"
	// StatusEnded: the other server ended the link. Kept so an admin sees why
	// its libraries are gone, until they remove it.
	StatusEnded = "ended"
)

// What the other end of a link is (links.kind).
const (
	// KindServer is another admin's server.
	KindServer = "server"
	// KindOutpost is an outpost of this server: a small one in a household's
	// home (docs/outposts-design.md).
	KindOutpost = "outpost"
	// KindMain is the main server of this outpost.
	KindMain = "main"
)

// Errors a Store returns.
var (
	ErrNotFound      = errors.New("link: not found")
	ErrInviteInvalid = errors.New("link: the invite was used, withdrawn or has expired")
	// ErrOtherKind is for a server that is linked as something else already.
	ErrOtherKind = errors.New("link: that server is linked in another way")
)

// Peer is another OnScreen server.
type Peer struct {
	ID          uuid.UUID
	Name        string
	Label       string // this admin's own name for it, if any
	Fingerprint Fingerprint
	Status      string
	Kind        string // KindServer when empty
	// Addresses were typed by an admin here; Learned came from the peer.
	Addresses []string
	Learned   []string
	// LastAddress is the one that last worked.
	LastAddress string
	Version     string
	LastSeen    time.Time
	CreatedAt   time.Time
}

// DisplayName is the admin's label, or the peer's own name.
func (p Peer) DisplayName() string {
	if p.Label != "" {
		return p.Label
	}
	return p.Name
}

// mayConnect reports whether the peer's key opens the link port.
func (p Peer) mayConnect() bool {
	return p.Status == StatusActive || p.Status == StatusAwaitingPeer
}

// Seen is what a connection taught us about a peer.
type Seen struct {
	Name        string
	Version     string
	Learned     []string
	LastAddress string // "" leaves the stored one
	At          time.Time
}

// OpenInvite is what the link port needs to recognise an invite.
type OpenInvite struct {
	ID         uuid.UUID
	SecretHash []byte
}

// inviteRetry is how long the server that used an invite may present it again,
// in case it didn't get the answer.
const inviteRetry = 10 * time.Minute

// Store keeps peers and invites (the links and link_invites tables).
type Store interface {
	Peers(ctx context.Context) ([]Peer, error)
	// UsableInvites lists the invites that would be accepted right now: unused
	// ones, and ones used in the last few minutes (inviteRetry).
	UsableInvites(ctx context.Context, now time.Time) ([]OpenInvite, error)
	// ClaimInvite uses an invite once and records the peer as awaiting
	// approval (or active, if an admin here already used the peer's own
	// code), in one transaction. The same peer presenting it again gets
	// the same answer for a few minutes, so a lost reply can be retried.
	// ErrInviteInvalid otherwise.
	//
	// p.Kind says what the peer is. An invite is for one kind: an outpost
	// needs a setup code, and is active at once, with the household that the
	// admin chose for the code.
	ClaimInvite(ctx context.Context, id uuid.UUID, secret Secret, p Peer, now time.Time) (Peer, error)
	RecordSeen(ctx context.Context, id uuid.UUID, s Seen) error
	// SavePeer records a peer whose code an admin here used. A peer that was
	// waiting for our approval becomes active: both sides have agreed.
	SavePeer(ctx context.Context, p Peer) (Peer, error)
	// Activate makes a waiting peer active; End marks a link ended.
	Activate(ctx context.Context, id uuid.UUID) error
	End(ctx context.Context, id uuid.UUID) error
	// Removed lists the outposts that an admin here has removed.
	Removed(ctx context.Context) ([]Fingerprint, error)
}
