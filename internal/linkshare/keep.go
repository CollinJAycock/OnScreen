package linkshare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/scanner"
	"github.com/onscreen/onscreen/internal/transcode"
)

// Keeper keeps files of the main server on an outpost's disk (docs/outposts-design.md,
// section 5): what was picked for it, as far as there is room. Such a title
// has its place on this disk as its files' path, so everything that plays, converts or
// reads subtitles treats it like any other server's own.
type Keeper struct {
	s    *Syncer
	cfg  KeeperConfig
	log  *slog.Logger
	wake chan struct{}
	pace *pacer

	mu      sync.Mutex
	box     gen.OutpostBox // what is stored about this outpost
	speed   Speed
	started time.Time
	online  bool
	offline bool      // for longer than a moment
	since   time.Time // without the main server
	ticked  time.Time
	away    time.Duration // running without the main server since the last contact
	saved   time.Time     // when that was last stored
	told    time.Time     // when the main server was last told how it is going
	news    bool          // something changed since then
	peer    link.Peer     // the main server, as of the last pass
	work    Work
	plan    planned
	disk    string // what is wrong with the disk
	problem string // why it couldn't take over something
	failed  time.Time
	took_   time.Time
	pins    heldPins
	listed  bool                 // it has taken over what is picked since it started
	seen    map[string]time.Time // devices already noted
	at      map[string]time.Time // and addresses
	misses  []Miss
	// homeTold is when the main server was last told where this outpost is.
	homeTold time.Time
	mine     []string // where it is, as of mineAt
	mineAt   time.Time
	// replan: something changed that matters to what is being copied.
	replan bool
}

// KeeperConfig is what a Keeper needs from the rest of the server.
type KeeperConfig struct {
	// Dir holds the files, <title>/<file>.<ending>.
	Dir string
	// Online reports whether the main server can be reached right now.
	Online func(ctx context.Context) bool
	// Playing are the titles somebody is watching. They aren't removed yet.
	Playing func(ctx context.Context) map[uuid.UUID]bool
	// Busy: somebody is watching something from the main server. Copying waits, so that it
	// doesn't take the line from them. Optional.
	Busy func() bool
	// Piece is how much to ask for at once, so that somebody who begins to watch doesn't
	// wait for what is on its way. 0: everything. Optional.
	Piece func(link uuid.UUID) int64
	// Thumbs is the folder of a title's seek pictures.
	Thumbs func(item uuid.UUID) string
	// Addresses are where this server can be reached in the home, as far as it can tell by
	// itself. Optional: it notes where it has been reached.
	Addresses func() []string
	// Secure: it speaks HTTPS.
	Secure bool
	// Changed is told that lists have changed for everybody.
	Changed func()

	space func(dir string) (free, total int64, err error)
	now   func() time.Time
}

// Work is what is being copied.
type Work struct {
	Item  uuid.UUID
	Done  int64
	Size  int64
	Speed int64 // bytes a second, lately
}

// Problems of a title or of the outpost, for its page.
const (
	problemNoRoom     = "no_room"    // the disk is full, and what's on it is being watched
	problemChanged    = "changed"    // the file was replaced while it was copied
	problemUnreadable = "unreadable" // the main server can't read it
	problemDamaged    = "damaged"    // what arrived isn't what was sent
	problemDisk       = "disk"       // it can't be written
	problemConnection = "connection"
	// DiskMissing: the folder isn't the one that the files are in.
	DiskMissing = "disk_missing"
	// DiskOther: it has the files of another outpost, or of this one before it was set up
	// again.
	DiskOther = "disk_other"
)

const (
	keepEvery = time.Minute
	// tickEvery is how often it looks whether the main server is there, and lookAway
	// how long that has to be missing before lists show only what's kept.
	tickEvery = 5 * time.Second
	lookAway  = 15 * time.Second
	saveEvery = 5 * time.Minute
	tellEvery = 20 * time.Second
	// syncPiece is how much is copied between two times that it's made sure to be on the
	// disk. After a power cut, copying goes on from there.
	syncPiece = 64 << 20
	stallTime = time.Minute
	diskFile  = "onscreen-outpost"
	// tagRefused stands in for a tag when the main server doesn't let a title be kept.
	tagRefused = "-"
)

var (
	errPaused  = errors.New("linkshare: copying is paused")
	errNoRoom  = errors.New("linkshare: no room")
	errChanged = errors.New("linkshare: it is another file now")
	errDamaged = errors.New("linkshare: the copy isn't like the original")
	errGone    = errors.New("linkshare: the main server doesn't have it")
	errOldMain = errors.New("linkshare: the main server has to be updated first")
)

