package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/onscreen/onscreen/internal/mediastore"
)

// openNFO opens an .nfo sidecar found next to anchor (a media file, or a
// show's folder), unless it is a symbolic link resolving outside the library
// roots that hold anchor and outside LIBRARY_LINK_ROOTS
// (mediastore.OpenInLibrary). A planted movie.nfo → any XML the server can
// read would otherwise have its fields imported as the title's metadata,
// which every viewer of the library sees.
func (e *Enricher) openNFO(ctx context.Context, path, anchor string) (*os.File, error) {
	f, err := mediastore.OpenInLibrary(path, e.rootsHolding(anchor))
	if errors.Is(err, mediastore.ErrOutsideLibrary) {
		e.logger.WarnContext(ctx, "skipping an NFO that links outside the library", "path", path)
	}
	return f, err
}

// rootsHolding returns the library scan paths path lies in (by name; a
// path can be in more than one when libraries nest).
func (e *Enricher) rootsHolding(path string) []string {
	if e.scanPaths == nil {
		return nil
	}
	clean := filepath.Clean(path)
	var out []string
	for _, root := range e.scanPaths() {
		rel, err := filepath.Rel(filepath.Clean(root), clean)
		if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		out = append(out, root)
	}
	return out
}
