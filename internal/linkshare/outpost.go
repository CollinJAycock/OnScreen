package linkshare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// The outpost's side: it uses every library that its main server offers, has the
// people of its household as accounts, and shows each of them what the main server
// shows them (docs/outposts-design.md, section 4).

// maxPeople is how many people a household may have, profiles included.
const maxPeople = 500

func viewerLabel(person uuid.UUID) string { return "for:" + person.String() }
func hiddenLabel(person uuid.UUID) string { return "not:" + person.String() }

// labelsFor says of a title who of the household may see it, and who may not.
func labelsFor(people, viewers []uuid.UUID) []string {
	out := make([]string, len(people))
	for i, p := range people {
		if slices.Contains(viewers, p) {
			out[i] = viewerLabel(p)
		} else {
			out[i] = hiddenLabel(p)
		}
	}
	return out
}

// main brings an outpost up to date with its main server. The order matters: what
// somebody may not see any more comes first, and somebody who is new comes last,
// when every title says whether they may see it.
func (s *Syncer) main(ctx context.Context, p link.Peer, offers []Offer) error {
	var home householdReply
	if _, err := s.ask(ctx, p.ID, http.MethodGet, pathHousehold, nil, &home, 1<<20); err != nil {
		return fmt.Errorf("ask who lives here: %w", err)
	}
	people := cleanPeople(home.People)
	ids := make([]uuid.UUID, len(people))
	for i, h := range people {
		ids[i] = h.ID
	}
	if err := s.keepPeople(ctx, people, ids); err != nil {
		return fmt.Errorf("keep the household: %w", err)
	}
	libs, err := s.keepLibraries(ctx, p, offers)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.people[p.ID] = ids
	s.mu.Unlock()
	s.copyLibraries(ctx, p, libs, offers)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// From here on every title says something about everybody, also those that
	// weren't copied again, or couldn't be.
	for _, id := range ids {
		if _, err := s.q.CloseOutpostTitles(ctx, id); err != nil {
			return fmt.Errorf("close titles: %w", err)
		}
	}
	if err := s.addPeople(ctx, people); err != nil {
		return fmt.Errorf("add somebody: %w", err)
	}
	return s.keepAccess(ctx, libs, offers)
}

// cleanPeople drops what can't be: nobody without a name, no one twice, and no
// profile without its account. Accounts come before their profiles.
func cleanPeople(in []person) []person {
	var out []person
	seen, accounts := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	names := map[string]bool{}
	for _, profiles := range []bool{false, true} {
		for _, h := range first(in, maxPeople) {
			h.Name = text(h.Name, 64)
			if (h.Parent != nil) != profiles || h.ID == uuid.Nil || seen[h.ID] || h.Name == "" || names[h.Name] || (profiles && !accounts[*h.Parent]) {
				continue
			}
			seen[h.ID], names[h.Name], accounts[h.ID] = true, true, !profiles
			h.MaxRating, h.Audio, h.Subtitles = text(h.MaxRating, 16), text(h.Audio, 16), text(h.Subtitles, 16)
			h.PasswordTag, h.PINTag = text(h.PasswordTag, 64), text(h.PINTag, 64)
			out = append(out, h)
		}
	}
	return out
}

// keepPeople removes who isn't of the household any more, and updates the others.
func (s *Syncer) keepPeople(ctx context.Context, people []person, ids []uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		gone, err := q.DeleteOutpostPeopleExcept(ctx, ids)
		if err != nil {
			return err
		}
		if len(gone) > 0 {
			s.log.InfoContext(ctx, "outpost: no longer of the household", "people", len(gone))
		}
		have, err := q.ListOutpostPeople(ctx)
		if err != nil {
			return err
		}
		for _, h := range have {
			i := slices.IndexFunc(people, func(p person) bool { return p.ID == h.UserID })
			if i < 0 {
				continue
			}
			if err := s.keepPerson(ctx, q, people[i], &h); err != nil {
				return err
			}
		}
		return nil
	})
}

// addPeople makes accounts for who is new.
func (s *Syncer) addPeople(ctx context.Context, people []person) error {
	have, err := s.q.ListOutpostPeople(ctx)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		for _, h := range people {
			if slices.ContainsFunc(have, func(r gen.ListOutpostPeopleRow) bool { return r.UserID == h.ID }) {
				continue
			}
			if err := s.keepPerson(ctx, q, h, nil); err != nil {
				return err
			}
			s.log.InfoContext(ctx, "outpost: somebody new in the household", "name", h.Name)
		}
		return nil
	})
}

// lockedPIN is a PIN that nothing matches: somebody has one on the main server, but
// it wasn't entered here yet.
func lockedPIN() (*string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(uuid.NewString()), bcrypt.MinCost)
	hash := string(b)
	return &hash, err
}

