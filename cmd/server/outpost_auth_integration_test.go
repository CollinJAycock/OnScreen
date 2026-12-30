//go:build integration

package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
	"github.com/onscreen/onscreen/internal/testdb"
)

// cable is the link from an outpost to its main server.
type cable struct {
	main   outpostAccounts
	box    link.Peer
	cut    bool
	later  bool
	slow   bool // it dropped, and nobody noticed yet
	asked  int
	waited time.Duration
}

func (c *cable) ask(ctx context.Context, f func() (linkshare.SignIn, error)) (linkshare.SignIn, error) {
	c.asked++
	switch {
	case c.slow:
		start := time.Now()
		<-ctx.Done()
		c.waited = time.Since(start)
		return linkshare.SignInNo, linkshare.ErrOffline
	case c.cut:
		return linkshare.SignInNo, linkshare.ErrOffline
	case c.later:
		return linkshare.SignInLater, nil
	}
	return f()
}

func (c *cable) CheckPassword(ctx context.Context, id uuid.UUID, pw string) (_ linkshare.SignIn, challenge string, _ error) {
	res, err := c.ask(ctx, func() (res linkshare.SignIn, err error) {
		res, challenge, err = c.main.CheckPassword(ctx, c.box, id, pw)
		return res, err
	})
	return res, challenge, err
}

func (c *cable) CheckCode(ctx context.Context, id uuid.UUID, challenge, code string) (linkshare.SignIn, error) {
	return c.ask(ctx, func() (linkshare.SignIn, error) { return c.main.CheckCode(ctx, c.box, id, challenge, code) })
}

func (c *cable) CheckPIN(ctx context.Context, id uuid.UUID, pin string) (linkshare.SignIn, error) {
	return c.ask(ctx, func() (linkshare.SignIn, error) { return c.main.CheckPIN(ctx, c.box, id, pin) })
}

