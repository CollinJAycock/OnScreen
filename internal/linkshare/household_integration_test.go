//go:build integration

package linkshare

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/contentrating"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// household makes the other end of the rig's link an outpost, and gives it people
// who may see different things: name -> user id. stranger has an account on the
// main server, but doesn't live there.
func (r *rig) household() map[string]uuid.UUID {
	r.t.Helper()
	r.exec(r.b, `UPDATE links SET kind = 'outpost'`)
	people := map[string]uuid.UUID{}
	user := func(name, set string, args ...any) {
		r.t.Helper()
		id := query[uuid.UUID](r.t, r.b, `INSERT INTO users (username) VALUES ($1) RETURNING id`, name)
		r.exec(r.b, `UPDATE users SET `+set+` WHERE id = $1`, append([]any{id}, args...)...)
		people[name] = id
	}
	user("anna", `max_content_rating = NULL`)
	user("ben", `blocked_labels = '{private}'`)
	user("kid", `parent_user_id = $2, max_content_rating = 'PG'`, people["anna"])
	user("teen", `parent_user_id = $2, inherit_library_access = false, allowed_labels = '{family}'`, people["anna"])
	user("stranger", `max_content_rating = NULL`)
	r.exec(r.b, `INSERT INTO link_accounts (link_id, user_id, caretaker) VALUES ($1, $2, true), ($1, $3, false)`, r.linkB, people["anna"], people["ben"])
	return people
}

// viewers returns who may see each title over the rig's link, by title.
func (r *rig) viewers(people map[string]uuid.UUID) map[string]string {
	r.t.Helper()
	rows, err := gen.New(r.b).ListSharedItems(r.t.Context(), gen.ListSharedItemsParams{Salt: "x", LinkID: r.linkB})
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]string{}
	for _, row := range rows {
		var names []string
		for name, id := range people {
			if slices.Contains(row.Viewers, id) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		if len(names) != len(row.Viewers) {
			r.t.Errorf("viewers %v include somebody else than %v", row.Viewers, names)
		}
		out[query[string](r.t, r.b, `SELECT title FROM media_items WHERE id = $1`, row.ID)] = strings.Join(names, " ")
	}
	return out
}