// NewKeeper makes the keeper of an outpost. It follows what the Syncer copies.
func NewKeeper(s *Syncer, cfg KeeperConfig, log *slog.Logger) *Keeper {
	if cfg.space == nil {
		cfg.space = diskSpace
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	k := &Keeper{s: s, cfg: cfg, log: log, wake: make(chan struct{}, 1), started: time.Now(), seen: map[string]time.Time{}, at: map[string]time.Time{},
		plan: planned{in: map[uuid.UUID]int{}}}
	k.pace = &pacer{kbps: func(context.Context) int {
		k.mu.Lock()
		defer k.mu.Unlock()
		return int(deref(k.box.Kbps))
	}}
	s.keeper = k
	if s.art != nil {
		s.art.spare = k.pictured
	}
	return k
}

// Kick has it look at everything again now.
func (k *Keeper) Kick() {
	k.mu.Lock()
	k.replan = true
	k.mu.Unlock()
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// Load reads what is stored about this outpost. It has to come first.
func (k *Keeper) Load(ctx context.Context) error {
	box, err := k.s.q.GetOutpostBox(ctx)
	if err != nil {
		return fmt.Errorf("read the outpost's settings: %w", err)
	}
	k.mu.Lock()
	k.box, k.speed = box, readSpeed(box.Speed)
	k.away = time.Duration(box.AwaySeconds) * time.Second
	k.mu.Unlock()
	return k.makeHomeKey(ctx)
}

// Run copies and removes files until ctx ends.
func (k *Keeper) Run(ctx context.Context) {
	k.checkDisk(ctx)
	k.checkFiles(ctx)
	var look sync.WaitGroup
	look.Go(func() {
		t := time.NewTicker(tickEvery)
		defer t.Stop()
		for {
			k.tick(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	defer look.Wait()
	for {
		for ctx.Err() == nil && k.step(ctx) {
		}
		select {
		case <-ctx.Done():
			return
		case <-k.wake:
		case <-time.After(keepEvery):
		}
		k.checkDisk(ctx)
	}
}

func (k *Keeper) warn(ctx context.Context, what string, err error, args ...any) {
	if ctx.Err() == nil {
		k.log.WarnContext(ctx, "outpost: "+what, append(args, "err", err)...)
	}
}

// ── The disk ─────────────────────────────────────────────────────────────────

// checkDisk makes sure that the folder is the one the files are in. A USB disk that
// isn't there after a restart leaves an empty folder: taking that for the disk would
// copy everything again, to the wrong place.
func (k *Keeper) checkDisk(ctx context.Context) {
	state, err := k.lookAtDisk(ctx)
	if err != nil {
		k.warn(ctx, "look at the disk", err, "folder", k.cfg.Dir)
		state = problemDisk
	}
	k.mu.Lock()
	was := k.disk
	k.disk = state
	k.mu.Unlock()
	if was != state && state != "" {
		k.log.ErrorContext(ctx, "outpost: its files can't be used", "folder", k.cfg.Dir, "problem", state)
	}
}

func (k *Keeper) lookAtDisk(ctx context.Context) (string, error) {
	k.mu.Lock()
	id := k.box.DiskID
	k.mu.Unlock()
	if id == "" { // the first start
		if err := os.MkdirAll(k.cfg.Dir, 0o755); err != nil {
			return "", err
		}
	}
	found, err := os.ReadFile(filepath.Join(k.cfg.Dir, diskFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if id != "" && strings.TrimSpace(string(found)) == id {
		return "", nil
	}
	if id != "" {
		paths, err := k.s.q.ListOutpostPaths(ctx)
		if err != nil {
			return "", err
		}
		if len(paths) > 0 {
			return DiskMissing, nil
		}
		if err := os.MkdirAll(k.cfg.Dir, 0o755); err != nil {
			return "", err
		}
	}
	folders, err := k.folders()
	if err != nil {
		return "", err
	}
	if len(folders) > 0 {
		return DiskOther, nil
	}
	return "", k.markDisk(ctx)
}

// folders are those of titles on the disk.
func (k *Keeper) folders() ([]uuid.UUID, error) {
	dirs, err := os.ReadDir(k.cfg.Dir)
	if err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, d := range dirs {
		if id, err := uuid.Parse(d.Name()); err == nil && d.IsDir() {
			out = append(out, id)
		}
	}
	return out, nil
}

// markDisk makes this folder the one for the files.
func (k *Keeper) markDisk(ctx context.Context) error {
	id := uuid.NewString()
	if err := writeFile(filepath.Join(k.cfg.Dir, diskFile), []byte(id+"\n")); err != nil {
		return err
	}
	if err := k.s.q.SetOutpostDisk(ctx, id); err != nil {
		return err
	}
	k.mu.Lock()
	k.box.DiskID = id
	k.mu.Unlock()
	return nil
}

// NewDisk starts over with whatever disk is there now. What an outpost kept on it before is
// deleted.
func (k *Keeper) NewDisk(ctx context.Context) error {
	k.mu.Lock()
	asks := k.disk == DiskMissing || k.disk == DiskOther
	k.mu.Unlock()
	if !asks { // nothing uses the files right now, or it couldn't be done here
		return nil
	}
	if err := os.MkdirAll(k.cfg.Dir, 0o755); err != nil {
		return err
	}
	if err := k.s.q.DropAllOutpostTitles(ctx); err != nil {
		return err
	}
	if err := k.markDisk(ctx); err != nil {
		return err
	}
	k.sweep(ctx, map[uuid.UUID]bool{})
	k.relabel(ctx)
	k.checkDisk(ctx)
	k.Kick()
	return nil
}

// checkFiles compares what should be on the disk with what is, after a start.
func (k *Keeper) checkFiles(ctx context.Context) {
	k.mu.Lock()
	bad := k.disk != ""
	k.mu.Unlock()
	if bad {
		return
	}
	files, err := k.s.q.ListOutpostPaths(ctx)
	if err != nil {
		k.warn(ctx, "list the files", err)
		return
	}
	known := map[uuid.UUID]bool{}
	for _, f := range files {
		known[f.ItemID] = true
		if fi, err := os.Stat(f.Path); f.Done == 0 || err == nil && fi.Size() >= f.Done {
			continue
		}
		k.log.WarnContext(ctx, "outpost: a file is missing on the disk, so it is copied again", "path", f.Path)
		if err := k.unkeep(ctx, f.ItemID); err != nil {
			k.warn(ctx, "stop using a file", err)
			continue
		}
		if err := k.s.q.SetOutpostFileDone(ctx, gen.SetOutpostFileDoneParams{FileID: f.FileID, Done: 0}); err != nil {
			k.warn(ctx, "copy a file again", err)
		}
	}
	k.sweep(ctx, known)
}

// sweep removes the folders of titles it doesn't know: a removal that was cut short leaves
// them behind. Only on a disk that is this outpost's own.
func (k *Keeper) sweep(ctx context.Context, known map[uuid.UUID]bool) {
	folders, err := k.folders()
	if err != nil {
		k.warn(ctx, "read the folder", err)
		return
	}
	for _, id := range folders {
		if !known[id] {
			k.removeFiles(ctx, id)
		}
	}
}

func (k *Keeper) dirOf(item uuid.UUID) string { return filepath.Join(k.cfg.Dir, item.String()) }

func (k *Keeper) removeFiles(ctx context.Context, item uuid.UUID) {
	dirs := []string{k.dirOf(item)}
	if k.cfg.Thumbs != nil {
		dirs = append(dirs, k.cfg.Thumbs(item))
	}
	for _, d := range dirs {
		if err := os.RemoveAll(d); err != nil {
			k.warn(ctx, "remove files", err, "folder", d)
		}
	}
}

// room is how much there is for what is kept altogether, and how much of that is free.
func (k *Keeper) room(used int64) (all, free int64, err error) {
	disk, total, err := k.cfg.space(k.cfg.Dir)
	if err != nil {
		return 0, 0, err
	}
	// Something is left for the database, pictures and conversions, which are often on
	// the same disk.
	free = max(disk-min(max(total/20, 2<<30), 20<<30), 0)
	all = used + free
	k.mu.Lock()
	limit := k.box.LimitBytes
	k.mu.Unlock()
	if limit != nil && *limit < all {
		all, free = *limit, max(min(free, *limit-used), 0)
	}
	return all, free, nil
}

// ── What to keep ─────────────────────────────────────────────────────────────

// follow asks the main server what was picked.
func (k *Keeper) follow(ctx context.Context, p link.Peer) error {
	titles, err := k.s.q.ListOutpostTitles(ctx)
	if err != nil {
		return fmt.Errorf("list what is kept: %w", err)
	}
	var req wantedRequest
	here := map[uuid.UUID]uuid.UUID{}
	for _, t := range titles {
		here[t.RemoteID] = t.ItemID
		req.Have = append(req.Have, t.RemoteID)
	}
	var in wantedReply
	if _, err := k.s.ask(ctx, p.ID, http.MethodPost, pathWanted, req, &in, 16<<20); err != nil {
		return fmt.Errorf("ask what to keep: %w", err)
	}
	if in.Wanted == nil {
		return errOldMain
	}
	local := map[uuid.UUID]uuid.UUID{}
	for id, t := range in.Titles {
		if slices.Contains(itemTypes, t.Type) {
			local[id] = itemID(p.Fingerprint, t.Type, id)
		}
	}
	wanted, off := []uuid.UUID{}, []uuid.UUID{}
	for _, id := range first(in.Wanted, maxWanted) {
		if item, ok := local[id]; ok {
			wanted = append(wanted, item)
		}
	}
	for _, id := range in.Off {
		if item, ok := here[id]; ok {
			off = append(off, item)
		}
	}
	err = pgx.BeginFunc(ctx, k.s.pool, func(tx pgx.Tx) error {
		q := k.s.q.WithTx(tx)
		if err := q.ClearOutpostWanted(ctx); err != nil {
			return err
		}
		if err := q.AddOutpostWanted(ctx, wanted); err != nil {
			return err
		}
		if err := q.SetOutpostDropped(ctx, off); err != nil {
			return err
		}
		for remote, item := range here {
			t, may := in.Titles[remote]
			if !may && slices.Contains(in.Away, remote) {
				continue // its drive may be back tomorrow
			}
			if t.Tag = text(t.Tag, 64); t.Tag == "" {
				t.Tag = tagRefused
			}
			if err := q.SetLatestOutpostTag(ctx, gen.SetLatestOutpostTagParams{ItemID: item, Tag: t.Tag}); err != nil {
				return err
			}
		}
		return q.SetOutpostLockDays(ctx, int32(min(max(in.LockDays, 0), 3650))) //nolint:gosec // G115: in range
	})
	if err != nil {
		return fmt.Errorf("keep what to keep: %w", err)
	}
	k.mu.Lock()
	k.listed = true
	k.pins = heldPins{}                                               // something may have been picked on the main server
	k.peer, k.box.LockDays = p, int32(min(max(in.LockDays, 0), 3650)) //nolint:gosec // G115: in range
	k.mu.Unlock()
	if err := k.s.q.DropOldOutpostDevices(ctx); err != nil {
		k.warn(ctx, "forget old devices", err)
	}
	k.relabel(ctx)
	k.Kick()
	return nil
}

// took notes whether everything the main server said was taken over, for the admin.
func (k *Keeper) took(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case err == nil:
		k.took_, k.problem = time.Now(), ""
	case errors.Is(err, link.ErrNotConnected), errors.Is(err, context.Canceled):
	default:
		if k.problem == "" {
			k.failed = time.Now()
		}
		k.problem = err.Error()
	}
}

// unlinked: there is no main server any more. The files go with the titles.
func (k *Keeper) unlinked(ctx context.Context) {
	k.mu.Lock()
	fresh := k.peer.ID == uuid.Nil && !k.box.ContactAt.Valid
	k.mu.Unlock()
	if fresh {
		return
	}
	if err := k.s.q.ForgetOutpostAddresses(ctx); err != nil {
		k.warn(ctx, "forget where it was", err)
		return
	}
	if err := k.s.q.ResetOutpostBox(ctx); err != nil {
		k.warn(ctx, "forget the main server", err)
		return
	}
	if err := k.Load(ctx); err != nil {
		k.warn(ctx, "forget the main server", err)
		return
	}
	k.mu.Lock()
	k.peer, k.away, k.pins, k.listed = link.Peer{}, 0, heldPins{}, false
	k.misses, k.mine, k.homeTold = nil, nil, time.Time{}
	clear(k.at)
	k.mu.Unlock()
	k.Kick()
}

func (k *Keeper) relabel(ctx context.Context) {
	k.mu.Lock()
	k.news = true
	k.mu.Unlock()
	n, err := k.s.q.LabelAway(ctx)
	for range 3 { // the catalog may be written to at the same time
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "40P01" {
			break
		}
		n, err = k.s.q.LabelAway(ctx)
	}
	if err != nil {
		k.warn(ctx, "note what is kept", err)
		return
	}
	if n > 0 && k.cfg.Changed != nil {
		k.cfg.Changed()
	}
}

func asFile(r gen.ListFilesOfTitlesRow) media.File {
	num := func(v *int32) *int {
		if v == nil {
			return nil
		}
		n := int(*v)
		return &n
	}
	f := media.File{ID: r.ID, MediaItemID: r.MediaItemID, FilePath: r.FilePath, FileSize: r.FileSize, Status: "active", Container: r.Container,
		VideoCodec: r.VideoCodec, AudioCodec: r.AudioCodec, ResolutionW: num(r.ResolutionW), ResolutionH: num(r.ResolutionH), Bitrate: r.Bitrate,
		HDRType: r.HdrType, AudioStreams: r.AudioStreams, SubtitleStreams: r.SubtitleStreams, DurationMS: r.DurationMs, VideoBitDepth: num(r.VideoBitDepth),
		Edition: r.Edition, VideoProfile: r.VideoProfile, VideoLevel: num(r.VideoLevel)}
	if r.PartIndex != nil {
		n := int(*r.PartIndex)
		f.PartIndex = &n
	}
	if r.DvProfile != nil {
		n := int(*r.DvProfile)
		f.DVProfile = &n
	}
	if v, err := r.FrameRate.Float64Value(); err == nil && v.Valid {
		f.FrameRate = &v.Float64
	}
	return f
}

// candidates reads the versions of titles.
func (k *Keeper) candidates(ctx context.Context, items []uuid.UUID) (map[uuid.UUID]candidate, error) {
	rows, err := k.s.q.ListFilesOfTitles(ctx, items)
	if err != nil {
		return nil, err
	}
	files := map[uuid.UUID][]media.File{}
	for _, r := range rows {
		files[r.MediaItemID] = append(files[r.MediaItemID], asFile(r))
	}
	out := make(map[uuid.UUID]candidate, len(files))
	for item, f := range files {
		out[item] = candidate{item, versionsOf(f)}
	}
	return out, nil
}

func (k *Keeper) devices(ctx context.Context) ([]transcode.ClientCapabilities, error) {
	rows, err := k.s.q.ListOutpostDevices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]transcode.ClientCapabilities, len(rows))
	for i, d := range rows {
		out[i] = transcode.ParseCapabilities(d.Caps)
	}
	return out, nil
}

// look works out what to keep right now.
func (k *Keeper) look(ctx context.Context, titles []gen.ListOutpostTitlesRow, files []gen.ListOutpostPathsRow) (planned, error) {
	rows, err := k.s.q.ListOutpostWanted(ctx)
	if err != nil {
		return planned{}, err
	}
	is := make(map[uuid.UUID]bool, len(rows))
	picked := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		is[r.ItemID] = true
		if r.Known {
			picked = append(picked, r.ItemID)
		}
	}
	all, err := k.candidates(ctx, picked)
	if err != nil {
		return planned{}, err
	}
	devices, err := k.devices(ctx)
	if err != nil {
		return planned{}, err
	}
	used := int64(0)
	for _, t := range titles {
		used += t.Done
	}
	has := map[uuid.UUID]bool{}
	for _, f := range files {
		has[f.FileID] = f.Done > 0
	}
	room, _, err := k.room(used)
	if err != nil {
		return planned{}, fmt.Errorf("look how much is free: %w", err)
	}
	// What isn't picked any more, was taken off and still plays, or is away on the main
	// server right now, takes its room as well.
	for _, t := range titles {
		if _, known := all[t.ItemID]; !known || !is[t.ItemID] {
			room -= t.Done
		}
	}
	plan := decide(picked, all, devices, k.Speed().Converts, has, max(room, 0))
	plan.picked = is
	return plan, nil
}

// step does the next thing there is to do, and reports whether there may be more.
func (k *Keeper) step(ctx context.Context) bool {
	k.checkDisk(ctx)
	k.mu.Lock()
	k.replan = false
	peer, bad, listed := k.peer, k.disk != "", k.listed
	k.mu.Unlock()
	if bad {
		return false
	}
	titles, err := k.s.q.ListOutpostTitles(ctx)
	if err != nil {
		k.warn(ctx, "list what is kept", err)
		return false
	}
	alone := false
	if peer.ID == uuid.Nil && len(titles) > 0 {
		if alone, err = k.alone(ctx); err != nil {
			k.warn(ctx, "look for the main server", err)
			return false
		}
	}
	ended := func(t gen.ListOutpostTitlesRow) bool { return alone || t.LatestTag == tagRefused }
	if err := k.dropAll(ctx, titles, ended, "it's gone, or may not be kept"); err != nil {
		k.warn(ctx, "remove titles", err)
		return false
	}
	titles = slices.DeleteFunc(titles, ended)
	playing := map[uuid.UUID]bool{}
	if k.cfg.Playing != nil {
		playing = k.cfg.Playing(ctx)
	}
	off := func(t gen.ListOutpostTitlesRow) bool { return t.Dropped && !playing[t.ItemID] }
	if err := k.dropAll(ctx, titles, off, "it was taken off"); err != nil {
		k.warn(ctx, "remove titles", err)
		return false
	}
	titles = slices.DeleteFunc(titles, off)
	files, err := k.s.q.ListOutpostPaths(ctx)
	if err != nil {
		k.warn(ctx, "list the files", err)
		return false
	}
	plan, err := k.look(ctx, titles, files)
	if err != nil {
		k.warn(ctx, "work out what to keep", err)
		return false
	}
	k.mu.Lock()
	k.plan = plan
	k.mu.Unlock()
	state := map[uuid.UUID]gen.ListOutpostTitlesRow{}
	for _, t := range titles {
		state[t.ItemID] = t
	}
	used := map[uuid.UUID][]uuid.UUID{}
	for _, f := range files {
		if f.Used {
			used[f.ItemID] = append(used[f.ItemID], f.FileID)
		}
	}
	// Begun, and there is no room for it now, or it isn't picked any more. Not before the
	// main server has said what is. One that isn't in the catalog right now stays: the main
	// server says when it is gone for good.
	if err := k.dropAll(ctx, titles, func(t gen.ListOutpostTitlesRow) bool {
		return !t.Gone && !t.Here && !t.Dropped && (!t.Kept && plan.noRoom(t.ItemID) || listed && !plan.picked[t.ItemID])
	}, "there is no room for what was begun, or it isn't picked any more"); err != nil {
		k.warn(ctx, "remove titles", err)
		return false
	}
	if !k.fits(ctx, plan, titles, playing) {
		return true
	}
	if peer.ID == uuid.Nil || !k.mayCopy(k.cfg.now()) {
		return false
	}
	for _, c := range plan.keep {
		t, begun := state[c.item]
		if t.Here && t.Tag == t.LatestTag && sameFiles(used[c.item], c.files) || begun && t.RetryAt.Valid && t.RetryAt.Time.After(time.Now()) {
			continue
		}
		err := k.keep(ctx, peer, c)
		k.mu.Lock()
		k.work = Work{}
		k.mu.Unlock()
		switch {
		case ctx.Err() != nil:
			return false
		case errors.Is(err, errPaused):
			return true // look again whether to go on, and with what
		case errors.Is(err, link.ErrNotConnected):
			return false // it goes on when the connection is back
		case err != nil:
			k.log.WarnContext(ctx, "outpost: a title couldn't be copied", "title", c.item, "err", err)
			if err := k.s.q.FailOutpostTitle(ctx, gen.FailOutpostTitleParams{ItemID: c.item, Problem: problemOf(err)}); err != nil {
				k.warn(ctx, "note a problem", err)
				return false
			}
		}
		return true
	}
	return false
}

// alone reports whether this outpost has no main server any more.
func (k *Keeper) alone(ctx context.Context) (bool, error) {
	peers, err := k.s.links.Peers(ctx)
	return err == nil && !slices.ContainsFunc(peers, func(p link.Peer) bool { return p.Kind == link.KindMain && p.Status != link.StatusEnded }), err
}

func sameFiles(a, b []uuid.UUID) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(id uuid.UUID) bool { return !slices.Contains(b, id) })
}

func problemOf(err error) string {
	var status statusError
	switch {
	case errors.Is(err, errNoRoom), errors.Is(err, syscall.ENOSPC):
		return problemNoRoom
	case errors.Is(err, errChanged):
		return problemChanged
	case errors.Is(err, errGone):
		return problemUnreadable
	case errors.Is(err, errDamaged):
		return problemDamaged
	case errors.As(err, new(*os.PathError)):
		return problemDisk
	case errors.As(err, &status) && int(status) == http.StatusNotFound:
		return problemUnreadable
	}
	return problemConnection
}

// fits removes titles when less space is allowed than they take: first those that aren't
// picked any more, then those that the other picks leave no room for, and last those that are
// gone from the main server for now. The ones that have been here the longest go first, and
// never one that is playing. It reports false when it did something.
func (k *Keeper) fits(ctx context.Context, plan planned, titles []gen.ListOutpostTitlesRow, playing map[uuid.UUID]bool) bool {
	k.mu.Lock()
	limit := k.box.LimitBytes
	k.mu.Unlock()
	used := int64(0)
	for _, t := range titles {
		used += t.Done
	}
	if limit == nil || used <= *limit {
		return true
	}
	turn := func(t gen.ListOutpostTitlesRow) int {
		switch {
		case t.Gone:
			return 2
		case plan.picked[t.ItemID]:
			return 1
		}
		return 0
	}
	for now := range 3 {
		for _, t := range titles {
			if _, fits := plan.in[t.ItemID]; fits || !t.Kept || turn(t) != now || playing[t.ItemID] {
				continue
			}
			if err := k.drop(ctx, t.ItemID, "to make room"); err != nil {
				k.warn(ctx, "make room", err)
				return true
			}
			k.relabel(ctx)
			return false
		}
	}
	return true
}

// enough reports errNoRoom when there isn't as much as is needed. Nothing is removed for it.
func (k *Keeper) enough(ctx context.Context, need int64) error {
	titles, err := k.s.q.ListOutpostTitles(ctx)
	if err != nil {
		return err
	}
	used := int64(0)
	for _, t := range titles {
		used += t.Done
	}
	_, free, err := k.room(used)
	if err == nil && free < need {
		return errNoRoom
	}
	return err
}

// dropAll removes the titles that say so.
func (k *Keeper) dropAll(ctx context.Context, titles []gen.ListOutpostTitlesRow, if_ func(gen.ListOutpostTitlesRow) bool, why string) error {
	kept := false
	for _, t := range titles {
		if !if_(t) {
			continue
		}
		if err := k.drop(ctx, t.ItemID, why); err != nil {
			return err
		}
		kept = kept || t.Kept
	}
	if kept {
		k.relabel(ctx)
	}
	return nil
}

// drop removes a title from the disk. It is still listed, unless it is gone. The labels
// have to be put right after it.
func (k *Keeper) drop(ctx context.Context, item uuid.UUID, why string) error {
	err := pgx.BeginFunc(ctx, k.s.pool, func(tx pgx.Tx) error {
		q := k.s.q.WithTx(tx)
		if err := q.LeaveOutpostFiles(ctx, item); err != nil {
			return err
		}
		if err := q.DropKeptSubtitles(ctx, item); err != nil {
			return err
		}
		if err := q.DeleteTrickplayStatus(ctx, item); err != nil {
			return err
		}
		return q.DropOutpostTitle(ctx, item)
	})
	if err != nil {
		return err
	}
	k.removeFiles(ctx, item)
	k.log.InfoContext(ctx, "outpost: removed a title from the disk", "title", item, "because", why)
	return nil
}

// unkeep has a title no longer play from the disk, without removing anything.
func (k *Keeper) unkeep(ctx context.Context, item uuid.UUID) error {
	err := pgx.BeginFunc(ctx, k.s.pool, func(tx pgx.Tx) error {
		q := k.s.q.WithTx(tx)
		if err := q.LeaveOutpostFiles(ctx, item); err != nil {
			return err
		}
		return q.UnmarkOutpostTitle(ctx, item)
	})
	if err == nil {
		k.relabel(ctx)
	}
	return err
}

// ── Copying a title ──────────────────────────────────────────────────────────

// keep copies a title with everything it needs, or what has changed of it. When it was
// cut short it goes on where it stopped.
func (k *Keeper) keep(ctx context.Context, p link.Peer, c choice) error {
	remote, err := k.s.q.GetRemoteID(ctx, c.item)
	if err != nil {
		return fmt.Errorf("look up a title: %w", err)
	}
	if err := k.s.q.BeginOutpostTitle(ctx, gen.BeginOutpostTitleParams{ItemID: c.item, RemoteID: remote.RemoteID}); err != nil {
		return err
	}
	var about keepReply
	if _, err := k.s.ask(ctx, p.ID, http.MethodGet, pathItems+"/"+remote.RemoteID.String()+"/files", nil, &about, 1<<20); err != nil {
		return fmt.Errorf("ask about a title: %w", err)
	}
	var files []keepFile
	for _, id := range c.files {
		i := slices.IndexFunc(about.Files, func(f keepFile) bool { return fileID(p.Fingerprint, f.ID) == id })
		if i < 0 {
			return errGone
		}
		if f := about.Files[i]; !fileExt.MatchString(f.Ext) || f.Size <= 0 || f.Tag == "" || len(f.Tag) > 64 || f.Hash == "" || len(f.Hash) > 128 {
			return errBadData
		}
		files = append(files, about.Files[i])
	}
	dir := k.dirOf(c.item)
	old, err := k.note(ctx, p, c, files, dir)
	if err != nil {
		return err
	}
	now, err := k.s.q.ListOutpostFiles(ctx, c.item)
	if err != nil {
		return err
	}
	now = slices.DeleteFunc(now, func(f gen.OutpostFile) bool { return !slices.Contains(c.files, f.FileID) })
	total, done := int64(0), int64(0)
	for _, f := range now {
		total, done = total+f.Size, done+f.Done
	}
	err = k.enough(ctx, total-done)
	if errors.Is(err, errNoRoom) && old {
		// Both versions don't fit. The one from before goes.
		if err := k.unkeep(ctx, c.item); err != nil {
			return err
		}
		if _, err := k.note(ctx, p, c, files, dir); err != nil {
			return err
		}
		err = k.enough(ctx, total-done)
	}
	if err != nil {
		return err
	}
	// Not the folders above it: without them, the disk is gone.
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	k.mu.Lock()
	k.work = Work{Item: c.item, Done: done, Size: total}
	k.mu.Unlock()
	for _, f := range now {
		if f.Done == f.Size {
			continue
		}
		if err := k.copy(ctx, p, f); err != nil {
			return err
		}
		if err := k.check(ctx, f); err != nil {
			return err
		}
	}
	return k.finish(ctx, p, c, remote.RemoteID, about, files, dir)
}

func (k *Keeper) pathOf(dir string, p link.Peer, f keepFile) string {
	return filepath.Join(dir, fileID(p.Fingerprint, f.ID).String()+"."+f.Ext)
}

// note writes down which files of a title to copy, and removes what is left of others. The
// version that plays now stays until the new one is here, unless one of its files is another
// one on the main server now. old: there is such a version.
func (k *Keeper) note(ctx context.Context, p link.Peer, c choice, files []keepFile, dir string) (old bool, err error) {
	before, err := k.s.q.ListOutpostFiles(ctx, c.item)
	if err != nil {
		return false, err
	}
	stays := func(b gen.OutpostFile, f keepFile) bool {
		return b.Size == f.Size && b.Path == k.pathOf(dir, p, f) && (b.Tag == f.Tag || b.Done == b.Size && b.Hash == f.Hash)
	}
	for _, b := range before {
		i := slices.IndexFunc(files, func(f keepFile) bool { return f.ID == b.RemoteID })
		if b.Used && i >= 0 && !stays(b, files[i]) {
			if err := k.unkeep(ctx, c.item); err != nil {
				return false, err
			}
			break
		}
	}
	var gone []string
	err = pgx.BeginFunc(ctx, k.s.pool, func(tx pgx.Tx) error {
		q := k.s.q.WithTx(tx)
		if gone, err = q.DropOutpostFiles(ctx, gen.DropOutpostFilesParams{ItemID: c.item, Keep: c.files, KeepUsed: true}); err != nil {
			return err
		}
		for _, f := range files {
			if err := q.PutOutpostFile(ctx, gen.PutOutpostFileParams{FileID: fileID(p.Fingerprint, f.ID), ItemID: c.item, RemoteID: f.ID,
				Path: k.pathOf(dir, p, f), Size: f.Size, Tag: f.Tag, Hash: f.Hash}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	for _, path := range gone {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	after, err := k.s.q.ListOutpostFiles(ctx, c.item)
	return slices.ContainsFunc(after, func(f gen.OutpostFile) bool { return f.Used && !slices.Contains(c.files, f.FileID) }), err
}

// copy fetches a file, or the rest of it.
func (k *Keeper) copy(ctx context.Context, p link.Peer, f gen.OutpostFile) error {
	out, err := os.OpenFile(f.Path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	// Only what was made sure to be on the disk counts: after a power cut, the end of
	// a file can be anything.
	if err := out.Truncate(f.Done); err != nil {
		return err
	}
	if _, err := out.Seek(f.Done, io.SeekStart); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	stalled := time.AfterFunc(stallTime, stop)
	defer stalled.Stop()
	// ask requests a part of it.
	ask := func(from, to int64) (io.ReadCloser, error) {
		h := http.Header{"If-Match": {`"` + f.Tag + `"`}, "Range": {fmt.Sprintf("bytes=%d-%d", from, to-1)}}
		res, err := k.s.conn.Do(ctx, p.ID, http.MethodGet, pathFiles+"/"+f.RemoteID.String(), h, nil)
		if err != nil {
			return nil, err
		}
		switch res.StatusCode {
		case http.StatusPartialContent:
			if res.Header.Get("Content-Range") == fmt.Sprintf("bytes %d-%d/%d", from, to-1, f.Size) {
				return res.Body, nil
			}
			err = errChanged
		case http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable:
			err = errChanged
		default:
			err = statusError(res.StatusCode)
		}
		_ = res.Body.Close()
		return nil, err
	}

	done, synced := f.Done, f.Done
	save := func() error {
		if err := out.Sync(); err != nil {
			return err
		}
		synced = done
		// Also when the server is stopping: it is on the disk.
		return k.s.q.SetOutpostFileDone(context.WithoutCancel(ctx), gen.SetOutpostFileDoneParams{FileID: f.FileID, Done: done})
	}
	// Hours at which copying is allowed end, and something may come first now.
	pause := func() error {
		err := k.goOn()
		if err != nil {
			err = errors.Join(err, save())
		}
		return err
	}
	buf := make([]byte, paceStep)
	mark, marked := time.Now(), done
	var body io.ReadCloser
	defer func() {
		if body != nil {
			_ = body.Close()
		}
	}()
	for until := done; done < f.Size; {
		if done == until {
			if body != nil {
				_ = body.Close()
				body = nil
			}
			until = f.Size
			if k.cfg.Piece != nil {
				if n := k.cfg.Piece(p.ID); n > 0 {
					until = min(done+n, f.Size)
				}
			}
			if body, err = ask(done, until); err != nil {
				if done > f.Done {
					err = errors.Join(err, save())
				}
				return err
			}
		}
		n, err := body.Read(buf[:min(int64(len(buf)), until-done)])
		if n > 0 {
			stalled.Reset(stallTime)
			if _, err := out.Write(buf[:n]); err != nil {
				return errors.Join(err, save())
			}
			done += int64(n)
			if since := time.Since(mark); since > 2*time.Second {
				k.progress(int64(n), done-marked, since)
				mark, marked = time.Now(), done
				if err := pause(); err != nil && done < f.Size {
					return err
				}
			} else {
				k.progress(int64(n), 0, 0)
			}
			if done-synced >= syncPiece {
				if err := save(); err != nil {
					return err
				}
			}
			stalled.Stop() // waiting for one's own limit isn't a stall
			if err := k.pace.wait(ctx, n); err != nil {
				return errors.Join(err, save())
			}
			stalled.Reset(stallTime)
		}
		if err != nil && done < until {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return errors.Join(err, save())
		}
	}
	return out.Sync() // it counts as here once it was compared (check)
}

// goOn reports errPaused when copying has to stop, or something else may come first.
func (k *Keeper) goOn() error {
	if !k.mayCopy(k.cfg.now()) {
		return errPaused
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.replan {
		return errPaused
	}
	return nil
}

func (k *Keeper) progress(n, moved int64, in time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.work.Done += n
	if in > 0 {
		speed := int64(float64(moved) / in.Seconds())
		if k.work.Speed > 0 {
			speed = (3*k.work.Speed + speed) / 4
		}
		k.work.Speed = speed
	}
}

// check compares a copy with the original. Only then all of it counts as here, so one that a
// power cut came in between of is looked at again.
func (k *Keeper) check(ctx context.Context, f gen.OutpostFile) error {
	in, err := os.Open(f.Path)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	got, err := scanner.HashReader(ctx, in, fi.Size())
	if err != nil {
		return err
	}
	done := f.Size
	if fi.Size() != f.Size || got != f.Hash {
		done, err = 0, errDamaged
	}
	return errors.Join(err, k.s.q.SetOutpostFileDone(context.WithoutCancel(ctx), gen.SetOutpostFileDoneParams{FileID: f.FileID, Done: done}))
}

// finish fetches the small things that belong to a title, and then has it play from here.
func (k *Keeper) finish(ctx context.Context, p link.Peer, c choice, remote uuid.UUID, about keepReply, files []keepFile, dir string) error {
	type subtitle struct {
		gen.AddKeptSubtitleParams
	}
	var subs []subtitle
	var offsets []gen.UpsertSubtitleStreamOffsetParams
	kept := map[string]bool{}
	for _, f := range files {
		id := fileID(p.Fingerprint, f.ID)
		kept[filepath.Base(k.pathOf(dir, p, f))] = true
		for _, s := range first(f.Subtitles, 200) {
			if !token2(s.Language) || !token2(s.Source) {
				continue
			}
			b, err := k.extra(ctx, p, pathFiles+"/"+f.ID.String()+"/subtitles/"+s.ID.String())
			if errors.Is(err, errGone) {
				continue
			}
			if err != nil {
				return err
			}
			name := localID(p.Fingerprint, "subtitle", s.ID).String()
			path := filepath.Join(dir, name+".vtt")
			if err := writeFile(path, b); err != nil {
				return err
			}
			kept[name+".vtt"] = true
			subs = append(subs, subtitle{gen.AddKeptSubtitleParams{ID: uuid.MustParse(name), FileID: id, Language: s.Language, Title: opt(line(s.Title, 200)),
				Forced: s.Forced, Sdh: s.SDH, Source: s.Source, SourceID: opt(line(s.SourceID, 200)), StoragePath: path, OffsetMs: s.OffsetMS}})
		}
		for _, o := range first(f.Offsets, 200) {
			offsets = append(offsets, gen.UpsertSubtitleStreamOffsetParams{FileID: id, StreamIndex: o.Stream, OffsetMs: o.MS})
		}
	}
	syncDir(dir)
	seek, err := k.seekPictures(ctx, p, c.item, remote, about.Seek)
	if err != nil {
		return err
	}
	if err := k.pictures(ctx, c.item); err != nil {
		return err
	}
	err = pgx.BeginFunc(ctx, k.s.pool, func(tx pgx.Tx) error {
		q := k.s.q.WithTx(tx)
		// The version from before.
		if err := q.LeaveOutpostFiles(ctx, c.item); err != nil {
			return err
		}
		if _, err := q.DropOutpostFiles(ctx, gen.DropOutpostFilesParams{ItemID: c.item, Keep: c.files}); err != nil {
			return err
		}
		n, err := q.UseOutpostFiles(ctx, gen.UseOutpostFilesParams{ItemID: c.item, Files: c.files})
		if err != nil {
			return err
		}
		if n != int64(len(files)) {
			return errChanged // since the title was last copied; it is looked at again
		}
		if err := q.DropKeptSubtitles(ctx, c.item); err != nil {
			return err
		}
		for _, s := range subs {
			if err := q.AddKeptSubtitle(ctx, s.AddKeptSubtitleParams); err != nil {
				return err
			}
		}
		for _, o := range offsets {
			if err := q.UpsertSubtitleStreamOffset(ctx, o); err != nil {
				return err
			}
		}
		if seek != nil {
			err = q.PutKeptThumbs(ctx, *seek)
		} else {
			err = q.DeleteTrickplayStatus(ctx, c.item)
		}
		if err != nil {
			return err
		}
		return q.MarkOutpostTitleKept(ctx, gen.MarkOutpostTitleKeptParams{ItemID: c.item, Tag: about.Tag})
	})
	if err != nil {
		return err
	}
	// Subtitles from before that aren't there any more.
	if old, err := os.ReadDir(dir); err == nil {
		for _, f := range old {
			if !kept[f.Name()] {
				_ = os.Remove(filepath.Join(dir, f.Name()))
			}
		}
	}
	k.relabel(ctx)
	k.log.InfoContext(ctx, "outpost: keeps a title", "title", c.item, "bytes", c.size)
	return nil
}

// extra fetches something small.
func (k *Keeper) extra(ctx context.Context, p link.Peer, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	res, err := k.s.conn.Do(ctx, p.ID, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, errGone
	default:
		return nil, statusError(res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxExtra+1))
	if err == nil && len(b) > maxExtra {
		err = errTooBig
	}
	return b, err
}

// seekPictures fetches the pictures shown while seeking. nil when there are none.
func (k *Keeper) seekPictures(ctx context.Context, p link.Peer, item, remote uuid.UUID, t *keepThumbs) (*gen.PutKeptThumbsParams, error) {
	if !t.ok() || k.cfg.Thumbs == nil {
		return nil, nil
	}
	dir := k.cfg.Thumbs(item)
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	names := []string{"index.vtt"}
	for i := range t.Sprites {
		names = append(names, fmt.Sprintf("sprite_%03d.jpg", i+1))
	}
	for i := range t.Chapters {
		names = append(names, fmt.Sprintf("chapter_%03d.jpg", i))
	}
	for _, name := range names {
		b, err := k.extra(ctx, p, pathItems+"/"+remote.String()+"/seek/"+name)
		if errors.Is(err, errGone) {
			return nil, os.RemoveAll(dir) // being made again right now
		}
		if err != nil {
			return nil, err
		}
		if err := writeFile(filepath.Join(dir, name), b); err != nil {
			return nil, err
		}
		if err := k.pace.wait(ctx, min(len(b), paceStep)); err != nil {
			return nil, err
		}
	}
	syncDir(dir)
	return &gen.PutKeptThumbsParams{ItemID: item, FileID: pgtype.UUID{Bytes: fileID(p.Fingerprint, t.File), Valid: true}, SpriteCount: t.Sprites, IntervalSec: t.Interval,
		ThumbWidth: t.Width, ThumbHeight: t.Height, GridCols: t.Cols, GridRows: t.Rows, ChapterThumbCount: t.Chapters}, nil
}

func artPaths(r gen.ListArtOfTitlesRow) []string {
	var out []string
	for _, p := range []*string{r.PosterPath, r.FanartPath, r.ThumbPath, r.LogoPath, r.BannerPath, r.DiscArtPath} {
		if deref(p) != "" {
			out = append(out, *p)
		}
	}
	return out
}

// pictures fetches the artwork of a title, and of the show or album it is in.
func (k *Keeper) pictures(ctx context.Context, item uuid.UUID) error {
	if k.s.art == nil {
		return nil
	}
	rows, err := k.s.q.ListArtOfTitles(ctx, []uuid.UUID{item})
	if err != nil {
		return err
	}
	for _, r := range rows {
		for _, path := range artPaths(r) {
			if err := k.s.art.Ensure(ctx, path); errors.Is(err, link.ErrNotConnected) {
				return err
			}
		}
	}
	return nil
}

// pictured are the titles whose artwork has to stay, also when nobody looks at it.
func (k *Keeper) pictured(ctx context.Context) (map[uuid.UUID]bool, error) {
	titles, err := k.s.q.ListOutpostTitles(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(titles))
	for i, t := range titles {
		ids[i] = t.ItemID
	}
	rows, err := k.s.q.ListArtOfTitles(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID]bool{}
	for _, r := range rows {
		out[r.ID] = true
	}
	return out, nil
}

// writeFile replaces a small file as a whole, and makes sure that it is on the disk.
func writeFile(path string, b []byte) error {
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// syncDir makes sure that the names in a folder are on the disk, where the system can.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// token2 allows the short names that languages and sources of subtitles have.
func token2(s string) bool { return s != "" && len(s) <= 32 && token(s) == s }
