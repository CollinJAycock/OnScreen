package v1

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/i18n"
	"github.com/onscreen/onscreen/internal/streaming"
	"github.com/onscreen/onscreen/internal/transcode"
)

// streamSessionLister lists the server's transcode / remux sessions.
// Satisfied by *transcode.SessionStore.
type streamSessionLister interface {
	List(ctx context.Context) ([]transcode.Session, error)
}

// StreamLimit enforces the admin's per-user concurrent-stream limit
// (users.max_concurrent_streams) across every kind of playback. Transcode
// Start used to count only its own sessions, so direct plays — most of a
// household's streams — never counted and the limit held only for
// transcodes. It counts a user's live transcode sessions plus their direct
// plays, which the stream tracker sees from byte traffic and progress
// heartbeats.
//
// Only an admin-set limit is enforced here. With none set, playback behaves
// as before: Start's built-in cap of 5 transcode sessions still guards the
// encoders, and direct plays are unlimited.
//
// The limit is the household's. A managed profile inherits its owner's limit
// (GetUserStreamCaps), and its streams count together with the owner's and
// every other profile's: counting per account let a user capped at one stream
// create profiles and play one more on each. An account without profiles is
// a household of one.
type StreamLimit struct {
	caps     StreamLimitCaps
	sessions streamSessionLister
	tracker  *streaming.Tracker
}

// StreamLimitCaps is what the limit reads per request: the user's admin-set
// caps, and the accounts whose streams share them. Satisfied by cmd/server's
// streamCapsAdapter.
type StreamLimitCaps interface {
	UserStreamCapsReader
	// HouseholdMembers returns the owning account and every managed profile
	// beneath it, whichever of them userID is.
	HouseholdMembers(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error)
}

// NewStreamLimit builds the limit. Any nil part disables the matching half:
// no caps reader = never enforced, no tracker = direct plays not counted.
func NewStreamLimit(caps StreamLimitCaps, sessions streamSessionLister, tracker *streaming.Tracker) *StreamLimit {
	return &StreamLimit{caps: caps, sessions: sessions, tracker: tracker}
}

// streamRequest identifies the playback being asked for: who, from which
// client address, and which item. The user's existing streams of the same
// item and from the same address are not counted against it — the first is
// a device taking over (Start supersedes it), the second the same device
// moving on (the next track of an album, the next episode).
type streamRequest struct {
	user     uuid.UUID
	clientIP string
	item     uuid.UUID
	// members is the rest of user's household (see StreamLimit), filled in by
	// StreamLimit before counting; nil counts only user's own streams.
	members map[uuid.UUID]bool
}

// counts reports whether a stream of uid counts toward the request's limit:
// the requester's own, or another account of the same household.
func (req streamRequest) counts(uid uuid.UUID) bool {
	return uid == req.user || req.members[uid]
}

// withHousehold fills in req.members. A lookup failure counts the requester
// alone, failing open like a caps read error.
func (l *StreamLimit) withHousehold(ctx context.Context, req streamRequest) streamRequest {
	if l == nil || l.caps == nil {
		return req
	}
	ids, err := l.caps.HouseholdMembers(ctx, req.user)
	if err != nil || len(ids) == 0 {
		return req
	}
	req.members = make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		req.members[id] = true
	}
	return req
}

// limitFor returns the user's admin-set limit, 0 when none.
func (l *StreamLimit) limitFor(ctx context.Context, user uuid.UUID) int {
	if l == nil || l.caps == nil {
		return 0
	}
	c, err := l.caps.GetStreamCaps(ctx, user)
	if err != nil {
		return 0 // fail open: a caps read error must not block playback
	}
	return c.ConcurrentStreams
}

// limited reports whether an admin-set limit applies to user, so their direct
// plays must keep reaching this server to be counted (see offloadTTL). A caps
// read error counts as limited: unlike limitFor, the cost of guessing wrong
// here is bandwidth, not a blocked stream.
func (l *StreamLimit) limited(ctx context.Context, user uuid.UUID) bool {
	if l == nil || l.caps == nil {
		return false
	}
	c, err := l.caps.GetStreamCaps(ctx, user)
	return err != nil || c.ConcurrentStreams > 0
}

// directStreams counts what transcode Start's own session count doesn't see:
// the household's direct plays on other devices, and the transcode sessions
// of the household's other accounts. Start counts the requester's own
// sessions itself (SessionStore.CountByUser / CreateWithUserCap) against what
// this leaves of the limit.
func (l *StreamLimit) directStreams(ctx context.Context, req streamRequest) int {
	if l == nil {
		return 0
	}
	req = l.withHousehold(ctx, req)
	var sessions []transcode.Session
	if l.sessions != nil {
		sessions, _ = l.sessions.List(ctx)
	}
	n := countMemberTranscodeStreams(sessions, req, time.Now())
	if l.tracker != nil {
		n += countDirectStreams(sessions, l.tracker.List(), req)
	}
	return n
}

