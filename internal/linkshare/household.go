package linkshare

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// What an outpost asks its main server about people, besides who may see what
// (docs/outposts-design.md, section 4).
const (
	pathHousehold = "/link/v1/household"
	pathSignIn    = "/link/v1/sign-in"
	pathPair      = "/link/v1/pair"
	pathPairPoll  = "/link/v1/pair/poll"
)

// SignIn is the main server's answer about a password or PIN.
type SignIn string

const (
	// SignInNo: wrong, or there is none.
	SignInNo SignIn = "no"
	SignInOK SignIn = "ok"
	// SignInLater: too many wrong ones, so it wasn't looked at.
	SignInLater SignIn = "later"
	// SignInCode: the password is right, and the account asks for a second
	// factor as well.
	SignInCode SignIn = "code"
)

// Accounts checks passwords and PINs for outposts. Its limits on wrong ones count
// for all of them together, and for this server's own sign-in.
type Accounts interface {
	// CheckPassword also returns, with SignInCode, a challenge that CheckCode
	// takes once.
	CheckPassword(ctx context.Context, from link.Peer, user uuid.UUID, password string) (res SignIn, challenge string, err error)
	CheckCode(ctx context.Context, from link.Peer, user uuid.UUID, challenge, code string) (SignIn, error)
	CheckPIN(ctx context.Context, from link.Peer, user uuid.UUID, pin string) (SignIn, error)
}

// Pairing hands out codes for signing in on an outpost that somebody who is signed
// in on this server approves here.
type Pairing interface {
	// StartOutpostPairing returns the code to show, and a token to ask with
	// whether it was approved. device and ip are of whoever will be signed in.
	StartOutpostPairing(ctx context.Context, outpost uuid.UUID, name, device, ip string) (pin, token string, err error)
	// PollOutpostPairing returns who approved it, once; uuid.Nil while nobody
	// did. ErrPairingOver when there is nothing to wait for.
	PollOutpostPairing(ctx context.Context, outpost uuid.UUID, token string) (uuid.UUID, error)
}

// ErrPairingOver is for a code that was used, has expired or never existed.
var ErrPairingOver = errors.New("linkshare: the code is no longer valid")

// WithAccounts lets outposts ask about signing in.
func (s *Share) WithAccounts(a Accounts, p Pairing) *Share {
	s.accounts, s.pairing = a, p
	return s
}

// person is somebody of the household. Never sent: password and PIN hashes, the
// e-mail address, and whether they are an admin.
type person struct {
	ID     uuid.UUID  `json:"id"`
	Parent *uuid.UUID `json:"parent,omitempty"` // the account a profile belongs to
	Name   string     `json:"name"`
	// Caretaker looks after the box in the home.
	Caretaker bool   `json:"caretaker,omitempty"`
	MaxRating string `json:"max_rating,omitempty"`
	Audio     string `json:"audio,omitempty"` // preferred languages
	Subtitles string `json:"subtitles,omitempty"`
	// PasswordTag and PINTag change with the password and the PIN, and are
	// empty without one. They can't be used to find either. Turning two-factor
	// sign-in on or off counts as another password, and so does signing the
	// account out everywhere.
	PasswordTag string `json:"password_tag,omitempty"`
	PINTag      string `json:"pin_tag,omitempty"`
	// Hours are a child's viewing hours. nil without any of their own: a profile then has
	// those of its account.
	Hours *hours `json:"hours,omitempty"`
}

// hours limit when and how long somebody watches: minutes a day, and minutes since
// midnight.
type hours struct {
	Daily *int32 `json:"daily,omitempty"`
	From  *int32 `json:"from,omitempty"`
	Until *int32 `json:"until,omitempty"`
}

func hoursOf(u gen.ListHouseholdRow) *hours {
	if !u.HasLimit {
		return nil
	}
	return &hours{Daily: u.DailyLimitMinutes, From: u.AllowedStartMinute, Until: u.AllowedEndMinute}
}

// clean drops what isn't a time of day. Limits that make no sense leave nobody without
// any: then only the daily one is dropped, or the other.
func (h *hours) clean() {
	minute := func(m *int32) bool { return m != nil && *m >= 0 && *m < 24*60 }
	if !minute(h.From) || !minute(h.Until) {
		h.From, h.Until = nil, nil
	}
	if h.Daily != nil && *h.Daily < 0 {
		h.Daily = nil
	}
}

type householdReply struct {
	People []person `json:"people"`
}

// passwordTag is another one after a new password, after two-factor sign-in was turned
// on or off, and after the account was signed out everywhere.
func (s *Share) passwordTag(u gen.ListHouseholdRow) string {
	what := "password"
	if u.TotpEnabled {
		what = "password+code"
	}
	secret := deref(u.PasswordHash)
	if u.SignedOutAt.Valid {
		secret += "\x00" + u.SignedOutAt.Time.UTC().Format(time.RFC3339Nano)
	}
	return s.secretTag(u.ID, what, &secret)
}