// keepPerson stores what the main server says about somebody. before is nil when
// they are new.
func (s *Syncer) keepPerson(ctx context.Context, q *gen.Queries, h person, before *gen.ListOutpostPeopleRow) error {
	var pin *string
	if h.PINTag != "" {
		var err error
		if pin, err = lockedPIN(); err != nil {
			return err
		}
	}
	if err := q.UpsertOutpostUser(ctx, gen.UpsertOutpostUserParams{ID: h.ID, Username: h.Name, ParentUserID: pgUUID(h.Parent),
		MaxContentRating: opt(h.MaxRating), PreferredAudioLang: opt(h.Audio), PreferredSubtitleLang: opt(h.Subtitles), Pin: pin}); err != nil {
		return err
	}
	if before != nil && before.PasswordTag != h.PasswordTag {
		if err := q.ForgetPassword(ctx, h.ID); err != nil {
			return err
		}
	}
	if before != nil && before.PinTag != h.PINTag {
		if err := q.SetOutpostPIN(ctx, gen.SetOutpostPINParams{ID: h.ID, Pin: pin}); err != nil {
			return err
		}
	}
	return q.UpsertOutpostPerson(ctx, gen.UpsertOutpostPersonParams{UserID: h.ID, Caretaker: h.Caretaker, PasswordTag: h.PasswordTag, PinTag: h.PINTag})
}

// keepLibraries has a library here for each one that is offered, and no other.
func (s *Syncer) keepLibraries(ctx context.Context, p link.Peer, offers []Offer) ([]gen.ListLinkedLibrariesRow, error) {
	list := func() ([]gen.ListLinkedLibrariesRow, error) {
		all, err := s.q.ListLinkedLibraries(ctx)
		if err != nil {
			return nil, fmt.Errorf("list libraries: %w", err)
		}
		return slices.DeleteFunc(all, func(l gen.ListLinkedLibrariesRow) bool { return l.LinkID != p.ID }), nil
	}
	libs, err := list()
	if err != nil {
		return nil, err
	}
	changed := false
	for _, l := range libs {
		i := slices.IndexFunc(offers, func(o Offer) bool { return o.ID == l.LinkLibraryID })
		switch {
		case i < 0:
			err = s.libraries.Delete(ctx, l.ID)
		case l.Name != offers[i].Name:
			err = s.q.RenameLinkedLibrary(ctx, gen.RenameLinkedLibraryParams{ID: l.ID, Name: offers[i].Name})
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("change a library: %w", err)
		}
		changed = true
	}
	for _, o := range offers {
		if slices.ContainsFunc(libs, func(l gen.ListLinkedLibrariesRow) bool { return l.LinkLibraryID == o.ID }) {
			continue
		}
		if _, err := s.q.AddLinkedLibrary(ctx, gen.AddLinkedLibraryParams{Name: o.Name, Type: o.Type, LinkLibraryID: o.ID, LinkID: p.ID}); err != nil {
			return nil, fmt.Errorf("add a library: %w", err)
		}
		changed = true
	}
	if changed {
		s.librariesChanged()
		if libs, err = list(); err != nil {
			return nil, err
		}
	}
	return libs, s.keepAccess(ctx, libs, offers)
}

// keepAccess lets those of the household who are here open the libraries that they
// can open on the main server.
func (s *Syncer) keepAccess(ctx context.Context, libs []gen.ListLinkedLibrariesRow, offers []Offer) error {
	for _, l := range libs {
		viewers := []uuid.UUID{}
		if i := slices.IndexFunc(offers, func(o Offer) bool { return o.ID == l.LinkLibraryID }); i >= 0 && offers[i].Viewers != nil {
			viewers = first(offers[i].Viewers, maxPeople)
		}
		if err := s.q.SetOutpostAccess(ctx, gen.SetOutpostAccessParams{LibraryID: l.ID, Viewers: viewers}); err != nil {
			return fmt.Errorf("set access: %w", err)
		}
	}
	s.librariesChanged()
	return nil
}

// household is who a title from this link is labelled for; nil unless the link is
// to this outpost's main server.
func (s *Syncer) household(link uuid.UUID) []uuid.UUID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.people[link]
}

// ErrOffline: the main server can't be asked right now.
var ErrOffline = errors.New("linkshare: the main server can't be reached")

// signInTime is how long signing in waits for the main server before it goes by
// what is known here.
const signInTime = 8 * time.Second

// CheckPassword asks the main server whether a password is somebody's. ErrOffline
// when it doesn't answer.
func (s *Syncer) CheckPassword(ctx context.Context, user uuid.UUID, password string) (SignIn, error) {
	return s.checkSignIn(ctx, signInRequest{Person: user, Password: password})
}

// CheckPIN is CheckPassword for the PIN of an account or profile.
func (s *Syncer) CheckPIN(ctx context.Context, user uuid.UUID, pin string) (SignIn, error) {
	return s.checkSignIn(ctx, signInRequest{Person: user, PIN: pin})
}

func (s *Syncer) checkSignIn(ctx context.Context, req signInRequest) (SignIn, error) {
	peers, err := s.links.Peers(ctx)
	if err != nil {
		return SignInNo, err
	}
	i := slices.IndexFunc(peers, func(p link.Peer) bool { return p.Kind == link.KindMain && p.Status == link.StatusActive })
	if i < 0 {
		return SignInNo, ErrOffline
	}
	ctx, cancel := context.WithTimeout(ctx, signInTime)
	defer cancel()
	var out signInReply
	if _, err := s.ask(ctx, peers[i].ID, http.MethodPost, pathSignIn, req, &out, 1<<10); err != nil {
		return SignInNo, fmt.Errorf("%w: %w", ErrOffline, err)
	}
	switch out.Result {
	case SignInOK, SignInCode, SignInLater:
		return out.Result, nil
	}
	return SignInNo, nil
}
