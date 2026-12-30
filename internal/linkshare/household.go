package linkshare

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// What an outpost asks its main server about people, besides who may see what
// (docs/outposts-design.md, section 4).
const (
	pathHousehold = "/link/v1/household"
	pathSignIn    = "/link/v1/sign-in"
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
	CheckPassword(ctx context.Context, user uuid.UUID, password string) (SignIn, error)
	CheckPIN(ctx context.Context, user uuid.UUID, pin string) (SignIn, error)
}

// WithAccounts lets outposts ask about passwords.
func (s *Share) WithAccounts(a Accounts) *Share {
	s.accounts = a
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
	// empty without one. They can't be used to find either.
	PasswordTag string `json:"password_tag,omitempty"`
	PINTag      string `json:"pin_tag,omitempty"`
}

type householdReply struct {
	People []person `json:"people"`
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
			PasswordTag: s.secretTag(u.ID, "password", u.PasswordHash), PINTag: s.secretTag(u.ID, "pin", u.Pin)}
	}
	reply(w, r, out)
}

type signInRequest struct {
	Person   uuid.UUID `json:"person"`
	Password string    `json:"password,omitempty"`
	PIN      string    `json:"pin,omitempty"`
}

type signInReply struct {
	Result SignIn `json:"result"`
}

// signIn checks a password or PIN, for people of this outpost's household only.
func (s *Share) signIn(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req signInRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || (req.Password == "") == (req.PIN == "") {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if s.accounts == nil {
		http.NotFound(w, r)
		return
	}
	rows, err := s.q.ListHousehold(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, p, "read a household", err)
		return
	}
	if !slices.ContainsFunc(rows, func(u gen.ListHouseholdRow) bool { return u.ID == req.Person }) {
		reply(w, r, signInReply{SignInNo})
		return
	}
	check, secret := s.accounts.CheckPassword, req.Password
	if req.PIN != "" {
		check, secret = s.accounts.CheckPIN, req.PIN
	}
	res, err := check(r.Context(), req.Person, secret)
	if err != nil {
		s.fail(w, r, p, "check a sign-in", err)
		return
	}
	reply(w, r, signInReply{res})
}
