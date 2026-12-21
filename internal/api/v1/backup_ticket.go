package v1

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/onscreen/onscreen/internal/valkey"
)

// A backup download is a full pg_dump: every password hash, email and
// encrypted secret. It takes a step-up (the admin's password, and code with
// 2FA) like restore does, but a step-up POST can't be the download itself
// without giving up the plain GET the browser downloads through. So the
// step-up mints a ticket instead: one-time, short-lived, bound to the admin
// who earned it, and the GET spends it.
//
// The ticket and the GET can reach different API instances, so tickets live
// in Valkey when it is wired (GETDEL spends one atomically, so two instances
// can't both honour it). Each instance also keeps the tickets it minted in
// memory: that copy answers while Valkey is unreachable.

const (
	// backupTicketTTL is how long a ticket waits for its download. The UI
	// starts the download as soon as the ticket comes back; a script has a
	// minute to follow up.
	backupTicketTTL = time.Minute
	// backupTicketKeyPrefix namespaces the tickets in Valkey; the key holds
	// the SHA-256 of the ticket, never the ticket itself.
	backupTicketKeyPrefix = "backup_ticket:"
)

// errBackupTicketInvalid: no live ticket matches (unknown, spent, expired or
// minted for another admin).
var errBackupTicketInvalid = errors.New("backup ticket invalid or expired")

type backupTicket struct {
	user    uuid.UUID
	expires time.Time
	shared  bool // Valkey has it too: a miss there means it was spent elsewhere
}

type backupTickets struct {
	v      *valkey.Client // nil = this process only
	logger *slog.Logger
	now    func() time.Time

	mu sync.Mutex
	m  map[string]backupTicket // by ticket hash
}

func newBackupTickets(v *valkey.Client, logger *slog.Logger) *backupTickets {
	return &backupTickets{v: v, logger: logger, now: time.Now, m: map[string]backupTicket{}}
}

func backupTicketHash(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:])
}

// mint issues a ticket for user.
func (t *backupTickets) mint(ctx context.Context, user uuid.UUID) (string, time.Time, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", time.Time{}, err
	}
	ticket := base64.RawURLEncoding.EncodeToString(b[:])
	h := backupTicketHash(ticket)
	shared := false
	if t.v != nil {
		if err := t.v.Set(ctx, backupTicketKeyPrefix+h, user.String(), backupTicketTTL); err != nil {
			t.logger.WarnContext(ctx, "backup ticket: store in valkey; keeping it on this instance only", "err", err)
		} else {
			shared = true
		}
	}
	expires := t.now().Add(backupTicketTTL)
	t.mu.Lock()
	t.sweepLocked()
	t.m[h] = backupTicket{user: user, expires: expires, shared: shared}
	t.mu.Unlock()
	return ticket, expires, nil
}

// take spends ticket for user. A ticket another admin earned is refused (and
// stays spent: it was presented by the wrong account).
func (t *backupTickets) take(ctx context.Context, user uuid.UUID, ticket string) error {
	if ticket == "" {
		return errBackupTicketInvalid
	}
	h := backupTicketHash(ticket)
	if t.v != nil {
		raw, err := t.v.GetDel(ctx, backupTicketKeyPrefix+h)
		switch {
		case err == nil:
			t.takeLocal(h, false)
			if raw != user.String() {
				return errBackupTicketInvalid
			}
			return nil
		case errors.Is(err, redis.Nil):
			// Not in Valkey: spent elsewhere or expired, unless it was minted
			// here while Valkey was unreachable.
			return t.check(t.takeLocal(h, true), user)
		default:
			t.logger.WarnContext(ctx, "backup ticket: valkey lookup; falling back to this instance", "err", err)
		}
	}
	return t.check(t.takeLocal(h, false), user)
}

func (t *backupTickets) check(tk *backupTicket, user uuid.UUID) error {
	if tk == nil || tk.user != user {
		return errBackupTicketInvalid
	}
	return nil
}

// takeLocal removes and returns this instance's live copy of the ticket.
// onlyUnshared: a copy Valkey also had is dropped, not honoured (Valkey's
// miss means another instance spent it).
func (t *backupTickets) takeLocal(h string, onlyUnshared bool) *backupTicket {
	t.mu.Lock()
	defer t.mu.Unlock()
	tk, ok := t.m[h]
	if !ok {
		return nil
	}
	delete(t.m, h)
	if !t.now().Before(tk.expires) || (onlyUnshared && tk.shared) {
		return nil
	}
	return &tk
}

func (t *backupTickets) sweepLocked() {
	now := t.now()
	for h, tk := range t.m {
		if !now.Before(tk.expires) {
			delete(t.m, h)
		}
	}
}