// An outpost is told, title by title, who of its household may see it. That has to
// be what the main server itself shows each of them: no more, and no less.
func TestHousehold_WhoMaySeeWhat(t *testing.T) {
	r := newRig(t, "movie")
	people := r.household()
	private := r.library(r.b, "movie")
	r.exec(r.b, `UPDATE libraries SET is_private = (id = $1)`, private)
	r.exec(r.b, `INSERT INTO library_access (user_id, library_id) VALUES ($1, $2), ($3, $2)`, people["anna"], private, people["stranger"])
	shows := r.library(r.b, "show")

	r.add(r.b, r.lib, "movie", "Bear", nil, 0, `content_rating = 'PG'`)
	r.add(r.b, r.lib, "movie", "Heat", nil, 0, `content_rating = 'R'`)
	r.add(r.b, r.lib, "movie", "Unrated", nil, 0, "")
	r.add(r.b, r.lib, "movie", "Tape", nil, 0, `content_rating = 'PG', labels = '{private}'`)
	r.add(r.b, r.lib, "movie", "Picnic", nil, 0, `content_rating = 'G', labels = '{family}'`)
	r.add(r.b, private, "movie", "Secret", nil, 0, `content_rating = 'PG'`)
	r.add(r.b, private, "movie", "Secret picnic", nil, 0, `content_rating = 'PG', labels = '{family}'`)
	rough := r.add(r.b, shows, "show", "Rough", nil, 0, `content_rating = 'TV-MA'`)
	season := r.add(r.b, shows, "season", "Rough 1", &rough, 1, "")
	r.add(r.b, shows, "episode", "Rough 1x1", &season, 1, `content_rating = 'TV-Y'`)

	got := r.viewers(people)
	for title, want := range map[string]string{
		"Bear": "anna ben kid", "Heat": "anna ben", "Unrated": "anna ben", "Tape": "anna kid", "Picnic": "anna ben kid teen",
		"Secret": "anna kid", "Secret picnic": "anna kid", // the teen has no access of their own, and doesn't inherit any
		"Rough": "anna ben", "Rough 1": "anna ben", "Rough 1x1": "anna ben", // an episode isn't let out of a show that is held back
	} {
		if got[title] != want {
			t.Errorf("%s: %q, want %q", title, got[title], want)
		}
	}
	if len(got) != 10 {
		t.Errorf("%d titles, want 10", len(got))
	}

	// The same question to the main server's own rules, person by person.
	q := gen.New(r.b)
	for name, id := range people {
		if name == "stranger" {
			continue
		}
		libs, err := q.ListAllowedLibraryIDsForUser(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		ceiling := query[string](t, r.b, `SELECT COALESCE(max_content_rating, '') FROM users WHERE id = $1`, id)
		rows, err := r.b.Query(t.Context(), `SELECT mi.title, mi.library_id, COALESCE(mi.content_rating, ''),
			media_item_id_labels_permitted(mi.id, u.blocked_labels, u.allowed_labels) FROM media_items mi, users u WHERE u.id = $1 AND mi.parent_id IS NULL`, id)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var title, rating string
			var lib uuid.UUID
			var labels bool
			if err := rows.Scan(&title, &lib, &rating, &labels); err != nil {
				t.Fatal(err)
			}
			here := slices.Contains(libs, lib) && labels && contentrating.IsAllowed(rating, ceiling)
			if there := slices.Contains(strings.Fields(got[title]), name); here != there {
				t.Errorf("%s: %s sees it on the main server: %v, on the outpost: %v", title, name, here, there)
			}
		}
	}
}

// Access changes reach the outpost: the list changes, and it is told to look.
func TestHousehold_AccessChanges(t *testing.T) {
	r := newRig(t, "movie")
	people := r.household()
	r.exec(r.b, `UPDATE libraries SET is_private = false`)
	r.add(r.b, r.lib, "movie", "Bear", nil, 0, `content_rating = 'PG'`)
	mark, hash, who := r.look(people)
	for _, c := range []struct{ what, sql, want string }{
		{"a lower rating limit", `UPDATE users SET max_content_rating = 'G' WHERE username = 'kid'`, "anna ben teen"},
		{"a label of theirs", `UPDATE users SET allowed_labels = '{}', blocked_labels = '{x}' WHERE username = 'teen'`, "anna ben teen"},
		{"an account that is taken off", `DELETE FROM link_accounts a USING users u WHERE u.id = a.user_id AND u.username = 'ben'`, "anna teen"},
		{"a library that is made private", `UPDATE libraries SET is_private = true`, ""},
	} {
		if c.what == "a lower rating limit" {
			r.exec(r.b, `UPDATE users SET allowed_labels = '{}' WHERE username = 'teen'`)
			mark, hash, who = r.look(people)
		}
		r.exec(r.b, c.sql)
		m, h, w := r.look(people)
		if m == mark {
			t.Errorf("%s: the outpost isn't told", c.what)
		}
		if w != c.want {
			t.Errorf("%s: %q see it, want %q", c.what, w, c.want)
		}
		if w != who && h == hash {
			t.Errorf("%s: the title's hash is the same, so the outpost would keep the old answer", c.what)
		}
		mark, hash, who = m, h, w
	}
	// Not even a title's existence goes to an outpost where nobody may see it.
	if n := len(r.viewers(people)); n != 0 {
		t.Errorf("%d titles, want none", n)
	}
}