func (s *Share) secretTag(user uuid.UUID, what string, hash *string) string {
	if deref(hash) == "" {
		return ""
	}
	h := hmac.New(sha256.New, []byte(s.salt))
	h.Write(user[:])
	h.Write([]byte(what + "\x00" + *hash))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (s *Share) household(w http.ResponseWriter, r *http.Request, p link.Peer) {
	rows, err := s.q.ListHousehold(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, p, "list a household", err)
		return
	}
	out := householdReply{People: make([]person, len(rows))}
	for i, u := range rows {
		out.People[i] = person{ID: u.ID, Parent: uuidPtr(u.ParentUserID), Name: u.Username, Caretaker: u.Caretaker, MaxRating: deref(u.MaxContentRating),
			Audio: deref(u.PreferredAudioLang), Subtitles: deref(u.PreferredSubtitleLang),
			PasswordTag: s.passwordTag(u), PINTag: s.secretTag(u.ID, "pin", u.Pin), Hours: hoursOf(u)}
	}
	reply(w, r, out)
}

type signInRequest struct {
	Person   uuid.UUID `json:"person"`
	Password string    `json:"password,omitempty"`
	PIN      string    `json:"pin,omitempty"`
	// Challenge and Code go together: the second step after SignInCode.
	Challenge string `json:"challenge,omitempty"`
	Code      string `json:"code,omitempty"`
}

type signInReply struct {
	Result    SignIn `json:"result"`
	Challenge string `json:"challenge,omitempty"`
}

// inHousehold reports whether somebody is one of an outpost's people.
func (s *Share) inHousehold(ctx context.Context, outpost, user uuid.UUID) (bool, error) {
	rows, err := s.q.ListHousehold(ctx, outpost)
	return slices.ContainsFunc(rows, func(u gen.ListHouseholdRow) bool { return u.ID == user }), err
}

// signIn checks a password, a PIN or a second factor, for people of this outpost's
// household only.
func (s *Share) signIn(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req signInRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil ||
		(req.Code == "") != (req.Challenge == "") || count(req.Password != "", req.PIN != "", req.Code != "") != 1 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if s.accounts == nil {
		http.NotFound(w, r)
		return
	}
	if !s.allowance(p.ID).signIns.Allow() {
		reply(w, r, signInReply{Result: SignInLater})
		return
	}
	ok, err := s.inHousehold(r.Context(), p.ID, req.Person)
	if err != nil {
		s.fail(w, r, p, "read a household", err)
		return
	}
	out := signInReply{Result: SignInNo}
	switch {
	case !ok:
	case req.PIN != "":
		out.Result, err = s.accounts.CheckPIN(r.Context(), p, req.Person, req.PIN)
	case req.Code != "":
		out.Result, err = s.accounts.CheckCode(r.Context(), p, req.Person, req.Challenge, req.Code)
	default:
		out.Result, out.Challenge, err = s.accounts.CheckPassword(r.Context(), p, req.Person, req.Password)
	}
	if err != nil {
		s.fail(w, r, p, "check a sign-in", err)
		return
	}
	reply(w, r, out)
}

func count(is ...bool) (n int) {
	for _, b := range is {
		if b {
			n++
		}
	}
	return n
}

type pairRequest struct {
	Device string `json:"device,omitempty"`
	IP     string `json:"ip,omitempty"`
}

type pairReply struct {
	PIN   string `json:"pin"`
	Token string `json:"token"`
}

type pairPollRequest struct {
	Token string `json:"token"`
}

// pairPollReply says who approved the code. Neither: nobody yet.
type pairPollReply struct {
	Person *uuid.UUID `json:"person,omitempty"`
	Over   bool       `json:"over,omitempty"`
}

// pair hands an outpost a code that somebody of its household can approve here:
// for accounts without a password, which sign in through a provider.
func (s *Share) pair(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req pairRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if s.pairing == nil {
		http.NotFound(w, r)
		return
	}
	pin, token, err := s.pairing.StartOutpostPairing(r.Context(), p.ID, p.DisplayName(), req.Device, req.IP)
	if err != nil {
		s.fail(w, r, p, "make a pairing code", err)
		return
	}
	reply(w, r, pairReply{PIN: pin, Token: token})
}

func (s *Share) pairPoll(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req pairPollRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.Token == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if s.pairing == nil {
		http.NotFound(w, r)
		return
	}
	user, err := s.pairing.PollOutpostPairing(r.Context(), p.ID, req.Token)
	switch {
	case errors.Is(err, ErrPairingOver):
		reply(w, r, pairPollReply{Over: true})
		return
	case err != nil:
		s.fail(w, r, p, "ask about a pairing code", err)
		return
	case user == uuid.Nil:
		reply(w, r, pairPollReply{})
		return
	}
	ok, err := s.inHousehold(r.Context(), p.ID, user)
	if err != nil {
		s.fail(w, r, p, "read a household", err)
		return
	}
	if !ok {
		reply(w, r, pairPollReply{Over: true})
		return
	}
	reply(w, r, pairPollReply{Person: &user})
}
