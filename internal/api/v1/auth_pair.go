package v1

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/linkshare"
)

// PairStore is the small key/value contract the pairing flow needs. Backed
// by Valkey in production; an in-memory map in tests.
type PairStore interface {
	Set(ctx context.Context, key, value string, ttl time.Duration) error
	// SetNX stores value only when key is absent and reports whether it did.
	SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	Get(ctx context.Context, key string) (string, error)
	Del(ctx context.Context, keys ...string) error
}

// ErrPairNotFound is returned by PairStore.Get when the key has expired or
// never existed. Implementations must surface this exact sentinel so the
// handler can distinguish "wrong PIN" from "Valkey unreachable".
var ErrPairNotFound = errors.New("pair: not found")

// PairTokenIssuer issues a TokenPair for a given user id. Provided by the
// auth service so the pair handler doesn't need to know how sessions are
// persisted.
//
// claimedBy is the sign-in (session id) that claimed the code, uuid.Nil when
// the claim recorded none. The issuer records it on the new session, so
// refresh-token reuse detection on that sign-in also revokes the API keys
// minted from the device it paired, and returns ErrPairClaimRevoked when
// that sign-in can no longer refresh: a claim made from a session that was
// burned or signed out before the device polled no longer stands.
type PairTokenIssuer func(ctx context.Context, userID, claimedBy uuid.UUID) (*TokenPair, error)

// ErrPairClaimRevoked is a PairTokenIssuer's refusal when the sign-in that
// claimed the code is gone. Poll answers it like an expired code.
var ErrPairClaimRevoked = errors.New("pair: the sign-in that claimed the code is gone")

const (
	pairCodeTTL    = 10 * time.Minute // pending code lifespan
	pairClaimTTL   = 5 * time.Minute  // window for native client to fetch tokens after claim
	pairPINMaxTry  = 8                // how many times we retry on PIN collision before failing
	pairPINDigits  = 6                // PIN length, as displayed on the device
	pairKeyDev     = "pair:dev:"
	pairKeyPIN     = "pair:pin:"
	pairStatusOpen = "pending"
	pairStatusDone = "claimed"
)