// look returns what the outpost would notice, and who may see the film "Bear".
func (r *rig) look(people map[string]uuid.UUID) (mark string, hash int64, viewers string) {
	t, q := r.t, gen.New(r.b)
	t.Helper()
	marks, err := q.ListSharedContentMarks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range marks {
		mark = m.Mark
	}
	rows, err := q.ListSharedItems(t.Context(), gen.ListSharedItemsParams{Salt: "x", LinkID: r.linkB})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 1 {
		hash = rows[0].Hash
	}
	return mark, hash, r.viewers(people)["Bear"]
}

// Another admin's server gets no list of people, whatever is in link_accounts, and
// an outpost gets nothing by way of link_shares.
func TestHousehold_KindsStayApart(t *testing.T) {
	r := newRig(t, "movie")
	r.add(r.b, r.lib, "movie", "Bear", nil, 0, `content_rating = 'PG'`)
	people := r.household()
	r.exec(r.b, `UPDATE libraries SET is_private = true`) // shared by link_shares, but nobody there may open it
	if got := r.viewers(people); len(got) != 0 {
		t.Errorf("an outpost got %v by way of link_shares", got)
	}
	r.exec(r.b, `UPDATE links SET kind = 'server'`)
	rows, err := gen.New(r.b).ListSharedItems(context.Background(), gen.ListSharedItemsParams{Salt: "x", LinkID: r.linkB, LibraryID: pgtype.UUID{Bytes: r.lib, Valid: true}})
	if err != nil || len(rows) != 1 || len(rows[0].Viewers) != 0 {
		t.Errorf("another admin's server: %+v, %v; want one title and no people", rows, err)
	}
}

// outpost makes the rig's a side an outpost of b, with the household.
func (r *rig) outpost() map[string]uuid.UUID {
	r.t.Helper()
	people := r.household()
	r.exec(r.a, `UPDATE links SET kind = 'main'`)
	r.wire.peer.Kind = link.KindOutpost
	return people
}

// sees lists what somebody is shown on the outpost: its own rules for libraries and
// labels, which every page goes by.
func (r *rig) sees(user uuid.UUID) string {
	r.t.Helper()
	return query[string](r.t, r.a, `SELECT COALESCE(string_agg(mi.title, ', ' ORDER BY mi.title), '')
		FROM users u, media_items mi JOIN libraries l ON l.id = mi.library_id
		WHERE u.id = $1 AND mi.deleted_at IS NULL AND l.deleted_at IS NULL
		  AND (NOT l.is_private OR EXISTS (SELECT 1 FROM library_access la WHERE la.library_id = l.id AND la.user_id = u.id))
		  AND media_item_id_labels_permitted(mi.id, u.blocked_labels, u.allowed_labels)`, user)
}

func (r *rig) people() string {
	r.t.Helper()
	return query[string](r.t, r.a, `SELECT COALESCE(string_agg(username || CASE WHEN is_admin THEN '!' ELSE '' END, ' ' ORDER BY username), '') FROM users`)
}

