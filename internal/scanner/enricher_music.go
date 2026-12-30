package scanner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
)

// TheAudioDB may only be asked 30 times a minute. A scan of some thousand albums can't wait
// for that, so it looks up what it can without waiting, which does for an album that has just
// been added. A scheduled task goes through the rest (LookUpMusic).

const (
	// musicRetryAfter is how long an answer about an album or artist counts, also one
	// that has nothing. An error isn't an answer.
	musicRetryAfter = 30 * 24 * time.Hour
	// musicTryAgain is how long a scan leaves an album or artist alone that it couldn't
	// ask about. Its other tracks would do so at once.
	musicTryAgain = time.Minute
	// archivePause is how long Cover Art Archive isn't asked after an error. Each album
	// would have to wait for that.
	archivePause = time.Minute
)

// MusicStore is the part of the media service that knows what was looked up when.
type MusicStore interface {
	ListMusicToLookUp(ctx context.Context, limit int32, retryAfter time.Duration) (ids []uuid.UUID, all int, err error)
	GetEnrichAttemptedAt(ctx context.Context, id uuid.UUID) (*time.Time, error)
	TouchEnrichAttempt(ctx context.Context, id uuid.UUID) error
	ForgetEnrichAttempt(ctx context.Context, id uuid.UUID) error
}

var _ MusicStore = (*media.Service)(nil)

func isMusic(item *media.Item) bool {
	return item.Type == "artist" || item.Type == "album" || item.Type == "track"
}

func (e *Enricher) musicAgent() metadata.MusicAgent {
	if e.musicAgentFn == nil {
		return nil
	}
	return e.musicAgentFn()
}

// musicAttempt is one that got no answer. It failed if it wasn't just that the provider
// couldn't be asked.
type musicAttempt struct {
	at     time.Time
	failed bool
}

// lookUp asks about an album or artist, and keeps when that was answered.
func (e *Enricher) lookUp(ctx context.Context, agent metadata.MusicAgent, item *media.Item, artDir string) error {
	var err error
	if item.Type == "album" {
		err = e.enrichAlbum(ctx, agent, item, artDir)
	} else {
		err = e.enrichArtist(ctx, agent, item, artDir)
	}
	if err != nil {
		e.musicTried.Store(item.ID, musicAttempt{time.Now(), !errors.Is(err, metadata.ErrBusy)})
		return err
	}
	e.keyRefused.Store(false)
	e.musicAnswered.Store(item.ID, time.Now())
	e.musicTried.Delete(item.ID)
	if store, ok := e.updater.(MusicStore); ok {
		if err := store.TouchEnrichAttempt(ctx, item.ID); err != nil {
			e.logger.WarnContext(ctx, "keep that an album or artist was looked up failed", "item_id", item.ID, "err", err)
		}
	}
	return nil
}

// lastAnswer is when an album or artist was last looked up; nil if it wasn't yet.
func (e *Enricher) lastAnswer(ctx context.Context, item *media.Item) *time.Time {
	if at, ok := e.musicAnswered.Load(item.ID); ok {
		at := at.(time.Time)
		return &at
	}
	if store, ok := e.updater.(MusicStore); ok {
		if at, err := store.GetEnrichAttemptedAt(ctx, item.ID); err == nil && at != nil {
			e.musicAnswered.Store(item.ID, *at)
			return at
		}
	}
	return nil
}

// musicAsked reports whether the last answer about an album or artist still counts.
func (e *Enricher) musicAsked(ctx context.Context, item *media.Item) bool {
	at := e.lastAnswer(ctx, item)
	return at != nil && time.Since(*at) < musicRetryAfter
}

func (e *Enricher) triedJustNow(item *media.Item) bool {
	tried, ok := e.musicTried.Load(item.ID)
	return ok && time.Since(tried.(musicAttempt).at) < musicTryAgain
}

// Forget has an album or artist looked up again: it has lost the picture it got
// (replaceLostArt), or had that of another one (giveOwnMetadata).
func (e *Enricher) Forget(ctx context.Context, item *media.Item) {
	if !isMusic(item) {
		return
	}
	e.musicAnswered.Delete(item.ID)
	e.musicTried.Delete(item.ID)
	e.musicPlugged.Delete(item.ID)
	if store, ok := e.updater.(MusicStore); ok {
		if err := store.ForgetEnrichAttempt(ctx, item.ID); err != nil {
			e.logger.WarnContext(ctx, "have an album or artist looked up again failed", "item_id", item.ID, "err", err)
		}
	}
}

// reread is item as it is now, if the answer about it can have been a while in coming.
func (e *Enricher) reread(ctx context.Context, item *media.Item) *media.Item {
	if metadata.HasPatience(ctx) {
		if now, err := e.updater.GetItem(ctx, item.ID); err == nil && now != nil {
			return now
		}
	}
	return item
}

// mayReplaceCover reports whether a cover that was found goes in the place of the one that an
// album has. That is so the first time, when it is the one from its files. After that, somebody
// can have chosen it: one that doesn't say so is from an older version, or from another program.
func (e *Enricher) mayReplaceCover(ctx context.Context, album *media.Item) bool {
	return album.PosterPath == nil || (shouldForceReenrich(ctx) || e.lastAnswer(ctx, album) == nil) && !e.hasChosenPoster(ctx, album)
}

