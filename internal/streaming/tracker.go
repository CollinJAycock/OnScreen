// Package streaming provides a tracker for active direct-play HTTP streams
// (clients hitting /media/files/* directly). In production it uses Valkey so
// all API instances share the same view of active streams. In tests it falls
// back to an in-memory map (no Valkey required).
package streaming

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/valkey"
)

const entryTTL = 45 * time.Second

// listCacheTTL is how long the Valkey-mode List result is reused. List SCANs
// the whole keyspace (rate-limit buckets, sessions, segments: tens of
// thousands of keys on a busy server) plus one GET per stream, and runs on
// every /sessions poll and every playback start by a user with a stream
// limit. A new or removed stream on this instance drops the cached list at
// once; another instance's shows within listCacheTTL, well inside the lag
// a stream already has before its first byte or heartbeat registers it.
const listCacheTTL = 2 * time.Second

// Entry represents one active direct-play stream. It is populated one of two
// ways: from raw file-server traffic (Touch — FilePath set, MediaItemID zero)
// or from a player's progress heartbeat (Heartbeat — MediaItemID set, FilePath
// empty). The heartbeat form keeps a stream visible while a buffering client
// has stopped fetching bytes (see Heartbeat).
type Entry struct {
	FilePath    string
	MediaItemID uuid.UUID
	ClientIP    string
	ClientName  string
	FirstSeen   time.Time
	LastSeen    time.Time

	// UserID is the authenticated viewer (zero for legacy / middleware
	// entries that predate user attribution). Set by TouchFile and
	// HeartbeatUser, which key the entry per user so two viewers behind one
	// address don't collapse into one card and an admin stop can target the
	// exact (user, item, device) triple.
	UserID uuid.UUID
	// FileID is the media_files row StreamFile served (file-traffic entries
	// from TouchFile only). For an optimized version it is the source file
	// the version was made from.
	FileID uuid.UUID
	// OptimizedID is the optimized version being served instead of the
	// source file (TouchOptimized); zero for the source itself.
	OptimizedID uuid.UUID
	// FromHeartbeat marks an entry refreshed by the player's progress beacon
	// rather than byte traffic. Its ClientName is the player's self-reported
	// device name, which is what the web player matches a playback.stop
	// event against; a byte-traffic ClientName is only a User-Agent prefix.
	FromHeartbeat bool
	// Decision is the playback decision the client itself reported on its
	// heartbeat (already allowlisted by the caller); "" when it didn't say.
	Decision string
}

// Tracker records and expires direct-play stream activity.
// Create with NewValkeyTracker for production or NewTracker for tests.
type Tracker struct {
	v *valkey.Client // nil → in-memory mode

	// in-memory fallback (tests / single-instance with no Valkey dependency)
	mu             sync.Mutex
	entries        map[string]*Entry
	posMu          sync.Mutex
	positionByItem map[uuid.UUID]itemPlayState

	// Valkey-mode List cache (see listCacheTTL). listMu is held across a
	// refresh so concurrent callers share one SCAN. gen counts new and
	// removed entries on this instance; a list read under an older gen is
	// not reused.
	listMu    sync.Mutex
	listAt    time.Time // zero = nothing cached
	listGen   uint64
	listCache []Entry
	gen       atomic.Uint64
}

type itemPlayState struct {
	PositionMS int64     `json:"position_ms"`
	DurationMS int64     `json:"duration_ms"`
	LastUpdate time.Time `json:"last_update"`
}

// NewTracker creates an in-memory Tracker (used in tests).
func NewTracker() *Tracker {
	return &Tracker{
		entries:        make(map[string]*Entry),
		positionByItem: make(map[uuid.UUID]itemPlayState),
	}
}

// NewValkeyTracker creates a Tracker backed by Valkey so all instances sharing
// the same Valkey server see the same stream activity.
func NewValkeyTracker(v *valkey.Client) *Tracker {
	return &Tracker{v: v}
}

// SetItemState records the latest playback position and duration for a media item.
func (t *Tracker) SetItemState(mediaItemID uuid.UUID, positionMS, durationMS int64) {
	if t.v != nil {
		state := itemPlayState{PositionMS: positionMS, DurationMS: durationMS, LastUpdate: time.Now()}
		if b, err := json.Marshal(state); err == nil {
			_ = t.v.Set(context.Background(), posKey(mediaItemID), string(b), entryTTL)
		}
		return
	}
	t.posMu.Lock()
	defer t.posMu.Unlock()
	t.positionByItem[mediaItemID] = itemPlayState{PositionMS: positionMS, DurationMS: durationMS, LastUpdate: time.Now()}
}