// Each of the household is shown on the outpost exactly what the main server shows
// them, whatever changes.
func TestOutpost_ShowsWhatTheMainServerShows(t *testing.T) {
	r := newRig(t, "movie")
	people := r.outpost()
	private := r.library(r.b, "movie")
	r.exec(r.b, `UPDATE libraries SET is_private = (id = $1)`, private)
	r.exec(r.b, `INSERT INTO library_access (user_id, library_id) VALUES ($1, $2)`, people["anna"], private)
	shows := r.library(r.b, "show")
	r.add(r.b, r.lib, "movie", "Bear", nil, 0, `content_rating = 'PG'`)
	r.add(r.b, r.lib, "movie", "Heat", nil, 0, `content_rating = 'R'`)
	r.add(r.b, r.lib, "movie", "Tape", nil, 0, `content_rating = 'PG', labels = '{private}'`)
	r.add(r.b, r.lib, "movie", "Picnic", nil, 0, `content_rating = 'G', labels = '{family}'`)
	r.add(r.b, private, "movie", "Secret", nil, 0, `content_rating = 'PG'`)
	show := r.add(r.b, shows, "show", "Show", nil, 0, `content_rating = 'TV-PG'`)
	season := r.add(r.b, shows, "season", "Show 1", &show, 1, "")
	r.add(r.b, shows, "episode", "Show 1x1", &season, 1, "")
	r.add(r.b, shows, "episode", "Show 1x2", &season, 2, `content_rating = 'TV-MA'`)

	compare := func(when string, want map[string]string) {
		t.Helper()
		r.sync.Sync(t.Context())
		if t.Failed() {
			return
		}
		main := r.viewers(people)
		for name, id := range people {
			var there []string
			for title, who := range main {
				if slices.Contains(strings.Fields(who), name) {
					there = append(there, title)
				}
			}
			slices.Sort(there)
			here := r.sees(id)
			if here != strings.Join(there, ", ") {
				t.Errorf("%s: %s sees %q, on the main server %q", when, name, here, strings.Join(there, ", "))
			}
			if w, ok := want[name]; ok && here != w {
				t.Errorf("%s: %s sees %q, want %q", when, name, here, w)
			}
		}
	}
	compare("set up", map[string]string{
		"anna": "Bear, Heat, Picnic, Secret, Show, Show 1, Show 1x1, Show 1x2, Tape", "ben": "Bear, Heat, Picnic, Show, Show 1, Show 1x1, Show 1x2",
		"kid": "Bear, Picnic, Secret, Show, Show 1, Show 1x1, Tape", "teen": "Picnic", "stranger": "",
	})
	if got := r.people(); got != "anna ben kid teen" {
		t.Errorf("accounts on the outpost: %q; want the household, and nobody an admin", got)
	}
	if n := query[int](t, r.a, `SELECT count(*) FROM users WHERE password_hash IS NOT NULL OR email IS NOT NULL`); n != 0 {
		t.Errorf("%d accounts came with a password or an e-mail address", n)
	}

	// Somebody new: the titles they may not see are the same ones as before for the
	// main server, so they aren't sent again.
	r.exec(r.b, `INSERT INTO users (username, parent_user_id, max_content_rating) VALUES ('baby', $1, 'PG')`, people["anna"])
	people["baby"] = query[uuid.UUID](t, r.b, `SELECT id FROM users WHERE username = 'baby'`)
	compare("a profile more", map[string]string{"baby": "Bear, Picnic, Secret, Show, Show 1, Show 1x1, Tape"}) // and not the episode for adults

	r.exec(r.b, `UPDATE users SET max_content_rating = 'G' WHERE username = 'kid'`)
	compare("a lower limit", map[string]string{"kid": "Picnic"})
	r.exec(r.b, `UPDATE users SET max_content_rating = NULL WHERE username = 'kid'`)
	compare("no limit", map[string]string{"kid": "Bear, Heat, Picnic, Secret, Show, Show 1, Show 1x1, Show 1x2, Tape"})
	r.exec(r.b, `DELETE FROM library_access`)
	compare("no access to the private library", map[string]string{"anna": "Bear, Heat, Picnic, Show, Show 1, Show 1x1, Show 1x2, Tape"})
	if n := query[int](t, r.a, `SELECT count(*) FROM libraries WHERE deleted_at IS NULL`); n != 2 {
		t.Errorf("%d libraries on the outpost, want the 2 that somebody can open", n)
	}
	r.exec(r.b, `UPDATE media_items SET labels = '{private}' WHERE title = 'Show 1x1'`)
	compare("an episode that is labelled", map[string]string{"ben": "Bear, Heat, Picnic, Show, Show 1, Show 1x2"})

	r.exec(r.b, `DELETE FROM link_accounts WHERE user_id = $1`, people["ben"])
	delete(people, "ben")
	compare("ben moves out", nil)
	if got := r.people(); got != "anna baby kid teen" {
		t.Errorf("accounts after ben moved out: %q", got)
	}

	// The main server ends it: nobody and nothing stays.
	r.exec(r.a, `UPDATE links SET status = 'ended'`)
	r.sync.Sync(t.Context())
	if got := r.people(); got != "" || r.titles() != "" {
		t.Errorf("after the end: accounts %q, titles %q", got, r.titles())
	}
}

