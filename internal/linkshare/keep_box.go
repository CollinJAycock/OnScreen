package linkshare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/transcode"
)

// LabelAway is on every title that an outpost doesn't keep. While the main server can't
// be reached, everybody is kept from what has it.
const LabelAway = "away"

// tick looks whether the main server is there.
func (k *Keeper) tick(ctx context.Context) {
	online := k.cfg.Online(ctx)
	now := time.Now()
	k.mu.Lock()
	if !k.ticked.IsZero() && !online {
		k.away += now.Sub(k.ticked)
	}
	came, was := online && !k.online, k.offline
	left := k.online && !online
	k.ticked, k.online = now, online
	if online {
		k.since, k.offline, k.away = time.Time{}, false, 0
		k.box.ContactAt = pgtype.Timestamptz{Time: k.cfg.now(), Valid: true}
	} else {
		if k.since.IsZero() {
			k.since = now
		}
		// One that was never connected has nothing to leave out.
		k.offline = k.box.ContactAt.Valid && now.Sub(k.since) >= lookAway
	}
	// Nothing to remember before the first contact.
	save := k.box.ContactAt.Valid && (came || left || now.Sub(k.saved) >= saveEvery)
	if save {
		k.saved = now
	}
	offline, contact, away := k.offline, k.box.ContactAt, k.away
	report := online && (save || k.news && now.Sub(k.told) >= tellEvery)
	if report {
		k.news, k.told = false, now
	}
	k.mu.Unlock()

	if save {
		if err := k.s.q.SaveOutpostContact(ctx, gen.SaveOutpostContactParams{ContactAt: contact, AwaySeconds: int64(away.Seconds())}); err != nil {
			k.warn(ctx, "note the last contact", err)
		}
	}
	if offline != was {
		k.log.InfoContext(ctx, "outpost: the main server "+map[bool]string{true: "can't be reached, so only what is kept here is shown", false: "is back"}[offline])
		if k.cfg.Changed != nil {
			k.cfg.Changed()
		}
	}
	if came {
		if err := k.s.q.RetryOutpostTitles(ctx); err != nil {
			k.warn(ctx, "try again what didn't work", err)
		}
		k.Kick()
	}
	if report {
		k.report(ctx)
	}
}

// Offline reports whether the main server has been missing for longer than a moment.
// Then only what is kept is shown.
func (k *Keeper) Offline() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.offline
}

// Locked reports whether it has been too long since the last contact.
func (k *Keeper) Locked() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.locked()
}

func (k *Keeper) locked() bool {
	if k.box.LockDays == 0 || !k.box.ContactAt.Valid || k.online {
		return false
	}
	// The clock of a small box can be behind, so the time it has been running counts
	// as well.
	return max(k.away, k.cfg.now().Sub(k.box.ContactAt.Time)) > time.Duration(k.box.LockDays)*24*time.Hour
}

// Kept reports whether a title or a file plays from here.
func (k *Keeper) Kept(ctx context.Context, id uuid.UUID) (bool, error) { return k.s.q.IsKept(ctx, id) }

// Speed is how fast this outpost converts.
func (k *Keeper) Speed() Speed {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.speed
}

// SetSpeed keeps what was measured.
func (k *Keeper) SetSpeed(ctx context.Context, s Speed) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := k.s.q.SetOutpostSpeed(ctx, b); err != nil {
		return err
	}
	k.mu.Lock()
	k.speed = s
	k.mu.Unlock()
	k.Kick()
	return nil
}

