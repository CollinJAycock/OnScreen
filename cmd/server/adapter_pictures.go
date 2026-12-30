package main

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/scanner"
)

// filePictures has the scanner give an item the picture from its files, which
// it looks for in the folders of the item's library. Satisfies
// v1.ItemFilePictures.
type filePictures struct {
	libraries interface {
		Get(ctx context.Context, id uuid.UUID) (*library.Library, error)
	}
	scanner *scanner.Scanner
}

func (f filePictures) PosterFromFiles(ctx context.Context, item *media.Item) error {
	lib, err := f.libraries.Get(ctx, item.LibraryID)
	if err != nil {
		return fmt.Errorf("library of item %s: %w", item.ID, err)
	}
	return f.scanner.PosterFromFiles(ctx, item, lib.Paths)
}