// Somebody who joined while the copy didn't get through isn't let in to titles that
// say nothing about them.
func TestOutpost_NewPersonWhenTheCopyFails(t *testing.T) {
	r := newRig(t, "movie")
	people := r.outpost()
	r.exec(r.b, `UPDATE libraries SET is_private = false`)
	r.add(r.b, r.lib, "movie", "Bear", nil, 0, `content_rating = 'PG'`)
	r.add(r.b, r.lib, "movie", "Heat", nil, 0, `content_rating = 'R'`)
	r.sync.Sync(t.Context())
	r.exec(r.b, `INSERT INTO users (username, parent_user_id, max_content_rating) VALUES ('baby', $1, 'PG')`, people["anna"])
	r.wire.edit = func(path string, body []byte) []byte {
		if path == pathItems {
			return []byte(`{"items":[]}`)
		}
		return body
	}
	r.sync.Sync(t.Context())
	baby := query[uuid.UUID](t, r.a, `SELECT id FROM users WHERE username = 'baby'`)
	if got := r.sees(baby); got != "" {
		t.Errorf("sees %q before the titles were copied again, want nothing", got)
	}
	r.wire.edit = nil
	r.sync.setTag(query[uuid.UUID](t, r.a, `SELECT id FROM libraries WHERE link_id IS NOT NULL AND deleted_at IS NULL`), "")
	r.sync.Sync(t.Context())
	if got := r.sees(baby); got != "Bear" {
		t.Errorf("sees %q after that, want Bear", got)
	}
}

// deskClerk is the main server's side of signing in. It writes down who was asked
// about.
type deskClerk struct {
	asked    []uuid.UUID
	approved uuid.UUID
	outpost  uuid.UUID
}

func (d *deskClerk) CheckPassword(_ context.Context, _ link.Peer, u uuid.UUID, pw string) (SignIn, string, error) {
	d.asked = append(d.asked, u)
	switch pw {
	case "right":
		return SignInOK, "", nil
	case "right with code":
		return SignInCode, "challenge", nil
	case "code but no challenge":
		return SignInCode, "", nil
	case "broken":
		return SignInOK, "", errors.New("database")
	}
	return SignInNo, "", nil
}

func (d *deskClerk) CheckCode(_ context.Context, _ link.Peer, u uuid.UUID, challenge, code string) (SignIn, error) {
	d.asked = append(d.asked, u)
	if challenge == "challenge" && code == "123456" {
		return SignInOK, nil
	}
	return SignInNo, nil
}

func (d *deskClerk) CheckPIN(_ context.Context, _ link.Peer, u uuid.UUID, pin string) (SignIn, error) {
	d.asked = append(d.asked, u)
	if pin == "1234" {
		return SignInOK, nil
	}
	return SignInLater, nil
}

func (d *deskClerk) StartOutpostPairing(_ context.Context, outpost uuid.UUID, name, device, ip string) (string, string, error) {
	d.outpost = outpost
	return "481920", name + "|" + device + "|" + ip, nil
}

func (d *deskClerk) PollOutpostPairing(_ context.Context, outpost uuid.UUID, token string) (uuid.UUID, error) {
	if outpost != d.outpost || token == "over" {
		return uuid.Nil, ErrPairingOver
	}
	return d.approved, nil
}