// GetItemState returns the last known playback position and duration.
// Both values are 0 if no state has been recorded.
func (t *Tracker) GetItemState(mediaItemID uuid.UUID) (positionMS, durationMS int64) {
	if t.v != nil {
		raw, err := t.v.Get(context.Background(), posKey(mediaItemID))
		if err != nil {
			return 0, 0
		}
		var state itemPlayState
		if err := json.Unmarshal([]byte(raw), &state); err != nil {
			return 0, 0
		}
		return state.PositionMS, state.DurationMS
	}
	t.posMu.Lock()
	s := t.positionByItem[mediaItemID]
	t.posMu.Unlock()
	return s.PositionMS, s.DurationMS
}

// upsert creates the entry under key from init when absent, then applies
// refresh and stamps LastSeen. Shared by every writer so the Valkey and
// in-memory modes can't drift apart field by field.
func (t *Tracker) upsert(key string, init Entry, refresh func(*Entry)) {
	now := time.Now()

	if t.v != nil {
		var e Entry
		if raw, err := t.v.Get(context.Background(), streamKey(key)); err == nil {
			_ = json.Unmarshal([]byte(raw), &e)
		}
		isNew := e.FirstSeen.IsZero()
		if isNew {
			e = init
			e.FirstSeen = now
		}
		refresh(&e)
		e.LastSeen = now
		if b, err := json.Marshal(e); err == nil {
			_ = t.v.Set(context.Background(), streamKey(key), string(b), entryTTL)
		}
		if isNew {
			// A stream starting here must count at once (the stream limit
			// reads List), not after the cached list expires.
			t.gen.Add(1)
		}
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[key]
	if !ok {
		fresh := init
		fresh.FirstSeen = now
		e = &fresh
		t.entries[key] = e
	}
	refresh(e)
	e.LastSeen = now
}

// Touch records or refreshes an active stream entry.
func (t *Tracker) Touch(clientIP, filePath, clientName string) {
	t.upsert(clientIP+"|"+filePath, Entry{FilePath: filePath, ClientIP: clientIP}, func(e *Entry) {
		e.ClientName = clientName
	})
}

// TouchFile records byte traffic StreamFile served to an authenticated
// viewer. Unlike Touch it knows who is watching and which item/file the
// bytes belong to, so the entry is keyed per (user, client, item) -- one
// entry per stream no matter how many range requests or which of the item's
// files -- and the sessions API can resolve it without a path lookup.
func (t *Tracker) TouchFile(userID uuid.UUID, clientIP string, mediaItemID, fileID uuid.UUID, filePath, clientName string) {
	init := Entry{UserID: userID, MediaItemID: mediaItemID, ClientIP: clientIP}
	t.upsert(bytesEntryKey(userID, clientIP, mediaItemID), init, func(e *Entry) {
		e.FileID = fileID
		e.OptimizedID = uuid.Nil
		e.FilePath = filePath
		e.ClientName = clientName
	})
}

// TouchOptimized is TouchFile for an optimized version of the item (a
// pre-made MP4 served instead of sourceFileID). Same entry as the item's
// other byte traffic, so a viewer switching between the source and the
// optimized version stays one card; the card shows whichever was served last.
func (t *Tracker) TouchOptimized(userID uuid.UUID, clientIP string, mediaItemID, sourceFileID, optimizedID uuid.UUID, filePath, clientName string) {
	init := Entry{UserID: userID, MediaItemID: mediaItemID, ClientIP: clientIP}
	t.upsert(bytesEntryKey(userID, clientIP, mediaItemID), init, func(e *Entry) {
		e.FileID = sourceFileID
		e.OptimizedID = optimizedID
		e.FilePath = filePath
		e.ClientName = clientName
	})
}

// HeartbeatUser is Heartbeat attributed to a viewer, carrying the decision
// the client reported (already allowlisted by the caller, "" when unknown).
// A zero userID keys the entry exactly as Heartbeat always has.
func (t *Tracker) HeartbeatUser(userID uuid.UUID, clientIP string, mediaItemID uuid.UUID, clientName, decision string) {
	init := Entry{UserID: userID, MediaItemID: mediaItemID, ClientIP: clientIP, FromHeartbeat: true}
	t.upsert(heartbeatEntryKey(userID, clientIP, mediaItemID), init, func(e *Entry) {
		e.MediaItemID = mediaItemID
		e.ClientName = clientName
		e.FromHeartbeat = true
		if decision != "" {
			e.Decision = decision
		}
	})
}

// RemoveHeartbeatUser is RemoveHeartbeat for an entry written by HeartbeatUser.
func (t *Tracker) RemoveHeartbeatUser(userID uuid.UUID, clientIP string, mediaItemID uuid.UUID) {
	t.remove(heartbeatEntryKey(userID, clientIP, mediaItemID))
}

// RemoveStream drops every entry of one viewer's stream of an item from one
// client -- the heartbeat and the byte-traffic entry -- so an admin-stopped
// direct play leaves "Now Playing" at once instead of lingering for entryTTL.
func (t *Tracker) RemoveStream(userID uuid.UUID, clientIP string, mediaItemID uuid.UUID) {
	t.remove(heartbeatEntryKey(userID, clientIP, mediaItemID), bytesEntryKey(userID, clientIP, mediaItemID))
}

func (t *Tracker) remove(keys ...string) {
	if t.v != nil {
		full := make([]string, len(keys))
		for i, k := range keys {
			full[i] = streamKey(k)
		}
		_ = t.v.Del(context.Background(), full...)
		t.gen.Add(1)
		return
	}
	t.mu.Lock()
	for _, k := range keys {
		delete(t.entries, k)
	}
	t.mu.Unlock()
}

// HasStream reports whether the tracker already holds a live stream of the
// item for this viewer and client — byte traffic or a progress heartbeat —
// i.e. whether a request continues a playback rather than starting one.
// One key lookup per form; cheap enough to run on every range request.
func (t *Tracker) HasStream(userID uuid.UUID, clientIP string, mediaItemID uuid.UUID) bool {
	keys := []string{bytesEntryKey(userID, clientIP, mediaItemID), heartbeatEntryKey(userID, clientIP, mediaItemID)}
	if t.v != nil {
		for _, k := range keys {
			if _, err := t.v.Get(context.Background(), streamKey(k)); err == nil {
				return true
			}
		}
		return false
	}
	cutoff := time.Now().Add(-entryTTL)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range keys {
		if e, ok := t.entries[k]; ok && !e.LastSeen.Before(cutoff) {
			return true
		}
	}
	return false
}

// List returns all entries seen within entryTTL. Expired in-memory entries
// are pruned on each call; Valkey entries expire automatically via TTL, and
// the Valkey listing is reused for listCacheTTL (see there). The returned
// slice is the caller's own.
func (t *Tracker) List() []Entry {
	if t.v != nil {
		t.listMu.Lock()
		defer t.listMu.Unlock()
		gen := t.gen.Load()
		if !t.listAt.IsZero() && t.listGen == gen && time.Since(t.listAt) < listCacheTTL {
			return slices.Clone(t.listCache)
		}
		live, ok := t.listValkey()
		if ok {
			t.listCache, t.listAt, t.listGen = live, time.Now(), gen
		} else {
			t.listAt = time.Time{} // a failed SCAN is retried by the next call
		}
		return slices.Clone(live)
	}

	cutoff := time.Now().Add(-entryTTL)
	t.mu.Lock()
	defer t.mu.Unlock()
	var live []Entry
	for k, e := range t.entries {
		if e.LastSeen.Before(cutoff) {
			delete(t.entries, k)
			continue
		}
		live = append(live, *e)
	}
	return live
}

// listValkey reads every stream entry from Valkey. ok is false when the SCAN
// failed (nothing to cache).
func (t *Tracker) listValkey() (live []Entry, ok bool) {
	keys, err := t.v.Scan(context.Background(), "stream:entry:*")
	if err != nil {
		return nil, false
	}
	for _, k := range keys {
		raw, err := t.v.Get(context.Background(), k)
		if err != nil {
			continue
		}
		var e Entry
		if err := json.Unmarshal([]byte(raw), &e); err == nil {
			live = append(live, e)
		}
	}
	return live, true
}

func streamKey(entryKey string) string { return "stream:entry:" + entryKey }
func posKey(id uuid.UUID) string       { return fmt.Sprintf("stream:pos:%s", id) }

// itemEntryKey keys a progress-driven (Heartbeat) entry. The "item:" segment
// keeps it from colliding with a path-keyed (Touch) entry for the same client.
func itemEntryKey(clientIP string, id uuid.UUID) string {
	return clientIP + "|item:" + id.String()
}

// heartbeatEntryKey keys a HeartbeatUser entry. A zero user keeps the legacy
// itemEntryKey so anonymous callers (and entries written before user
// attribution) behave exactly as before.
func heartbeatEntryKey(userID uuid.UUID, clientIP string, id uuid.UUID) string {
	if userID == uuid.Nil {
		return itemEntryKey(clientIP, id)
	}
	return clientIP + "|u:" + userID.String() + "|item:" + id.String()
}

// bytesEntryKey keys a TouchFile entry: one per (user, client, item), distinct
// from the same stream's heartbeat entry so the two writers never overwrite
// each other's fields.
func bytesEntryKey(userID uuid.UUID, clientIP string, id uuid.UUID) string {
	return clientIP + "|u:" + userID.String() + "|bytes:" + id.String()
}
