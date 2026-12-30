//go:build integration

package link

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/testdb"
)

var _ Store = (*PGStore)(nil)

func TestPGStore_Integration(t *testing.T) {
	pool := testdb.New(t)
	ctx := t.Context()
	s := NewPGStore(pool)
	now := time.Now()
	invite := func(t *testing.T, exp time.Time) (uuid.UUID, Secret) {
		t.Helper()
		sec, _ := NewSecret()
		i, err := s.CreateInvite(ctx, sec, uuid.Nil, exp)
		if err != nil {
			t.Fatal(err)
		}
		return i.ID, sec
	}
	peer := func(b byte) Peer {
		return Peer{Name: "peer", Fingerprint: Fingerprint{b}, Learned: []string{"203.0.113.7:7369"}}
	}

	t.Run("an invite is used once, and approved", func(t *testing.T) {
		id, sec := invite(t, now.Add(time.Hour))
		if open, err := s.UsableInvites(ctx, now); err != nil || len(open) != 1 || open[0].ID != id || !sec.Matches(open[0].SecretHash) {
			t.Fatalf("open = %v, %v", open, err)
		}
		bad := sec
		bad[0] ^= 1
		if _, err := s.ClaimInvite(ctx, id, bad, peer(1), now); !errors.Is(err, ErrInviteInvalid) {
			t.Errorf("wrong secret: %v", err)
		}
		if _, err := s.ClaimInvite(ctx, uuid.New(), sec, peer(1), now); !errors.Is(err, ErrInviteInvalid) {
			t.Errorf("unknown invite: %v", err)
		}
		p, err := s.ClaimInvite(ctx, id, sec, peer(1), now)
		if err != nil || p.Status != StatusAwaitingApproval || p.LastSeen.IsZero() {
			t.Fatalf("%+v %v", p, err)
		}
		if again, err := s.ClaimInvite(ctx, id, sec, peer(1), now); err != nil || again.ID != p.ID {
			t.Errorf("retry: %+v %v", again, err)
		}
		if _, err := s.ClaimInvite(ctx, id, sec, peer(2), now); !errors.Is(err, ErrInviteInvalid) {
			t.Errorf("second server: %v", err)
		}
		if open, _ := s.UsableInvites(ctx, now); len(open) != 1 {
			t.Error("a lost reply can't be retried")
		}
		later := now.Add(inviteRetry + time.Second)
		if open, _ := s.UsableInvites(ctx, later); len(open) != 0 {
			t.Error("a used invite still counts as open")
		}
		if _, err := s.ClaimInvite(ctx, id, sec, peer(1), later); !errors.Is(err, ErrInviteInvalid) {
			t.Errorf("the same server used it again later: %v", err)
		}
		if err := s.DeleteInvite(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("withdrew a used invite: %v", err)
		}
		if err := s.Approve(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.Approve(ctx, p.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("approve twice: %v", err)
		}
		if err := s.Activate(ctx, p.ID); err != nil {
			t.Errorf("activate an active link: %v", err)
		}
	})

	t.Run("a server that was turned down can't use its invite again", func(t *testing.T) {
		for name, finish := range map[string]func(uuid.UUID) error{
			"removed": func(id uuid.UUID) error { _, err := s.Remove(ctx, id); return err },
			"ended":   func(id uuid.UUID) error { return s.End(ctx, id) },
		} {
			id, sec := invite(t, now.Add(time.Hour))
			p, err := s.ClaimInvite(ctx, id, sec, peer(50), now)
			if err != nil {
				t.Fatal(err)
			}
			if err := finish(p.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ClaimInvite(ctx, id, sec, peer(50), now); !errors.Is(err, ErrInviteInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("two servers race for one invite", func(t *testing.T) {
		id, sec := invite(t, now.Add(time.Hour))
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Go(func() { _, errs[i] = s.ClaimInvite(ctx, id, sec, peer(byte(100+i)), now) })
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			if err == nil {
				won++
			} else if !errors.Is(err, ErrInviteInvalid) {
				t.Errorf("unexpected: %v", err)
			}
		}
		if won != 1 {
			t.Errorf("%d servers got in on one invite", won)
		}
	})

	t.Run("an expired invite", func(t *testing.T) {
		id, sec := invite(t, now.Add(-time.Minute))
		if _, err := s.ClaimInvite(ctx, id, sec, peer(3), now); !errors.Is(err, ErrInviteInvalid) {
			t.Errorf("%v", err)
		}
	})

	t.Run("both sides agreeing makes it active", func(t *testing.T) {
		p := peer(4)
		p.Addresses = []string{"10.0.0.5:7369"}
		saved, err := s.SavePeer(ctx, p)
		if err != nil || saved.Status != StatusAwaitingPeer {
			t.Fatalf("%+v %v", saved, err)
		}
		id, sec := invite(t, now.Add(time.Hour))
		both, err := s.ClaimInvite(ctx, id, sec, peer(4), now)
		if err != nil || both.Status != StatusActive || both.ID != saved.ID || len(both.Addresses) != 1 {
			t.Fatalf("%+v %v", both, err)
		}
		// Ended by them, then linked again: that needs a new approval.
		if err := s.End(ctx, both.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.Activate(ctx, both.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("an ended link came back by itself: %v", err)
		}
		id, sec = invite(t, now.Add(time.Hour))
		if again, err := s.ClaimInvite(ctx, id, sec, peer(4), now); err != nil || again.Status != StatusAwaitingApproval {
			t.Errorf("%+v %v", again, err)
		}
	})

	t.Run("what a connection teaches is kept", func(t *testing.T) {
		p, _ := s.SavePeer(ctx, peer(5))
		if _, err := s.Update(ctx, p.ID, "Kim", []string{"kim.example.net:7369"}); err != nil {
			t.Fatal(err)
		}
		for _, last := range []string{"kim.example.net:7369", ""} {
			if err := s.RecordSeen(ctx, p.ID, Seen{Name: "New name", Version: "v3.3.0", LastAddress: last, At: now}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.Peer(ctx, p.ID)
		if err != nil || got.DisplayName() != "Kim" || got.Name != "New name" || got.LastAddress != "kim.example.net:7369" || got.Learned == nil || len(got.Learned) != 0 {
			t.Errorf("%+v %v", got, err)
		}
		if _, err := s.Remove(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Peer(ctx, p.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("still there: %v", err)
		}
	})

	t.Run("this server's key", func(t *testing.T) {
		enc, err := auth.NewEncryptor([]byte("0123456789abcdef0123456789abcdef"))
		if err != nil {
			t.Fatal(err)
		}
		svc := settings.New(pool, slog.Default()).WithEncryptor(enc)
		create := func() (settings.LinkIdentity, error) {
			id, err := NewIdentity()
			if err != nil {
				return settings.LinkIdentity{}, err
			}
			return settings.LinkIdentity(id.Stored()), nil
		}
		// Nodes starting together agree on one key.
		got := make([]settings.LinkIdentity, 6)
		var wg sync.WaitGroup
		for i := range got {
			wg.Go(func() { got[i], _ = svc.LinkIdentityOrCreate(ctx, create) })
		}
		wg.Wait()
		for i := range got {
			if got[i].Seed == "" || got[i] != got[0] {
				t.Fatalf("node %d has another key", i)
			}
		}
		var raw string
		if err := pool.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = 'link_identity'`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if len(raw) < 6 || raw[:6] != "encv2:" {
			t.Error("the key isn't encrypted at rest")
		}
		// Another SECRET_KEY: say so, and keep the stored key.
		other, _ := auth.NewEncryptor([]byte("ffffffffffffffffffffffffffffffff"))
		if _, err := settings.New(pool, slog.Default()).WithEncryptor(other).LinkIdentityOrCreate(ctx, create); !errors.Is(err, settings.ErrLinkIdentityUnreadable) {
			t.Errorf("err = %v", err)
		}
		if again, err := svc.LinkIdentityOrCreate(ctx, create); err != nil || again != got[0] {
			t.Errorf("the key was replaced: %v", err)
		}
	})
}

func TestPGStore_Outposts_Integration(t *testing.T) {
	pool := testdb.New(t)
	ctx, s, now := t.Context(), NewPGStore(pool), time.Now()
	user := func(name string, parent *uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, parent_user_id) VALUES ($1, $2) RETURNING id`, name, parent).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	anna, ben := user("anna", nil), user("ben", nil)
	kid := user("kid", &anna)
	home := func(id uuid.UUID) string {
		t.Helper()
		all, err := s.Households(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, a := range all[id] {
			out += fmt.Sprintf("%s/%d/%v ", a.Username, a.Profiles, a.Caretaker)
		}
		return strings.TrimSpace(out)
	}
	setup := func(h Household) (Invite, Secret, error) {
		t.Helper()
		sec, err := NewSecret()
		if err != nil {
			t.Fatal(err)
		}
		inv, err := s.CreateOutpostInvite(ctx, sec, uuid.Nil, now.Add(time.Hour), h)
		return inv, sec, err
	}

	if can, err := s.Candidates(ctx); err != nil || len(can) != 2 || can[0].ID != anna || can[0].Profiles != 1 || can[1].ID != ben {
		t.Errorf("who can be chosen: %+v, %v; want the two accounts, not the profile", can, err)
	}
	for name, c := range map[string]struct {
		h    Household
		want error
	}{
		"nobody":                        {Household{}, ErrNoAccounts},
		"a profile":                     {Household{Accounts: []uuid.UUID{kid}}, ErrAccount},
		"somebody who isn't there":      {Household{Accounts: []uuid.UUID{anna, uuid.New()}}, ErrAccount},
		"the same one twice":            {Household{Accounts: []uuid.UUID{anna, anna}}, ErrAccount},
		"looked after by somebody else": {Household{Accounts: []uuid.UUID{anna}, Caretaker: ben}, ErrAccount},
	} {
		if _, _, err := setup(c.h); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if open, err := s.OpenInvites(ctx); err != nil || len(open) != 0 {
		t.Errorf("a refused household left %v, %v", open, err)
	}

	inv, sec, err := setup(Household{Accounts: []uuid.UUID{anna, ben}, Caretaker: anna})
	if err != nil || inv.Kind != KindOutpost {
		t.Fatalf("%+v, %v", inv, err)
	}
	if got := home(inv.ID); got != "anna/1/true ben/0/false" {
		t.Errorf("the code's household: %q", got)
	}
	box := Peer{Name: "Cabin", Fingerprint: Fingerprint{7}, Kind: KindOutpost, Learned: []string{"203.0.113.7:7369"}}
	asServer := box
	asServer.Kind = KindServer
	if _, err := s.ClaimInvite(ctx, inv.ID, sec, asServer, now); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("an ordinary server used a setup code: %v", err)
	}
	p, err := s.ClaimInvite(ctx, inv.ID, sec, box, now)
	if err != nil || p.Status != StatusActive || p.Kind != KindOutpost || len(p.Learned) != 0 {
		t.Fatalf("%+v, %v; want it active, and no address to call it at", p, err)
	}
	if got := home(p.ID); got != "anna/1/true ben/0/false" {
		t.Errorf("the outpost's household: %q", got)
	}

	// It asks again because the answer got lost. What the admin changed stays.
	if err := s.SetHousehold(ctx, p.ID, Household{Accounts: []uuid.UUID{ben}}); err != nil {
		t.Fatal(err)
	}
	if again, err := s.ClaimInvite(ctx, inv.ID, sec, box, now.Add(time.Minute)); err != nil || again.ID != p.ID || home(p.ID) != "ben/0/false" {
		t.Errorf("asked again: %+v, %v, household %q", again, err, home(p.ID))
	}
	if err := s.SetHousehold(ctx, p.ID, Household{Accounts: []uuid.UUID{kid}}); !errors.Is(err, ErrAccount) || home(p.ID) != "ben/0/false" {
		t.Errorf("a profile: %v, household %q; want it as it was", err, home(p.ID))
	}

	// An ordinary link has no household.
	plain, _ := NewSecret()
	i, err := s.CreateInvite(ctx, plain, uuid.Nil, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimInvite(ctx, i.ID, plain, box, now); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("an outpost used an ordinary invite: %v", err)
	}
	kim, err := s.ClaimInvite(ctx, i.ID, plain, Peer{Name: "Kim", Fingerprint: Fingerprint{8}}, now)
	if err != nil || s.Activate(ctx, kim.ID) != nil {
		t.Fatal(err)
	}
	if err := s.SetHousehold(ctx, kim.ID, Household{Accounts: []uuid.UUID{anna}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a household for another admin's server: %v, want ErrNotFound", err)
	}

	// Ending it leaves nobody on it, and a deleted account is off everywhere.
	if err := s.End(ctx, p.ID); err != nil || home(p.ID) != "" {
		t.Errorf("after the end: %v, household %q", err, home(p.ID))
	}
	inv, sec, err = setup(Household{Accounts: []uuid.UUID{ben}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, ben); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimInvite(ctx, inv.ID, sec, box, now); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("a code whose only account is gone: %v, want ErrInviteInvalid", err)
	}
}

func TestPGStore_KindsAndRemovedOutposts_Integration(t *testing.T) {
	pool := testdb.New(t)
	ctx, s, now := t.Context(), NewPGStore(pool), time.Now()
	var anna uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO users (username) VALUES ('anna') RETURNING id`).Scan(&anna); err != nil {
		t.Fatal(err)
	}
	box := Peer{Name: "Cabin", Fingerprint: Fingerprint{7}, Kind: KindOutpost}
	setUp := func() Peer {
		t.Helper()
		sec, _ := NewSecret()
		inv, err := s.CreateOutpostInvite(ctx, sec, uuid.Nil, now.Add(time.Hour), Household{Accounts: []uuid.UUID{anna}})
		if err != nil {
			t.Fatal(err)
		}
		p, err := s.ClaimInvite(ctx, inv.ID, sec, box, now)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	removed := func(want int) {
		t.Helper()
		got, err := s.Removed(ctx)
		if err != nil || len(got) != want || want == 1 && got[0] != box.Fingerprint {
			t.Errorf("removed: %v, %v; want %d", got, err, want)
		}
	}
	asServer := box
	asServer.Kind = KindServer
	invite := func() (Peer, error) {
		t.Helper()
		sec, _ := NewSecret()
		inv, err := s.CreateInvite(ctx, sec, uuid.Nil, now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return s.ClaimInvite(ctx, inv.ID, sec, asServer, now)
	}

	p := setUp()
	if _, err := invite(); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("an outpost used an ordinary invite: %v", err)
	}
	if _, err := s.SavePeer(ctx, asServer); !errors.Is(err, ErrOtherKind) {
		t.Errorf("an ordinary code of an outpost: %v", err)
	}
	if got, err := s.Peer(ctx, p.ID); err != nil || got.Kind != KindOutpost || got.Status != StatusActive {
		t.Errorf("after that: %+v, %v", got, err)
	}
	removed(0)
	if _, err := s.Remove(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	removed(1)
	p = setUp()
	removed(0)

	// It ended the link itself, and is an ordinary server from now on.
	if err := s.End(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := invite(); err != nil || got.Kind != KindServer || got.Status != StatusAwaitingApproval {
		t.Errorf("an ordinary invite after the end: %+v, %v", got, err)
	}
	if _, err := s.Remove(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	removed(0) // other servers aren't kept in mind

	// Two setup codes at the same moment.
	if _, err := s.SavePeer(ctx, Peer{Name: "Main", Fingerprint: Fingerprint{8}, Kind: KindMain}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SavePeer(ctx, Peer{Name: "Another", Fingerprint: Fingerprint{9}, Kind: KindMain}); !errors.Is(err, ErrHasMain) {
		t.Errorf("a second main server: %v", err)
	}
}