// otherStreams counts every stream of the household's that the requested one
// would join: live transcode sessions and direct plays, minus the ones
// streamRequest excludes.
func (l *StreamLimit) otherStreams(ctx context.Context, req streamRequest) int {
	if l == nil {
		return 0
	}
	req = l.withHousehold(ctx, req)
	var sessions []transcode.Session
	if l.sessions != nil {
		sessions, _ = l.sessions.List(ctx)
	}
	var entries []streaming.Entry
	if l.tracker != nil {
		entries = l.tracker.List()
	}
	return countTranscodeStreams(sessions, req, time.Now()) + countDirectStreams(sessions, entries, req)
}

// refuseStreamLimit answers 429 TOO_MANY_SESSIONS — the code transcode
// Start has always used for its session cap, which the clients already
// handle. The players show the message as-is, so it is written for the
// viewer.
func refuseStreamLimit(w http.ResponseWriter, r *http.Request, active, limit int) {
	respond.FailN(w, r, http.StatusTooManyRequests, "TOO_MANY_SESSIONS", "error.streamLimit.reached", limit,
		i18n.Params{"active": active})
}

// Blocks reports whether the requested playback is over the user's limit,
// writing the 429 when it is. Used by the play decision and by the direct
// stream routes; transcode Start folds directStreams into its own atomic
// session cap instead.
func (l *StreamLimit) Blocks(w http.ResponseWriter, r *http.Request, req streamRequest) bool {
	limit := l.limitFor(r.Context(), req.user)
	if limit <= 0 {
		return false
	}
	if n := l.otherStreams(r.Context(), req); n >= limit {
		refuseStreamLimit(w, r, n, limit)
		return true
	}
	return false
}

// countTranscodeStreams counts the household's live transcode / remux
// playbacks: parent sessions (an ABR rung is part of its parent's playback)
// active within transcode.ActiveSessionWindow — the same definition of live as
// SessionStore.CountByUser.
func countTranscodeStreams(sessions []transcode.Session, req streamRequest, now time.Time) int {
	return countLiveTranscodes(sessions, req, now, true)
}

// countMemberTranscodeStreams is countTranscodeStreams without the requester's
// own sessions: the household's other accounts only.
func countMemberTranscodeStreams(sessions []transcode.Session, req streamRequest, now time.Time) int {
	return countLiveTranscodes(sessions, req, now, false)
}

func countLiveTranscodes(sessions []transcode.Session, req streamRequest, now time.Time, includeSelf bool) int {
	n := 0
	for _, s := range sessions {
		if !req.counts(s.UserID) || s.ParentID != "" || (s.UserID == req.user && !includeSelf) {
			continue
		}
		// The requester's own playback of this item is the one being taken
		// over (Start supersedes it). Another account's isn't.
		if s.UserID == req.user && s.MediaItemID == req.item {
			continue
		}
		if s.ClientIP != "" && canonicalIP(s.ClientIP) == req.clientIP {
			continue
		}
		at := s.LastActivityAt
		if at.IsZero() {
			at = s.CreatedAt
		}
		if now.Sub(at) <= transcode.ActiveSessionWindow {
			n++
		}
	}
	return n
}

// countDirectStreams counts the household's direct plays as one per client
// address: a player preloading the next track, or a byte-traffic entry
// lingering after the track change, is still one stream. Entries for an
// item one of that account's transcode sessions covers are that session's own
// traffic (its progress heartbeat, or a storage-less worker pulling the
// source) and aren't counted again. Expired entries are already gone: the
// tracker drops them after its TTL.
func countDirectStreams(sessions []transcode.Session, entries []streaming.Entry, req streamRequest) int {
	type userItem struct{ user, item uuid.UUID }
	covered := make(map[userItem]bool)
	for _, s := range sessions {
		if req.counts(s.UserID) {
			covered[userItem{s.UserID, s.MediaItemID}] = true
		}
	}
	clients := make(map[string]bool)
	for _, e := range entries {
		if !req.counts(e.UserID) || e.MediaItemID == uuid.Nil || covered[userItem{e.UserID, e.MediaItemID}] {
			continue
		}
		if e.UserID == req.user && e.MediaItemID == req.item {
			continue // the requester's own playback being taken over
		}
		ip := canonicalIP(e.ClientIP)
		if ip == req.clientIP {
			continue
		}
		clients[ip] = true
	}
	return len(clients)
}

// BlocksNewStream is Blocks for the direct stream routes, which see every
// range request of a playback: a request continuing a stream the tracker
// already holds for this viewer, client and item always passes, so only a
// stream's first request pays for the count.
func (l *StreamLimit) BlocksNewStream(w http.ResponseWriter, r *http.Request, req streamRequest) bool {
	if l == nil || l.caps == nil {
		return false
	}
	if l.tracker != nil && l.tracker.HasStream(req.user, req.clientIP, req.item) {
		return false
	}
	return l.Blocks(w, r, req)
}