func TestOutpost_SigningInOverTheLink(t *testing.T) {
	r := newRig(t, "movie")
	people := r.outpost()
	clerk := &deskClerk{}
	r.wire.share.WithAccounts(clerk, clerk)
	ctx := t.Context()
	password := func(who, pw string) string {
		res, challenge, err := r.sync.CheckPassword(ctx, people[who], pw)
		return strings.TrimSpace(string(res) + " " + challenge + map[bool]string{true: "offline"}[errors.Is(err, ErrOffline)])
	}
	for _, c := range [][3]string{
		{"anna", "right", "ok"}, {"anna", "wrong", "no"}, {"anna", "right with code", "code challenge"}, {"anna", "code but no challenge", "no"},
		{"anna", "broken", "no offline"}, {"stranger", "right", "no"},
	} {
		if got := password(c[0], c[1]); got != c[2] {
			t.Errorf("%s with %q: %q, want %q", c[0], c[1], got, c[2])
		}
	}
	if res, err := r.sync.CheckCode(ctx, people["anna"], "challenge", "123456"); res != SignInOK || err != nil {
		t.Errorf("the code: %v, %v", res, err)
	}
	if res, _ := r.sync.CheckCode(ctx, people["stranger"], "challenge", "123456"); res != SignInNo {
		t.Errorf("a stranger's code: %v", res)
	}
	if res, _ := r.sync.CheckPIN(ctx, people["kid"], "1234"); res != SignInOK {
		t.Errorf("the PIN of a profile: %v", res)
	}
	if res, _ := r.sync.CheckPIN(ctx, people["kid"], "9999"); res != SignInLater {
		t.Errorf("too many PINs: %v", res)
	}
	if slices.Contains(clerk.asked, people["stranger"]) {
		t.Error("the accounts were asked about somebody who isn't of the household")
	}

	pin, token, err := r.sync.StartPairing(ctx, "Fire TV", "192.168.1.5")
	if err != nil || pin != "481920" || token != "Sam's server|Fire TV|192.168.1.5" || clerk.outpost != r.linkB {
		t.Fatalf("a code: %q %q %v", pin, token, err)
	}
	if who, err := r.sync.PollPairing(ctx, token); who != uuid.Nil || err != nil {
		t.Errorf("nobody approved it yet: %v, %v", who, err)
	}
	clerk.approved = people["stranger"]
	if who, err := r.sync.PollPairing(ctx, token); who != uuid.Nil || !errors.Is(err, ErrPairingOver) {
		t.Errorf("a stranger approved it: %v, %v", who, err)
	}
	clerk.approved = people["ben"]
	if who, err := r.sync.PollPairing(ctx, token); who != people["ben"] || err != nil {
		t.Errorf("ben approved it: %v, %v", who, err)
	}
	if _, err := r.sync.PollPairing(ctx, "over"); !errors.Is(err, ErrPairingOver) {
		t.Errorf("an old code: %v", err)
	}

	// Another admin's server can ask none of it, whatever it calls itself.
	r.wire.peer.Kind = link.KindServer
	n := len(clerk.asked)
	if got := password("anna", "right"); got != "no offline" {
		t.Errorf("a linked server asks about a password: %q", got)
	}
	if _, _, err := r.sync.StartPairing(ctx, "", ""); err == nil {
		t.Error("a linked server gets a code")
	}
	if len(clerk.asked) != n {
		t.Error("the accounts were asked")
	}
}