func TestOutpost_SignIn_Integration(t *testing.T) {
	ctx, home, box := t.Context(), testdb.New(t), testdb.New(t)
	tm, err := auth.NewTokenMaker([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	hash := func(s string) string {
		b, err := bcrypt.GenerateFromPassword([]byte(s), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var anna, kid uuid.UUID
	if err := home.QueryRow(ctx, `INSERT INTO users (username, password_hash) VALUES ('anna', $1) RETURNING id`, hash("first-password")).Scan(&anna); err != nil {
		t.Fatal(err)
	}
	if err := home.QueryRow(ctx, `INSERT INTO users (username, parent_user_id, pin) VALUES ('kid', $1, $2) RETURNING id`, anna, hash("1234")).Scan(&kid); err != nil {
		t.Fatal(err)
	}
	if _, err := box.Exec(ctx, `INSERT INTO users (id, username) VALUES ($1, 'anna')`, anna); err != nil {
		t.Fatal(err)
	}
	if _, err := box.Exec(ctx, `INSERT INTO outpost_people (user_id, password_tag) VALUES ($1, 'one')`, anna); err != nil {
		t.Fatal(err)
	}
	if _, err := box.Exec(ctx, `INSERT INTO users (id, username, parent_user_id, pin) VALUES ($1, 'kid', $2, $3)`, kid, anna, hash("nothing matches this")); err != nil {
		t.Fatal(err)
	}
	enc, err := auth.NewEncryptor([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	atHome := &authService{db: gen.New(home), tokens: tm, enc: enc, logger: slog.Default(), now: func() time.Time { return clock }}
	line := &cable{main: outpostAccounts{auth: atHome}, box: link.Peer{ID: uuid.New(), Name: "Cabin"}}
	svc := &authService{db: gen.New(box), tokens: tm, logger: slog.Default(), main: line, kept: gen.New(box)}
	users := newUserService(gen.New(box))
	users.main, users.kept = line, gen.New(box)
	if _, err := box.Exec(ctx, `INSERT INTO outpost_people (user_id) VALUES ($1)`, kid); err != nil {
		t.Fatal(err)
	}
	in := func(password string) error { _, err := svc.LoginLocal(ctx, "anna", password); return err }
	pin := func(p string) error { _, err := users.VerifyPIN(ctx, anna, kid, p); return err }

	// Never signed in here: there is nothing to go by without the main server.
	line.cut = true
	if err := in("first-password"); !errors.Is(err, v1.ErrOutpostOffline) {
		t.Errorf("first sign-in while offline: %v, want ErrOutpostOffline", err)
	}
	if err := pin("1234"); !errors.Is(err, v1.ErrInvalidCredentials) {
		t.Errorf("first use of a PIN while offline: %v, want it refused", err)
	}
	line.cut = false
	if err := in("wrong"); !errors.Is(err, errInvalidCredentials) {
		t.Errorf("wrong password: %v", err)
	}
	if err := in("first-password"); err != nil {
		t.Fatalf("right password: %v", err)
	}
	if err := pin("9999"); !errors.Is(err, v1.ErrInvalidCredentials) {
		t.Errorf("wrong PIN: %v", err)
	}
	if err := pin("1234"); err != nil {
		t.Fatalf("right PIN: %v", err)
	}
	if n := line.asked; n != 6 {
		t.Errorf("the main server was asked %d times, want each time", n)
	}

	line.cut = true
	if err := in("first-password"); err != nil {
		t.Errorf("offline, after it was right once: %v", err)
	}
	if err := in("wrong"); !errors.Is(err, errInvalidCredentials) {
		t.Errorf("offline, wrong: %v", err)
	}
	if err := pin("1234"); err != nil {
		t.Errorf("offline, the PIN: %v", err)
	}
	if err := pin("4321"); !errors.Is(err, v1.ErrInvalidCredentials) {
		t.Errorf("offline, a wrong PIN: %v", err)
	}
	line.cut, line.slow = false, true
	if err := in("first-password"); err != nil || line.waited > knownWait+time.Second {
		t.Errorf("just dropped: %v after %v, want it let in after %v", err, line.waited, knownWait)
	}
	line.slow = false

	// Somebody else used up the tries on the main server.
	line.later = true
	if err := in("first-password"); err != nil {
		t.Errorf("locked by somebody else: %v, want it let in as before", err)
	}
	if err := in("wrong"); !errors.Is(err, errInvalidCredentials) {
		t.Errorf("locked, and wrong: %v", err)
	}
	line.later = false

	// The password is changed while the main server is saying that the old one is
	// right: it isn't kept.
	keep := gen.KeepOutpostPasswordParams{ID: anna, PasswordHash: "late", Tag: "zero"}
	if err := gen.New(box).KeepOutpostPassword(ctx, keep); err != nil {
		t.Fatal(err)
	}
	if u, err := gen.New(box).GetUser(ctx, anna); err != nil || u.PasswordHash == nil || *u.PasswordHash == "late" {
		t.Errorf("a password from before the change was kept (%v)", err)
	}

	// Changed on the main server: the old one stops working, offline too.
	if _, err := home.Exec(ctx, `UPDATE users SET password_hash = $1 WHERE id = $2`, hash("second-password"), anna); err != nil {
		t.Fatal(err)
	}
	if err := in("first-password"); !errors.Is(err, errInvalidCredentials) {
		t.Errorf("the old password: %v", err)
	}
	line.cut = true
	if err := in("first-password"); !errors.Is(err, v1.ErrOutpostOffline) {
		t.Errorf("the old password, offline: %v, want nothing kept to check it against", err)
	}
	line.cut = false

	// With a second factor: the password here, the code here, both checked there.
	if err := in("second-password"); err != nil { // so that something is kept
		t.Fatal(err)
	}
	_, secret, err := atHome.SetupTOTP(ctx, anna, "anna")
	if err != nil {
		t.Fatal(err)
	}
	next := func() string {
		clock = clock.Add(30 * time.Second)
		c, err := totp.GenerateCode(secret, clock)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	recovery, err := atHome.ActivateTOTP(ctx, anna, next())
	if err != nil {
		t.Fatal(err)
	}
	challenge := func() string {
		p, err := svc.LoginLocal(ctx, "anna", "second-password")
		if err != nil || !p.TOTPRequired || p.AccessToken != "" || p.LoginChallengeToken == "" {
			t.Fatalf("with a second factor: %+v, %v; want a challenge only", p, err)
		}
		return p.LoginChallengeToken
	}
	first := challenge()
	if _, err := svc.VerifyTOTPLogin(ctx, first, "000000"); !errors.Is(err, v1.ErrBadTOTPCode) {
		t.Errorf("a wrong code: %v", err)
	}
	line.cut = true
	if _, err := svc.VerifyTOTPLogin(ctx, first, next()); !errors.Is(err, v1.ErrOutpostOffline) {
		t.Errorf("a code while offline: %v", err)
	}
	if err := in("second-password"); !errors.Is(err, v1.ErrOutpostOffline) {
		t.Errorf("offline with a second factor: %v; the password alone must not be enough", err)
	}
	line.cut = false
	p, err := svc.VerifyTOTPLogin(ctx, first, next())
	if err != nil || p.UserID != anna || p.AccessToken == "" {
		t.Fatalf("the right code: %+v, %v", p, err)
	}
	if _, err := svc.VerifyTOTPLogin(ctx, first, next()); err == nil {
		t.Error("a challenge works twice")
	}
	if _, err := svc.VerifyTOTPLogin(ctx, challenge(), recovery[0]); err != nil {
		t.Errorf("a recovery code: %v", err)
	}
	// Somebody else's challenge, and challenges from elsewhere.
	_, bare, _ := strings.Cut(challenge(), ".")
	for what, tok := range map[string]string{"of anna for the kid": kid.String() + "." + bare, "without a name": bare, "empty": anna.String() + ".", "an access token": anna.String() + "." + p.AccessToken} {
		if _, err := svc.VerifyTOTPLogin(ctx, tok, next()); err == nil {
			t.Errorf("a challenge %s signs somebody in", what)
		}
	}
	if err := in("wrong"); !errors.Is(err, errInvalidCredentials) {
		t.Errorf("with a second factor, wrong password: %v; want no word about the second factor", err)
	}
	var kept bool
	if err := box.QueryRow(ctx, `SELECT password_hash IS NOT NULL FROM users WHERE id = $1`, anna).Scan(&kept); err != nil || kept {
		t.Errorf("a password that isn't enough by itself is kept for offline (%v)", err)
	}
	// A PIN is for profiles: not for the account, and not for an admin.
	if _, err := home.Exec(ctx, `UPDATE users SET pin = $1, totp_enabled = false, is_admin = true WHERE id = $2`, hash("5555"), anna); err != nil {
		t.Fatal(err)
	}
	if res, err := line.main.CheckPIN(ctx, line.box, anna, "5555"); err != nil || res != linkshare.SignInNo {
		t.Errorf("the PIN of an admin: %v, %v; want no", res, err)
	}
	if res, _, err := line.main.CheckPassword(ctx, line.box, uuid.New(), "x"); err != nil || res != linkshare.SignInNo {
		t.Errorf("somebody who isn't there: %v, %v; want no", res, err)
	}
}
