package v1

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/scanner"
)

// errSourceUnchecked is refuseReferenceContainer's refusal of an
// object-storage source it could not read to sniff: it wraps the read error.
// The caller must not hand ffmpeg a source it couldn't check, so it fails
// closed (503, retryable) rather than treating an unread object as media.
var errSourceUnchecked = errors.New("source could not be checked before playback")

// maxReferenceVerdicts bounds referenceVerdicts. A verdict is a few dozen
// bytes; past the bound the cache starts over rather than tracking age.
const maxReferenceVerdicts = 4096

// referenceVerdictKey identifies one version of an object-storage source: its
// file row, and the object's size and modtime when it was sniffed. An object
// replaced in place (real media swapped for a manifest) gets a new key, so it
// is sniffed again.
type referenceVerdictKey struct {
	fileID uuid.UUID
	size   int64
	mtime  int64 // UnixNano
}

// referenceVerdicts remembers whether an object-storage source sniffed as a
// playlist or reference document. Without it every Decision and Start made a
// full object GET per part on top of the HEAD; with it a repeat costs the
// HEAD only. The zero value is ready to use.
type referenceVerdicts struct {
	mu sync.Mutex
	m  map[referenceVerdictKey]bool
}

func (c *referenceVerdicts) get(k referenceVerdictKey) (ref, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ref, ok = c.m[k]
	return ref, ok
}

func (c *referenceVerdicts) put(k referenceVerdictKey, ref bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= maxReferenceVerdicts {
		c.m = make(map[referenceVerdictKey]bool)
	}
	c.m[k] = ref
}

// sniffObjectReference reports whether file's object in store is a playlist or
// reference document (mediastore.SniffReference), remembering the verdict per
// object version. A failed read is tried once more, then returned: the caller
// fails closed on it. mediastore.ErrNotFound is returned at once.
func (h *NativeTranscodeHandler) sniffObjectReference(ctx context.Context, store mediastore.Store, file *media.File) (bool, error) {
	ref, err := h.sniffObjectReferenceOnce(ctx, store, file)
	if err != nil && !errors.Is(err, mediastore.ErrNotFound) && ctx.Err() == nil {
		ref, err = h.sniffObjectReferenceOnce(ctx, store, file)
	}
	return ref, err
}

func (h *NativeTranscodeHandler) sniffObjectReferenceOnce(ctx context.Context, store mediastore.Store, file *media.File) (bool, error) {
	if mediastore.IsRemote(file.FilePath) {
		// Always: this also tells whether the linked server sends it now.
		return mediastore.SniffReference(ctx, store, file.FilePath)
	}
	before, err := mediastore.StatFile(ctx, store, file.FilePath)
	if err != nil {
		return false, err
	}
	key := referenceVerdictKey{fileID: file.ID, size: before.Size, mtime: before.ModTime.UnixNano()}
	if ref, ok := h.refVerdicts.get(key); ok {
		return ref, nil
	}
	ref, err := mediastore.SniffReference(ctx, store, file.FilePath)
	if err != nil {
		return false, err
	}
	// Remember the verdict only for the version that was read: an object
	// replaced between the HEAD and the GET is judged again next time.
	if after, err := mediastore.StatFile(ctx, store, file.FilePath); err == nil &&
		after.Size == before.Size && after.ModTime.Equal(before.ModTime) {
		h.refVerdicts.put(key, ref)
	}
	return ref, nil
}

// failSourceCheck writes the response for a source refuseReferenceContainer
// (or lazyReprobe, which runs it) refused: 415 for a playlist or reference
// container, 422 SOURCE_MISSING for an object that is gone, and a retryable
// 503 for one that could not be read to check.
func (h *NativeTranscodeHandler) failSourceCheck(w http.ResponseWriter, r *http.Request, file *media.File, err error) {
	ctx := r.Context()
	if mediastore.IsRemote(file.FilePath) && !errors.Is(err, scanner.ErrUnsafeContainer) {
		failRemote(w, r, h.logger, file, err)
		return
	}
	switch {
	case errors.Is(err, scanner.ErrUnsafeContainer):
		h.logger.WarnContext(ctx, "transcode: refusing playlist/reference container",
			"file_id", file.ID, "path", file.FilePath)
		respond.Fail(w, r, http.StatusUnsupportedMediaType, "UNSUPPORTED_CONTAINER", "error.playback.unsupportedContainer", nil)
	case errors.Is(err, mediastore.ErrNotFound):
		h.logger.WarnContext(ctx, "transcode: source object missing",
			"file_id", file.ID, "path", file.FilePath, "err", err)
		respond.Fail(w, r, http.StatusUnprocessableEntity, "SOURCE_MISSING", "error.playback.sourceMissing", nil)
	default:
		h.logger.WarnContext(ctx, "transcode: source could not be checked for a playlist/reference container; refusing",
			"file_id", file.ID, "path", file.FilePath, "err", err)
		respond.ServiceUnavailable(w, r, "")
	}
}

// uncheckedSource wraps a sniff read error as errSourceUnchecked, keeping
// mediastore.ErrNotFound visible to errors.Is.
func uncheckedSource(err error) error {
	return fmt.Errorf("%w: %w", errSourceUnchecked, err)
}