// What an outpost keeps for signing in offline is dropped when the password changes,
// and when two-factor sign-in is turned on: the password isn't enough then.
func TestOutpost_ForgetsPasswords(t *testing.T) {
	r := newRig(t, "movie")
	people := r.outpost()
	anna := people["anna"]
	r.exec(r.b, `UPDATE users SET password_hash = 'one' WHERE id = $1`, anna)
	r.sync.Sync(t.Context())
	signIn := func() {
		r.exec(r.a, `UPDATE users SET password_hash = 'kept here' WHERE id = $1`, anna)
		r.exec(r.a, `INSERT INTO sessions (user_id, token_hash, expires_at) VALUES ($1, gen_random_uuid()::text, now() + interval '1 day')`, anna)
		r.exec(r.a, `INSERT INTO api_keys (user_id, name, key_hash, key_prefix) VALUES ($1, 'script', gen_random_uuid()::text, 'x')`, anna)
	}
	state := func() string {
		return query[string](t, r.a, `SELECT (password_hash IS NOT NULL)::text || ' ' ||
			((SELECT count(*) FROM sessions WHERE user_id = u.id) + (SELECT count(*) FROM api_keys WHERE user_id = u.id)) FROM users u WHERE id = $1`, anna)
	}
	for _, c := range []struct{ what, sql, want string }{
		{"nothing changes", `UPDATE users SET updated_at = now() WHERE id = $1`, "true 2"},
		{"another password", `UPDATE users SET password_hash = 'two' WHERE id = $1`, "false 0"},
		{"two-factor on", `UPDATE users SET totp_enabled = true WHERE id = $1`, "false 0"},
		{"two-factor off", `UPDATE users SET totp_enabled = false WHERE id = $1`, "false 0"},
		{"no password any more", `UPDATE users SET password_hash = NULL WHERE id = $1`, "false 0"},
		{"signed out everywhere", "", "false 0"},
		{"and once more", "", "false 0"},
	} {
		r.exec(r.a, `DELETE FROM sessions`)
		r.exec(r.a, `DELETE FROM api_keys`)
		signIn()
		mark, _, _ := r.look(people)
		if c.sql == "" {
			if err := gen.New(r.b).DeleteSessionsForUser(t.Context(), anna); err != nil {
				t.Fatal(err)
			}
		} else {
			r.exec(r.b, c.sql, anna)
		}
		if m, _, _ := r.look(people); (m != mark) != (c.want == "false 0") {
			t.Errorf("%s: the outpost is told: %v", c.what, m != mark)
		}
		r.sync.Sync(t.Context())
		if got := state(); got != c.want {
			t.Errorf("%s: password kept and sign-ins: %s, want %s", c.what, got, c.want)
		}
	}
}

// Two profiles swap names. That must not keep out what else has changed: somebody
// who left, and what somebody may not see any more.
func TestOutpost_NamesAreSwapped(t *testing.T) {
	r := newRig(t, "movie")
	people := r.outpost()
	r.exec(r.b, `UPDATE libraries SET is_private = false`)
	r.add(r.b, r.lib, "movie", "Bear", nil, 0, `content_rating = 'PG'`)
	r.add(r.b, r.lib, "movie", "Tape", nil, 0, `content_rating = 'PG', labels = '{private}'`)
	r.sync.Sync(t.Context())
	epoch := func(who string) int {
		return query[int](t, r.a, `SELECT session_epoch FROM users WHERE id = $1`, people[who])
	}
	if got := r.sees(people["anna"]); got != "Bear, Tape" {
		t.Fatalf("anna sees %q", got)
	}
	before := epoch("kid")

	r.exec(r.b, `UPDATE users SET username = 'x' WHERE username = 'kid'`)
	r.exec(r.b, `UPDATE users SET username = 'kid' WHERE username = 'teen'`)
	r.exec(r.b, `UPDATE users SET username = 'teen', max_content_rating = 'G' WHERE username = 'x'`)
	r.exec(r.b, `UPDATE users SET blocked_labels = '{private}' WHERE username = 'anna'`)
	r.exec(r.b, `DELETE FROM link_accounts WHERE user_id = $1`, people["ben"])
	r.sync.Sync(t.Context())
	if got := r.people(); got != "anna kid teen" {
		t.Errorf("accounts: %q, want ben gone", got)
	}
	for who, want := range map[string]string{"kid": "teen", "teen": "kid"} {
		if got := query[string](t, r.a, `SELECT username FROM users WHERE id = $1`, people[who]); got != want {
			t.Errorf("%s is called %q now, want %q", who, got, want)
		}
	}
	if got := r.sees(people["anna"]); got != "Bear" {
		t.Errorf("anna sees %q, want what is private gone", got)
	}
	if got := epoch("kid"); got != before+1 {
		t.Errorf("the epoch went from %d to %d with a lower limit; tokens carry the old one", before, got)
	}
	if n := query[int](t, r.a, `SELECT count(*) FROM media_items WHERE array_to_string(labels, ' ') LIKE '%' || $1::text || '%'`, people["ben"]); n != 0 {
		t.Errorf("%d titles still say something about ben", n)
	}

	// A name that can't be taken doesn't keep the rest out either.
	r.exec(r.a, `INSERT INTO users (username) VALUES ('taken')`)
	r.exec(r.b, `UPDATE users SET username = 'taken' WHERE id = $1`, people["teen"])
	r.exec(r.b, `UPDATE media_items SET labels = '{private}' WHERE title = 'Bear'`)
	r.sync.Sync(t.Context())
	if got := r.sees(people["anna"]); got != "" {
		t.Errorf("anna sees %q, want nothing", got)
	}
}