// mayCopy: the main server is there, nobody is watching from it, and it is a time at which
// copying is allowed.
func (k *Keeper) mayCopy(now time.Time) bool {
	if k.cfg.Busy != nil && k.cfg.Busy() {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.online && within24(k.box.FromMinute, k.box.UntilMinute, now)
}

func within24(from, until *int16, now time.Time) bool {
	if from == nil || until == nil || *from == *until {
		return true
	}
	m := int16(now.Hour()*60 + now.Minute()) //nolint:gosec // G115: below 1440
	if *from < *until {
		return m >= *from && m < *until
	}
	return m >= *from || m < *until
}

// Rules are what the caretaker sets. nil: no limit.
type Rules struct {
	Bytes *int64
	// Hours at which files may be copied, in minutes since midnight. Both or neither.
	From, Until *int16
	Kbps        *int32
}

// ErrRules is returned for rules that can't be.
var ErrRules = errors.New("linkshare: not a limit that can be set")

// SetRules replaces them.
func (k *Keeper) SetRules(ctx context.Context, r Rules) error {
	minute := func(m *int16) bool { return m == nil || *m >= 0 && *m < 24*60 }
	if r.Bytes != nil && *r.Bytes < 1<<30 || !minute(r.From) || !minute(r.Until) || (r.From == nil) != (r.Until == nil) || r.Kbps != nil && *r.Kbps < 100 {
		return ErrRules
	}
	if err := k.s.q.SetOutpostRules(ctx, gen.SetOutpostRulesParams{LimitBytes: r.Bytes, FromMinute: r.From, UntilMinute: r.Until, Kbps: r.Kbps}); err != nil {
		return err
	}
	k.mu.Lock()
	k.box.LimitBytes, k.box.FromMinute, k.box.UntilMinute, k.box.Kbps = r.Bytes, r.From, r.Until, r.Kbps
	k.mu.Unlock()
	k.Kick()
	return nil
}

// Caretaker reports whether somebody looks after this outpost.
func (k *Keeper) Caretaker(ctx context.Context, person uuid.UUID) (bool, error) {
	people, err := k.s.q.ListOutpostPeople(ctx)
	return slices.ContainsFunc(people, func(p gen.ListOutpostPeopleRow) bool { return p.UserID == person && p.Caretaker }), err
}

// ── Devices ──────────────────────────────────────────────────────────────────

// Saw notes a device that somebody here watches on, and what it can play.
func (k *Keeper) Saw(ctx context.Context, platform, name, address, caps string) {
	if caps == "" || len(caps) > 2000 || name == "" {
		return
	}
	key := platform + "\x00" + name + "\x00" + address + "\x00" + caps
	k.mu.Lock()
	last, known := k.seen[key]
	if known && time.Since(last) < time.Hour {
		k.mu.Unlock()
		return
	}
	if len(k.seen) > 500 {
		clear(k.seen)
	}
	k.seen[key] = time.Now()
	k.mu.Unlock()
	if err := k.s.q.SawOutpostDevice(ctx, gen.SawOutpostDeviceParams{Platform: platform, Name: name, Address: address, Caps: caps}); err != nil {
		k.warn(ctx, "note a device", err)
	}
}

// LabelDevice gives a device a name of its own.
func (k *Keeper) LabelDevice(ctx context.Context, id uuid.UUID, label string) (bool, error) {
	n, err := k.s.q.LabelOutpostDevice(ctx, gen.LabelOutpostDeviceParams{ID: id, Label: line(label, 60)})
	return n > 0, err
}

// ForgetDevice drops a device, until it is used again.
func (k *Keeper) ForgetDevice(ctx context.Context, id uuid.UUID) (bool, error) {
	n, err := k.s.q.ForgetOutpostDevice(ctx, id)
	k.mu.Lock()
	clear(k.seen)
	k.mu.Unlock()
	return n > 0, err
}

// ── Pins ─────────────────────────────────────────────────────────────────────

// Pins is what somebody has pinned.
type Pins struct {
	Items     map[uuid.UUID]bool
	Libraries map[uuid.UUID]bool // whose new titles are kept
}

type heldPins struct {
	Pins
	at time.Time
}

// pinsFor is how long an answer of the main server is used again.
const pinsFor = time.Minute

// Errors about pins.
var (
	ErrTooManyPins = errors.New("linkshare: too many pins")
	ErrNotPinnable = errors.New("linkshare: that can't be pinned")
)

// Pins asks the main server what somebody has pinned. ErrOffline when it can't.
func (k *Keeper) Pins(ctx context.Context, person uuid.UUID) (Pins, error) {
	k.mu.Lock()
	held, ok := k.pins[person]
	k.mu.Unlock()
	if ok && time.Since(held.at) < pinsFor {
		return held.Pins, nil
	}
	return k.askPins(ctx, pinsRequest{Person: person})
}

// Pin pins a title for somebody, or takes that back.
func (k *Keeper) Pin(ctx context.Context, person, item uuid.UUID, on bool) error {
	r, err := k.s.q.GetRemoteID(ctx, item)
	if err != nil {
		return err
	}
	return k.changePins(ctx, pinsRequest{Person: person, Item: &r.RemoteID, On: on})
}

// KeepNew has the new titles of a library kept for somebody, or not any more.
func (k *Keeper) KeepNew(ctx context.Context, person, library uuid.UUID, on bool) error {
	libs, err := k.s.q.ListLinkedLibraries(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(libs, func(l gen.ListLinkedLibrariesRow) bool { return l.ID == library })
	if i < 0 {
		return ErrNotPinnable
	}
	return k.changePins(ctx, pinsRequest{Person: person, Library: &libs[i].LinkLibraryID, On: on})
}

func (k *Keeper) changePins(ctx context.Context, req pinsRequest) error {
	if _, err := k.askPins(ctx, req); err != nil {
		return err
	}
	k.s.look(everyLink) // for the new list
	return nil
}

func (k *Keeper) askPins(ctx context.Context, req pinsRequest) (Pins, error) {
	// A page waits for this. Right after a cut nobody knows yet that there is no answer.
	wait := pairTime
	if req.Item != nil || req.Library != nil {
		wait = signInTime
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var in pinsReply
	if err := k.s.askMain(ctx, pathPins, req, &in, 256<<10); err != nil {
		return Pins{}, err
	}
	switch in.Refused {
	case "":
	case refusedTooMany:
		return Pins{}, ErrTooManyPins
	default:
		return Pins{}, ErrNotPinnable
	}
	peers, err := k.s.links.Peers(ctx)
	if err != nil {
		return Pins{}, err
	}
	i := slices.IndexFunc(peers, func(p link.Peer) bool { return p.Kind == link.KindMain && p.Status == link.StatusActive })
	if i < 0 {
		return Pins{}, ErrOffline
	}
	libs, err := k.s.q.ListLinkedLibraries(ctx)
	if err != nil {
		return Pins{}, err
	}
	out := Pins{Items: map[uuid.UUID]bool{}, Libraries: map[uuid.UUID]bool{}}
	for _, it := range first(in.Items, 2*maxPins) {
		if slices.Contains(itemTypes, it.Type) {
			out.Items[itemID(peers[i].Fingerprint, it.Type, it.ID)] = true
		}
	}
	for _, l := range libs {
		if slices.Contains(in.Libraries, l.LinkLibraryID) {
			out.Libraries[l.ID] = true
		}
	}
	k.mu.Lock()
	if len(k.pins) > maxPeople {
		clear(k.pins)
	}
	k.pins[req.Person] = heldPins{out, time.Now()}
	k.mu.Unlock()
	return out, nil
}

// ── The page about it ────────────────────────────────────────────────────────

// ShelfTitle is a title on the outpost's page.
type ShelfTitle struct {
	ID     uuid.UUID
	Title  string
	Type   string
	Parent string // the show or artist
	Season *int32
	Number *int32
	Year   *int32
	Size   int64
	Done   int64
	Kept   bool
	Pinned bool
	Why    string // the most important reason
	// Problem says why it isn't kept yet, or can't be.
	Problem string
}

// ShelfDevice is a device, and what won't play on it without the main server.
type ShelfDevice struct {
	ID       uuid.UUID
	Name     string
	Label    string
	Platform string
	Address  string
	SeenAt   time.Time
	Fails    []ShelfTitle
}

// Shelf is what an outpost keeps, for its page.
type Shelf struct {
	Kept    []ShelfTitle
	Waiting []ShelfTitle // the next ones to be copied, in that order
	Left    []ShelfTitle // no room
	// Hidden are kept titles that the viewer may not see.
	Hidden      int
	HiddenBytes int64

	Titles       int   // kept
	Bytes        int64 // on the disk
	Room         int64 // for all of it
	WaitingCount int
	WaitingBytes int64
	PinsLeft     int // pinned, and no room for it

	Work    Work
	Working *ShelfTitle // nil: nothing, or not for the viewer to see
	// Speed: bytes a second lately, 0 when nothing is being copied.
	Rules    Rules
	Offline  bool
	Since    time.Time
	Locked   bool
	LockDays int
	Problem  string // DiskMissing, "disk" or ""
	Converts Speed
	Devices  []ShelfDevice
	Copying  bool // it may copy at this hour
}

const shelfWaiting = 50

// Shelf describes what is kept, as far as somebody may see it.
func (k *Keeper) Shelf(ctx context.Context, sees itemlabel.Filter) (Shelf, error) {
	rows, err := k.s.q.ListOutpostShelf(ctx, gen.ListOutpostShelfParams{Blocked: sees.BlockedArg(), Allowed: sees.AllowedArg()})
	if err != nil {
		return Shelf{}, err
	}
	k.mu.Lock()
	plan, work := k.plan, k.work
	out := Shelf{Work: work, Rules: Rules{k.box.LimitBytes, k.box.FromMinute, k.box.UntilMinute, k.box.Kbps}, Offline: k.offline, Since: k.since,
		Locked: k.locked(), LockDays: int(k.box.LockDays), Problem: k.disk, Converts: k.speed, Copying: within24(k.box.FromMinute, k.box.UntilMinute, k.cfg.now())}
	k.mu.Unlock()

	about := func(id uuid.UUID) (why string, pinned bool) {
		if i, ok := plan.in[id]; ok {
			return plan.keep[i].why, plan.keep[i].pinned
		}
		return "", false
	}
	begun := map[uuid.UUID]gen.ListOutpostShelfRow{}
	var kept []uuid.UUID
	names := map[uuid.UUID]ShelfTitle{}
	for _, r := range rows {
		begun[r.ItemID] = r
		out.Bytes += r.Done
		if !r.Kept {
			continue
		}
		out.Titles++
		if !r.Visible {
			out.Hidden++
			out.HiddenBytes += r.Size
			continue
		}
		t := ShelfTitle{ID: r.ItemID, Title: r.Title, Type: r.Type, Parent: r.ParentTitle, Season: r.ParentIndex, Number: r.Index, Year: r.Year, Size: r.Size, Done: r.Done, Kept: true}
		t.Why, t.Pinned = about(r.ItemID)
		out.Kept = append(out.Kept, t)
		kept, names[r.ItemID] = append(kept, r.ItemID), t
	}
	room, _, err := k.room(out.Bytes)
	if err != nil {
		k.warn(ctx, "look how much is free", err)
	}
	out.Room = room

	var ids []uuid.UUID
	var waiting []choice
	for _, c := range plan.keep {
		if begun[c.item].Kept {
			continue
		}
		out.WaitingCount++
		out.WaitingBytes += c.size - begun[c.item].Done
		if len(waiting) < shelfWaiting {
			waiting, ids = append(waiting, c), append(ids, c.item)
		}
	}
	if work.Item != uuid.Nil { // what is being written isn't in the table yet
		out.WaitingBytes = max(out.WaitingBytes-(work.Done-begun[work.Item].Done), 0)
		ids = append(ids, work.Item)
	}
	for _, l := range plan.left {
		if l.pinned {
			out.PinsLeft++
		}
		if len(ids) < 3*shelfWaiting {
			ids = append(ids, l.item)
		}
	}
	about2, err := k.s.q.ListTitlesByID(ctx, gen.ListTitlesByIDParams{Ids: ids, Blocked: sees.BlockedArg(), Allowed: sees.AllowedArg()})
	if err != nil {
		return Shelf{}, err
	}
	name := func(id uuid.UUID) (ShelfTitle, bool) {
		i := slices.IndexFunc(about2, func(r gen.ListTitlesByIDRow) bool { return r.ID == id && r.Visible })
		if i < 0 {
			return ShelfTitle{}, false
		}
		r := about2[i]
		return ShelfTitle{ID: r.ID, Title: r.Title, Type: r.Type, Parent: r.ParentTitle, Season: r.ParentIndex, Number: r.Index, Year: r.Year}, true
	}
	for _, c := range waiting {
		if t, ok := name(c.item); ok {
			t.Size, t.Done, t.Why, t.Pinned, t.Problem = c.size, begun[c.item].Done, c.why, c.pinned, begun[c.item].Problem
			out.Waiting = append(out.Waiting, t)
		}
	}
	for _, l := range plan.left {
		if t, ok := name(l.item); ok {
			t.Size, t.Pinned, t.Problem = l.size, l.pinned, l.reason
			out.Left = append(out.Left, t)
		}
	}
	if t, ok := name(work.Item); ok {
		t.Size, t.Done = work.Size, work.Done
		out.Working = &t
	}
	out.Devices, err = k.shelfDevices(ctx, kept, names)
	return out, err
}

// shelfDevices says for each device which of the kept titles won't play on it from here.
func (k *Keeper) shelfDevices(ctx context.Context, kept []uuid.UUID, names map[uuid.UUID]ShelfTitle) ([]ShelfDevice, error) {
	rows, err := k.s.q.ListOutpostDevices(ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	files, err := k.s.q.ListFilesOfTitles(ctx, kept)
	if err != nil {
		return nil, err
	}
	paths, err := k.s.q.ListOutpostPaths(ctx)
	if err != nil {
		return nil, err
	}
	here := map[string]bool{}
	for _, p := range paths {
		here[p.Path] = true
	}
	var titles []candidate
	for _, r := range files {
		if !here[r.FilePath] {
			continue
		}
		if n := len(titles); n == 0 || titles[n-1].item != r.MediaItemID {
			titles = append(titles, candidate{r.MediaItemID, []version{{}}})
		}
		v := &titles[len(titles)-1].versions[0]
		v.files = append(v.files, asFile(r))
	}
	out := make([]ShelfDevice, len(rows))
	converts := k.Speed().Converts
	for i, d := range rows {
		out[i] = ShelfDevice{ID: d.ID, Name: d.Name, Label: d.Label, Platform: d.Platform, Address: d.Address, SeenAt: d.SeenAt.Time}
		caps := transcode.ParseCapabilities(d.Caps)
		for _, t := range titles {
			if !t.versions[0].plays(caps, converts) {
				out[i].Fails = append(out[i].Fails, names[t.item])
			}
		}
	}
	return out, nil
}

// TitleState is what somebody sees about one title: a film, or a show with episodes.
type TitleState struct {
	Total, Kept int
	// Waiting: it is going to be copied, or is being copied.
	Waiting bool
	Pinned  bool
	// CanPin: the main server is there, so it can be pinned.
	CanPin bool
}

// Title says whether a title is kept.
func (k *Keeper) Title(ctx context.Context, person, item uuid.UUID, sees itemlabel.Filter) (TitleState, error) {
	n, err := k.s.q.CountKeptUnder(ctx, gen.CountKeptUnderParams{ID: item, Blocked: sees.BlockedArg(), Allowed: sees.AllowedArg()})
	if err != nil {
		return TitleState{}, err
	}
	out := TitleState{Total: int(n.Total), Kept: int(n.Kept)}
	k.mu.Lock()
	_, out.Waiting = k.plan.in[item]
	k.mu.Unlock()
	out.Waiting = out.Waiting && out.Kept < out.Total
	pins, err := k.Pins(ctx, person)
	if err == nil {
		out.CanPin, out.Pinned = true, pins.Items[item]
	}
	return out, nil
}

// report tells the admin's server how it is going.
func (k *Keeper) report(ctx context.Context) {
	titles, err := k.s.q.ListOutpostTitles(ctx)
	if err != nil {
		k.warn(ctx, "describe itself", err)
		return
	}
	var out Report
	kept := map[uuid.UUID]int64{}
	for _, t := range titles {
		out.Bytes += t.Done
		if t.Here {
			out.Titles++
			kept[t.ItemID] = t.Size
		}
	}
	if room, _, err := k.room(out.Bytes); err == nil {
		out.Room = room
	}
	k.mu.Lock()
	for _, c := range k.plan.keep {
		if _, ok := kept[c.item]; !ok {
			out.Waiting++
			out.WaitingSize += c.size
		}
	}
	if out.Problem = k.problem; out.Problem != "" {
		at := k.failed.UTC()
		out.ProblemAt = &at
	}
	if k.disk != "" {
		out.Problem = k.disk
	}
	if !k.took_.IsZero() {
		at := k.took_.UTC()
		out.Followed = &at
	}
	k.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := k.tell(ctx, out); err != nil && !errors.Is(err, ErrOffline) {
		k.warn(ctx, "describe itself", err)
	}
}

func (k *Keeper) tell(ctx context.Context, r Report) error {
	peers, err := k.s.links.Peers(ctx)
	if err != nil {
		return err
	}
	for _, p := range peers {
		if p.Kind == link.KindMain && p.Status == link.StatusActive {
			b, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if err := k.s.post(ctx, p.ID, pathReport, b); err != nil {
				return fmt.Errorf("%w: %w", ErrOffline, err)
			}
		}
	}
	return nil
}