// archivedCover asks Cover Art Archive for an album's cover, by its MusicBrainz IDs. "" if it
// has none.
func (e *Enricher) archivedCover(ctx context.Context, album *media.Item) (string, error) {
	release, group := derefUUID(album.MusicBrainzReleaseID), derefUUID(album.MusicBrainzReleaseGroupID)
	if e.caaFn == nil || release == uuid.Nil && group == uuid.Nil {
		return "", nil
	}
	archive := e.caaFn()
	if archive == nil {
		return "", nil
	}
	if time.Now().Unix() < e.archiveAway.Load() {
		return "", errPictureLater
	}
	cover, err := archive.FrontCoverURL(ctx, release, group)
	if err != nil {
		if ctx.Err() == nil {
			e.archiveAway.Store(time.Now().Add(archivePause).Unix())
			e.logger.WarnContext(ctx, "Cover Art Archive didn't answer", "err", err)
		}
		return "", errPictureLater
	}
	if cover != "" {
		e.logger.InfoContext(ctx, "album cover from CAA fallback",
			"item_id", album.ID, "title", album.Title, "release_id", release, "release_group_id", group)
	}
	return cover, nil
}

// errPictureLater is for a picture that couldn't be loaded, but may be there another time.
var errPictureLater = errors.New("the picture isn't there right now")

// laterPicture is errPictureLater if a download that failed with err can work another time. One
// that its server refuses, or that can't be stored, can't.
func laterPicture(err error) error {
	var (
		status  *artwork.DownloadHTTPError
		request *url.Error
	)
	switch {
	case errors.As(err, &status) && (status.StatusCode == http.StatusTooManyRequests || status.StatusCode >= 500),
		errors.As(err, &request), errors.Is(err, io.ErrUnexpectedEOF):
		return fmt.Errorf("%w: %w", errPictureLater, err)
	}
	return nil
}

// logMusicError logs that music couldn't be looked up. It is no news that some of it has to
// wait for LookUpMusic, and a refused key is the same for all.
func (e *Enricher) logMusicError(ctx context.Context, msg string, err error, args ...any) {
	switch {
	case err == nil, errors.Is(err, metadata.ErrBusy), errors.Is(err, errPictureLater):
	case errors.Is(err, metadata.ErrKeyRefused):
		if !e.keyRefused.Swap(true) {
			e.logger.ErrorContext(ctx, "TheAudioDB refuses the key that comes with this version of OnScreen, "+
				"so artists and albums get no pictures and descriptions from there. A newer version may have the current key")
		}
	default:
		e.logger.WarnContext(ctx, msg, append(args, "err", err)...)
	}
}

const (
	// musicRunTime is how long one run of LookUpMusic asks, and maxMusicLookups how many
	// albums and artists it can ask about, which is more than it has time for.
	musicRunTime    = 25 * time.Minute
	maxMusicLookups = 1000
	// maxMusicFailures is how many in a row can fail before the rest is left to the next run.
	maxMusicFailures = 3
)

// LookUpMusic looks up the albums and artists that lack a picture or description, one by one,
// at the pace that TheAudioDB allows. It returns a line about what it did.
func (e *Enricher) LookUpMusic(ctx context.Context) (string, error) {
	store, ok := e.updater.(MusicStore)
	agent := e.musicAgent()
	if !ok || agent == nil {
		return "there is nobody to ask", nil
	}
	ids, all, err := store.ListMusicToLookUp(ctx, maxMusicLookups, musicRetryAfter)
	if err != nil {
		return "", err
	}
	// The ones that failed before must not keep the others from their turn.
	failed := func(id uuid.UUID) bool {
		tried, ok := e.musicTried.Load(id)
		return ok && tried.(musicAttempt).failed
	}
	ids = append(slices.DeleteFunc(slices.Clone(ids), failed),
		slices.DeleteFunc(ids, func(id uuid.UUID) bool { return !failed(id) })...)

	ctx = metadata.WithPatience(ctx)
	until := time.Now().Add(musicRunTime)
	var asked, news, failures, inARow int
	stopped := ""
	for _, id := range ids {
		if !time.Now().Before(until) {
			break
		}
		changed, err := e.lookUpByID(ctx, agent, id)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err == nil {
			asked, inARow = asked+1, 0
			if changed {
				news++
			}
			continue
		}
		failures++
		if errors.Is(err, errPictureLater) {
			inARow = 0 // TheAudioDB has answered
			continue
		}
		if inARow++; inARow == maxMusicFailures || errors.Is(err, metadata.ErrKeyRefused) {
			e.logMusicError(ctx, "looking up albums and artists stopped", err)
			stopped = "; stopped: " + err.Error()
			break
		}
	}
	return fmt.Sprintf("looked_up=%d new=%d failed=%d left=%d", asked, news, failures, all-asked) + stopped, nil
}

// lookUpByID looks one album or artist up, and reports whether it has a picture or description
// now that it didn't have before.
func (e *Enricher) lookUpByID(ctx context.Context, agent metadata.MusicAgent, id uuid.UUID) (changed bool, err error) {
	before, err := e.updater.GetItem(ctx, id)
	if errors.Is(err, media.ErrNotFound) {
		return false, nil // it was deleted or merged meanwhile
	} else if err != nil {
		return false, err
	}
	dir := ""
	if file := e.findDescendantFile(ctx, id); file != nil {
		if dir = filepath.Dir(file.FilePath); before.Type == "artist" {
			dir = e.artistDirFromTrack(file.FilePath)
		}
	}
	if err := e.lookUp(ctx, agent, before, dir); err != nil {
		return false, err
	}
	after, err := e.updater.GetItem(ctx, id)
	return err == nil && (before.PosterPath == nil && after.PosterPath != nil || before.Summary == nil && after.Summary != nil), nil
}