// As many people and libraries as there may be.
func TestOutpost_ALargeHousehold(t *testing.T) {
	r := newRig(t, "movie")
	r.outpost()
	r.exec(r.b, `INSERT INTO users (username, parent_user_id) SELECT 'p' || n, (SELECT id FROM users WHERE username = 'anna') FROM generate_series(1, 400) n`)
	r.exec(r.b, `INSERT INTO libraries (name, type, scan_paths, is_private) SELECT 'L' || n, 'movie', '{}', false FROM generate_series(1, 60) n`)
	r.exec(r.b, `UPDATE libraries SET is_private = false`)
	r.sync.Sync(t.Context())
	if n := query[int](t, r.a, `SELECT count(*) FROM users`); n != 404 {
		t.Errorf("%d people on the outpost, want 404", n)
	}
	if n := query[int](t, r.a, `SELECT count(*) FROM library_access`); n != 404*61 {
		t.Errorf("%d can open something, want %d", n, 404*61)
	}
}

// A restriction that is lifted and set again while titles are copied: what is stored
// as unchanged must be what is true then.
func TestOutpost_ARestrictionComesAndGoes(t *testing.T) {
	r := newRig(t, "movie")
	people := r.outpost()
	r.exec(r.b, `UPDATE libraries SET is_private = false`)
	r.add(r.b, r.lib, "movie", "Tape", nil, 0, `content_rating = 'PG'`)
	r.exec(r.b, `UPDATE users SET blocked_labels = '{private}' WHERE username = 'ben'`)
	tape := func(labels string) {
		r.exec(r.b, `UPDATE media_items SET labels = $1::text[] WHERE title = 'Tape'`, labels)
	}
	tape("{private}")
	r.wire.edit = func(path string, body []byte) []byte {
		if strings.HasSuffix(path, "/list") {
			tape("{}") // lifted between the list and the details
		}
		return body
	}
	r.sync.Sync(t.Context())
	r.wire.edit = nil
	tape("{private}")
	r.sync.Sync(t.Context())
	if got := r.sees(people["ben"]); got != "" {
		t.Errorf("ben sees %q, which is private", got)
	}
	if got := r.sees(people["anna"]); got != "Tape" {
		t.Errorf("anna sees %q", got)
	}
}

// What nobody of the household may see any more doesn't stay on the box.
func TestOutpost_NothingIsLeft(t *testing.T) {
	r := newRig(t, "movie")
	r.outpost()
	r.exec(r.b, `UPDATE libraries SET is_private = false`)
	r.add(r.b, r.lib, "movie", "Bear", nil, 0, `content_rating = 'PG'`)
	r.add(r.b, r.lib, "movie", "Tape", nil, 0, `content_rating = 'PG'`)
	r.sync.Sync(t.Context())
	r.exec(r.b, `UPDATE media_items SET deleted_at = now() WHERE title = 'Tape'`)
	r.sync.Sync(t.Context())
	if n := query[int](t, r.a, `SELECT count(*) FROM media_items`); n != 1 {
		t.Errorf("%d titles in the database, deleted ones included; want 1", n)
	}
}