// pairRecord is the JSON we serialise into Valkey for each pending pairing.
type pairRecord struct {
	PIN        string    `json:"pin"`
	Status     string    `json:"status"`
	UserID     string    `json:"user_id,omitempty"`
	DeviceName string    `json:"device_name,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
	// ClaimedBySession is the session id of the sign-in that claimed the
	// code (empty for a claim recorded before it was kept). Poll hands it to
	// the issuer: the device's session descends from it.
	ClaimedBySession string `json:"claimed_by_session,omitempty"`
	// Attestation about the device that REQUESTED the code, captured at
	// creation from the request itself rather than supplied by the claimer.
	//
	// None of this was recorded, so the confirmation page had nothing true to
	// show: the PIN is a bare number, and the only "device name" in the record
	// came from whoever was claiming, not from the device being authorised.
	// That made the flow trivially phishable — "OnScreen support: your Living
	// Room TV lost its link, go to /pair and enter 481920" — with nothing on
	// screen to contradict the story. Surfacing the requesting IP and client
	// lets a user notice that the request came from somewhere they are not.
	RequestIP string `json:"request_ip,omitempty"`
	// Outpost: on the main server, the outpost that asked for the code, and what
	// it is called. Such a code signs somebody in there, and never here.
	Outpost     uuid.UUID `json:"outpost,omitzero"`
	OutpostName string    `json:"outpost_name,omitempty"`
	// MainToken: on an outpost, what to ask the main server with whether
	// somebody approved the code there.
	MainToken string `json:"main_token,omitempty"`
	// ApprovedOnMain: that is where it was approved.
	ApprovedOnMain bool `json:"approved_on_main,omitempty"`
	// Web: a browser asked, and is signed in with cookies.
	Web         bool      `json:"web,omitempty"`
	UserAgent   string    `json:"user_agent,omitempty"`
	RequestedAt time.Time `json:"requested_at,omitempty"`
}

// truncate bounds an attacker-supplied header before it is persisted, so a
// pathological User-Agent cannot bloat the pair record.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// PairHandler implements the device-pairing endpoints.
type PairHandler struct {
	store  PairStore
	issuer PairTokenIssuer
	logger *slog.Logger
	audit  *audit.Logger
	main   MainPairing // on an outpost
	// member reports whether an account is one of an outpost's people.
	member func(ctx context.Context, outpost, user uuid.UUID) (bool, error)
	// live reports whether a sign-in still stands.
	live func(ctx context.Context, user, session uuid.UUID) (bool, error)

	mu     sync.Mutex
	limits map[uuid.UUID]*rate.Limiter // codes for each outpost
}

// MainPairing is how an outpost gets codes that can be approved on its main server
// too: accounts that sign in through a provider have no password to enter here.
// *linkshare.Syncer satisfies it.
type MainPairing interface {
	StartPairing(ctx context.Context, device, ip string) (pin, token string, err error)
	PollPairing(ctx context.Context, token string) (uuid.UUID, error)
}

// OnOutpost makes codes that the main server knows as well, while it can be reached.
func (h *PairHandler) OnOutpost(m MainPairing) *PairHandler {
	h.main = m
	return h
}

// WithHousehold lets this server's outposts ask for codes. member reports whether an
// account is one of an outpost's people, and live whether a sign-in still stands.
func (h *PairHandler) WithHousehold(member func(ctx context.Context, outpost, user uuid.UUID) (bool, error), live func(ctx context.Context, user, session uuid.UUID) (bool, error)) *PairHandler {
	h.member, h.live = member, live
	return h
}

// NewPairHandler constructs a PairHandler.
func NewPairHandler(store PairStore, issuer PairTokenIssuer, logger *slog.Logger) *PairHandler {
	return &PairHandler{store: store, issuer: issuer, logger: logger}
}

// WithAudit attaches an audit logger. Pairing mints a 30-day session — the
// same durable credential a password login produces — and was the only such
// path writing no audit row at all, so an operator reviewing "how did this
// device get access" found nothing. Returns the handler for chaining.
func (h *PairHandler) WithAudit(a *audit.Logger) *PairHandler {
	h.audit = a
	return h
}

// CreateCode handles POST /api/v1/auth/pair/code.
//
// No auth required — the native client (TV, phone) calls this on its own to
// kick off pairing. Returns a 6-digit PIN to display on screen plus an
// opaque device_token the client uses to poll.
//
// The body is optional: {"web": true} from a browser, which Poll then signs in with
// cookies. On an outpost, on_main says that the code can be approved on the main
// server too.
func (h *PairHandler) CreateCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Web bool `json:"web"`
	}
	// Apps send no body, or an empty one.
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body)
	rec := pairRecord{
		RequestIP: audit.ClientIP(r),
		UserAgent: truncate(r.UserAgent(), 200),
		Web:       body.Web,
	}
	var pin string
	if h.main != nil {
		var err error
		if pin, rec.MainToken, err = h.main.StartPairing(r.Context(), rec.UserAgent, rec.RequestIP); err != nil || !validPIN(pin) {
			h.logger.InfoContext(r.Context(), "pair: no code from the main server; this one can be approved here only", "err", err)
			pin, rec.MainToken = "", ""
		}
	}
	deviceToken, rec, err := h.create(r.Context(), rec, pin)
	if errors.Is(err, errPairBusy) {
		h.logger.ErrorContext(r.Context(), "pair: pin space exhausted")
		respond.Fail(w, r, http.StatusServiceUnavailable, "PAIR_BUSY", "error.pair.busy", nil)
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "pair: create code", "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.Created(w, r, map[string]any{
		"pin":          rec.PIN,
		"device_token": deviceToken,
		"expires_at":   rec.ExpiresAt,
		"poll_after":   2, // seconds — hint for client polling cadence
		"on_main":      rec.MainToken != "",
	})
}

var errPairBusy = errors.New("pair: no free code")

// create stores a new pending record under a code: pin, or one of its own if that is
// empty or taken.
func (h *PairHandler) create(ctx context.Context, rec pairRecord, pin string) (string, pairRecord, error) {
	deviceToken := uuid.NewString()
	rec.Status, rec.RequestedAt = pairStatusOpen, time.Now()
	rec.ExpiresAt = rec.RequestedAt.Add(pairCodeTTL)

	// Retry on PIN collision; with ~10⁶ PINs and 10-min TTL collisions are
	// rare but not impossible on a busy server.
	for i := 0; i < pairPINMaxTry && rec.PIN == ""; i++ {
		candidate := pin
		if i > 0 || candidate == "" {
			var err error
			if candidate, err = pinSource(); err != nil {
				return "", rec, fmt.Errorf("generate pin: %w", err)
			}
			rec.MainToken = "" // the main server doesn't know this one
		}
		// Reserve the PIN in ONE atomic step. The old Get-then-Set let a code
		// created in the gap overwrite a live PIN's reverse index, re-pointing
		// the PIN another TV is showing at a different device token.
		ok, err := h.store.SetNX(ctx, pairKeyPIN+candidate, deviceToken, pairCodeTTL)
		if err != nil {
			return "", rec, fmt.Errorf("reserve pin: %w", err)
		}
		if ok {
			rec.PIN = candidate
		}
	}
	if rec.PIN == "" {
		return "", rec, errPairBusy
	}
	body, err := json.Marshal(rec)
	if err == nil {
		err = h.store.Set(ctx, pairKeyDev+deviceToken, string(body), pairCodeTTL)
	}
	if err != nil {
		_ = h.store.Del(ctx, pairKeyPIN+rec.PIN) // release the one we reserved
		return "", rec, fmt.Errorf("store code: %w", err)
	}
	return deviceToken, rec, nil
}

// record reads what a device token stands for.
func (h *PairHandler) record(ctx context.Context, deviceToken string) (rec pairRecord, err error) {
	raw, err := h.store.Get(ctx, pairKeyDev+deviceToken)
	if err != nil {
		return rec, err
	}
	return rec, json.Unmarshal([]byte(raw), &rec)
}

// An outpost gets at most this many codes: as many at once, and one more each
// interval. So a box that somebody tampered with can't use up the codes.
const (
	outpostCodes        = 20
	outpostCodeInterval = 30 * time.Second
)

var errTooManyCodes = errors.New("pair: this outpost asked for too many codes")

// StartOutpostPairing makes a code that signs somebody in on an outpost once they
// approve it on this server; see linkshare.Pairing.
func (h *PairHandler) StartOutpostPairing(ctx context.Context, outpost uuid.UUID, name, device, ip string) (pin, token string, err error) {
	h.mu.Lock()
	l := h.limits[outpost]
	if l == nil {
		if h.limits == nil {
			h.limits = map[uuid.UUID]*rate.Limiter{}
		}
		l = rate.NewLimiter(rate.Every(outpostCodeInterval), outpostCodes)
		h.limits[outpost] = l
	}
	h.mu.Unlock()
	if !l.Allow() {
		return "", "", errTooManyCodes
	}
	token, rec, err := h.create(ctx, pairRecord{Outpost: outpost, OutpostName: name, UserAgent: truncate(device, 200), RequestIP: truncate(ip, 64)}, "")
	return rec.PIN, token, err
}

// PollOutpostPairing returns who approved such a code; see linkshare.Pairing.
func (h *PairHandler) PollOutpostPairing(ctx context.Context, outpost uuid.UUID, token string) (uuid.UUID, error) {
	rec, err := h.record(ctx, token)
	switch {
	case errors.Is(err, ErrPairNotFound), err == nil && (rec.Outpost == uuid.Nil || rec.Outpost != outpost):
		return uuid.Nil, linkshare.ErrPairingOver
	case err != nil:
		return uuid.Nil, err
	case rec.Status != pairStatusDone:
		return uuid.Nil, nil
	}
	user, err := uuid.Parse(rec.UserID)
	if err != nil {
		return uuid.Nil, err
	}
	// The sign-in that approved it may have been ended since, as a stolen one.
	by, err := uuid.Parse(rec.ClaimedBySession)
	if err != nil || h.live == nil {
		return uuid.Nil, linkshare.ErrPairingOver
	}
	if ok, err := h.live(ctx, user, by); err != nil {
		return uuid.Nil, err
	} else if !ok {
		h.logger.WarnContext(ctx, "pair: the session that approved an outpost's code is gone", "user_id", user, "claimed_by_session", by)
		return uuid.Nil, linkshare.ErrPairingOver
	}
	// Once: whoever asks again gets ErrPairingOver.
	return user, h.store.Del(ctx, pairKeyDev+token, pairKeyPIN+rec.PIN)
}

// askMain looks whether a code of an outpost was approved on the main server, and
// marks the record then.
func (h *PairHandler) askMain(ctx context.Context, rec *pairRecord) {
	user, err := h.main.PollPairing(ctx, rec.MainToken)
	if err != nil || user == uuid.Nil {
		return // it can still be approved here
	}
	rec.Status, rec.UserID, rec.ClaimedBySession = pairStatusDone, user.String(), ""
}

// Poll handles GET /api/v1/auth/pair/poll.
//
// The device_token is passed via `Authorization: Bearer <token>` — and
// only via the header — so it never appears in reverse-proxy access
// logs, CDN caches, browser history, referer headers, or OTel span
// attributes. The earlier `?device_token=...` query fallback was
// removed for log-leak hygiene.
//
// No user auth required; the device_token itself is the one-shot
// credential. Returns 202 while pending, 200 with TokenPair once
// claimed (and consumes the record), 410 once expired or already
// collected.
//
// Every answer is no-store. The URL is the same for every device (the
// token travels in the header), and Chromium treats a 410 that carries no
// freshness information as fresh for good: after one expired PIN, every
// later poll from that web view was answered from its disk cache with the
// same 410, so the TV app made a new code every two seconds and never
// signed in (an Xbox, 2026-12-22). The 200 carries the token pair.
func (h *PairHandler) Poll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	deviceToken := extractDeviceToken(r)
	if deviceToken == "" {
		respond.BadRequest(w, r, "device_token is required (pass as Authorization: Bearer <token>)")
		return
	}
	raw, err := h.store.Get(r.Context(), pairKeyDev+deviceToken)
	if err != nil {
		if errors.Is(err, ErrPairNotFound) {
			respond.Fail(w, r, http.StatusGone, "PAIR_EXPIRED", "error.pair.expiredOrUsed", nil)
			return
		}
		h.logger.ErrorContext(r.Context(), "pair: store get dev", "err", err)
		respond.InternalError(w, r)
		return
	}
	var rec pairRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		respond.InternalError(w, r)
		return
	}

	if rec.Outpost != uuid.Nil {
		// It signs somebody in on that outpost, which asks over its link.
		respond.Fail(w, r, http.StatusGone, "PAIR_EXPIRED", "error.pair.expiredOrUsed", nil)
		return
	}
	if rec.Status != pairStatusDone && h.main != nil && rec.MainToken != "" {
		h.askMain(r.Context(), &rec)
		// Kept, since the main server says it only once and the account may still
		// be on its way here.
		if rec.Status == pairStatusDone {
			rec.ApprovedOnMain, rec.ExpiresAt = true, time.Now().Add(pairClaimTTL)
			if body, err := json.Marshal(rec); err == nil {
				_ = h.store.Set(r.Context(), pairKeyDev+deviceToken, string(body), pairClaimTTL)
			}
		}
	}
	if rec.Status != pairStatusDone {
		respond.JSON(w, r, http.StatusAccepted, map[string]any{
			"status":     rec.Status,
			"expires_at": rec.ExpiresAt,
		})
		return
	}

	uid, err := uuid.Parse(rec.UserID)
	if err != nil {
		respond.InternalError(w, r)
		return
	}
	var claimedBy uuid.UUID
	if rec.ClaimedBySession != "" {
		if claimedBy, err = uuid.Parse(rec.ClaimedBySession); err != nil {
			respond.InternalError(w, r)
			return
		}
	}
	pair, err := h.issuer(r.Context(), uid, claimedBy)
	if err != nil && rec.ApprovedOnMain && r.Context().Err() == nil {
		h.logger.InfoContext(r.Context(), "pair: approved on the main server; the account isn't here yet", "user_id", uid, "err", err)
		respond.JSON(w, r, http.StatusAccepted, map[string]any{"status": pairStatusOpen, "expires_at": rec.ExpiresAt})
		return
	}
	if err != nil {
		if errors.Is(err, ErrPairClaimRevoked) {
			// The sign-in that authorised this device was signed out or burned
			// (refresh-token theft) after the claim: no session for it. The
			// record is spent; the device starts over.
			h.logger.WarnContext(r.Context(), "pair: claiming session is gone; refusing to sign the device in",
				"user_id", uid, "claimed_by_session", claimedBy)
			_ = h.store.Del(r.Context(), pairKeyDev+deviceToken, pairKeyPIN+rec.PIN)
			respond.Fail(w, r, http.StatusGone, "PAIR_EXPIRED", "error.pair.expiredOrUsed", nil)
			return
		}
		h.logger.ErrorContext(r.Context(), "pair: issue token", "err", err)
		respond.InternalError(w, r)
		return
	}

	// One-shot: delete both keys so the same device_token can't redeem twice.
	_ = h.store.Del(r.Context(), pairKeyDev+deviceToken, pairKeyPIN+rec.PIN)

	if rec.ApprovedOnMain && h.audit != nil { // Claim, which logs it otherwise, ran there
		h.audit.Log(r.Context(), &uid, audit.ActionLoginSuccess, pair.Username, map[string]any{
			"method": "device_pair", "approved_on": "main_server", "device_ip": rec.RequestIP, "device_agent": rec.UserAgent,
		}, audit.ClientIP(r))
	}
	if rec.Web {
		setAuthCookies(w, r, pair)
	}
	respond.Success(w, r, pair)
}

// Pending handles GET /api/v1/auth/pair/pending?pin=NNNNNN.
//
// Returns ONLY descriptive facts about the device that requested a pending
// code, so the confirmation page can tell the user what they are about to
// authorise instead of showing them a bare six-digit number. Authenticated and
// throttled per account like Claim (its own bucket of the same size), because
// it answers "does this PIN exist" — which is not free information even
// though the PIN space is already rate-limited.
//
// Deliberately returns NO token, no user id, and nothing that advances the
// pairing: it is a read for the human in the loop.
func (h *PairHandler) Pending(w http.ResponseWriter, r *http.Request) {
	if middleware.ClaimsFromContext(r.Context()) == nil {
		respond.Unauthorized(w, r)
		return
	}
	pin := strings.TrimSpace(r.URL.Query().Get("pin"))
	if len(pin) != pairPINDigits {
		respond.BadRequestT(w, r, "error.pair.invalidPin", nil)
		return
	}
	// The PIN index maps to the device TOKEN, not the record; the JSON record
	// lives under the device key. Resolve PIN -> token -> record. The previous
	// code unmarshalled the raw token string as a pairRecord, which always
	// failed, so this endpoint always 404'd and the confirmation page never
	// showed the requesting device's IP / user-agent — leaving the human with
	// nothing but the attacker-suppliable device_name to judge a pairing by.
	deviceToken, err := h.store.Get(r.Context(), pairKeyPIN+pin)
	if err != nil || deviceToken == "" {
		// 404 for both "no such PIN" and a store error — the caller learns
		// nothing either way.
		respond.NotFound(w, r)
		return
	}
	raw, err := h.store.Get(r.Context(), pairKeyDev+deviceToken)
	if err != nil {
		respond.NotFound(w, r)
		return
	}
	var rec pairRecord
	if jerr := json.Unmarshal([]byte(raw), &rec); jerr != nil {
		respond.NotFound(w, r)
		return
	}
	if rec.Status != pairStatusOpen || time.Now().After(rec.ExpiresAt) {
		respond.NotFound(w, r)
		return
	}
	respond.Success(w, r, map[string]any{
		"ip":           rec.RequestIP,
		"user_agent":   rec.UserAgent,
		"requested_at": rec.RequestedAt,
		"outpost":      rec.OutpostName, // empty: a device of this server
	})
}

// Claim handles POST /api/v1/auth/pair/claim — authenticated user binds the
// PIN they typed in their browser to their account, authorising the device.
func (h *PairHandler) Claim(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	// A PIN-switched session must not authorise a device.
	//
	// /auth/pin-switch deliberately mints an EPHEMERAL credential: Switched=true
	// and no refresh token, so entering a household profile with a 4-digit PIN
	// grants no durable access. Pairing bypassed that entirely — Claim accepted
	// the switched token, and Poll then issued a full pair through
	// issueTokenPair, which never sets Switched and does create a 30-day refresh
	// session. Two requests turned a deliberately-weak profile session into a
	// stronger credential than the switch itself was ever allowed to produce.
	// Pair from the account you actually signed in as.
	if claims.Switched {
		respond.Fail(w, r, http.StatusForbidden, "PAIR_SWITCHED", "error.pair.switched", nil)
		return
	}

	var body struct {
		PIN        string `json:"pin"`
		DeviceName string `json:"device_name"`
		// Outpost is sent by an app that approves a code by itself, which nobody has looked
		// at: it has to be one of that outpost. Whoever is at the outpost's address could
		// otherwise pass on a code of this server, and be signed in here.
		Outpost *uuid.UUID `json:"outpost"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	body.PIN = strings.TrimSpace(body.PIN)
	if !validPIN(body.PIN) {
		respond.BadRequestT(w, r, "error.pair.pinDigits", nil)
		return
	}

	deviceToken, err := h.store.Get(r.Context(), pairKeyPIN+body.PIN)
	if err != nil {
		if errors.Is(err, ErrPairNotFound) {
			respond.Fail(w, r, http.StatusNotFound, "PAIR_INVALID", "error.pair.notRecognised", nil)
			return
		}
		h.logger.ErrorContext(r.Context(), "pair: store get pin", "err", err)
		respond.InternalError(w, r)
		return
	}
	raw, err := h.store.Get(r.Context(), pairKeyDev+deviceToken)
	if err != nil {
		if errors.Is(err, ErrPairNotFound) {
			respond.Fail(w, r, http.StatusGone, "PAIR_EXPIRED", "error.pair.expired", nil)
			return
		}
		respond.InternalError(w, r)
		return
	}
	var rec pairRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		respond.InternalError(w, r)
		return
	}
	if rec.Status == pairStatusDone {
		respond.Fail(w, r, http.StatusConflict, "PAIR_USED", "error.pair.used", nil)
		return
	}

	if body.Outpost != nil && (*body.Outpost == uuid.Nil || rec.Outpost != *body.Outpost) {
		h.logger.WarnContext(r.Context(), "pair: an app asked to approve a code that isn't its outpost's", "user_id", claims.UserID, "outpost", *body.Outpost)
		respond.Fail(w, r, http.StatusNotFound, "PAIR_INVALID", "error.pair.notRecognised", nil)
		return
	}
	if rec.Outpost != uuid.Nil {
		ok := false
		if h.member != nil {
			if ok, err = h.member(r.Context(), rec.Outpost, claims.UserID); err != nil {
				h.logger.ErrorContext(r.Context(), "pair: read a household", "err", err)
				respond.InternalError(w, r)
				return
			}
		}
		if !ok {
			respond.Fail(w, r, http.StatusForbidden, "PAIR_NOT_HOUSEHOLD", "outposts.notHousehold", map[string]any{"name": rec.OutpostName})
			return
		}
	}

	rec.Status = pairStatusDone
	rec.UserID = claims.UserID.String()
	// The device's session will descend from this sign-in: if it turns out
	// to be stolen, the theft response reaches what the device mints too.
	if claims.SessionID != uuid.Nil {
		rec.ClaimedBySession = claims.SessionID.String()
	}
	rec.DeviceName = strings.TrimSpace(body.DeviceName)
	rec.ExpiresAt = time.Now().Add(pairClaimTTL)
	updated, err := json.Marshal(rec)
	if err != nil {
		respond.InternalError(w, r)
		return
	}
	if err := h.store.Set(r.Context(), pairKeyDev+deviceToken, string(updated), pairClaimTTL); err != nil {
		respond.InternalError(w, r)
		return
	}
	// Drop the PIN reverse-index immediately — the code is spent, even if
	// the device hasn't picked up its tokens yet.
	_ = h.store.Del(r.Context(), pairKeyPIN+body.PIN)

	// Audit: this authorises a 30-day session for the caller's account, which
	// is the same durable grant a password login produces. Record who
	// authorised it and what the requesting device looked like, so "when did
	// this device get access, and from where" is answerable after the fact.
	if h.audit != nil {
		detail := map[string]any{
			"method":         "device_pair",
			"device_name":    rec.DeviceName,
			"device_ip":      rec.RequestIP,
			"device_agent":   rec.UserAgent,
			"code_requested": rec.RequestedAt,
		}
		if rec.Outpost != uuid.Nil {
			detail["outpost"] = rec.OutpostName
		}
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionLoginSuccess, claims.UserID.String(), detail, audit.ClientIP(r))
	}

	respond.Success(w, r, map[string]any{
		"status":      rec.Status,
		"device_name": rec.DeviceName,
	})
}

// pinSource draws PIN candidates; tests replace it to force collisions.
var pinSource = randomPIN

// randomPIN returns a 6-digit zero-padded PIN drawn from crypto/rand.
// Rejection-samples to eliminate modulo bias — without this, values
// 0..967,295 would occur ~0.023% more often than 967,296..999,999.
// The expected retry rate is <1%; in practice this completes on the
// first iteration almost always.
func randomPIN() (string, error) {
	const pinSpace uint32 = 1_000_000
	// Largest multiple of pinSpace that fits in uint32; reads above
	// this threshold are discarded to keep the distribution uniform.
	const threshold = 4_294_000_000
	for {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		n := binary.BigEndian.Uint32(b[:])
		if n >= threshold {
			continue
		}
		return fmt.Sprintf("%06d", n%pinSpace), nil
	}
}

// extractDeviceToken pulls the one-shot device credential from the
// Authorization header. Header-only — query-string secrets land in
// nginx access logs, browser history, referer headers, and OTel span
// attributes, and a pair token is exactly the kind of high-value
// short-lived credential that survives long enough in those sinks to
// matter.
func extractDeviceToken(r *http.Request) string {
	bearer := r.Header.Get("Authorization")
	if !strings.HasPrefix(bearer, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(bearer, "Bearer "))
}

// validPIN reports whether s is exactly six ASCII digits.
func validPIN(s string) bool {
	if len(s) != 6 {
		return false
	}
	for i := 0; i < 6; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
