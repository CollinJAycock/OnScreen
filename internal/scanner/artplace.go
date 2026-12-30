package scanner

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// Where the pictures of films, shows and seasons go. A title that has a folder to
// itself has them there as poster.jpg and fanart.jpg, which Kodi and others read as
// well. In a folder with others that would be one picture for all of them: there, a
// title's id is in the name.

// artPlace is where a title's pictures go.
type artPlace struct {
	dir string
	own bool // the title has the folder to itself
	// alike is the path of a film's file without the extension. In a folder with
	// other films, a picture that is named like it can only be this one's:
	// "Film (2020)-poster.jpg", as Kodi, Jellyfin and Emby have it.
	alike string
}

func (p artPlace) ok() bool { return p.dir != "" && p.dir != "." }

// Kinds of pictures, as their files are called.
const (
	posterKind = "poster"
	fanartKind = "fanart"
)

// folderTitles is the part of the media service that says who else is in a folder.
type folderTitles interface {
	ListTitlesInFolder(ctx context.Context, libraryID uuid.UUID, folder string) ([]media.FolderTitle, error)
}

var _ folderTitles = (*media.Service)(nil)

type folderMemoKey struct{}

// withFolderMemo has othersIn ask only once about each folder. It is for looking many
// titles up while no files are added: one folder can have thousands of them.
func withFolderMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, folderMemoKey{}, &sync.Map{})
}

// othersIn returns the other films, shows and books that have files below a folder. ok
// is false if that isn't known.
func (e *Enricher) othersIn(ctx context.Context, item *media.Item, dir string) (others []media.FolderTitle, ok bool) {
	titles, wired := e.updater.(folderTitles)
	if !wired {
		return nil, true
	}
	memo, _ := ctx.Value(folderMemoKey{}).(*sync.Map)
	var all []media.FolderTitle
	if memo != nil {
		if known, ok := memo.Load(dir); ok {
			all = known.([]media.FolderTitle)
		}
	}
	if all == nil {
		var err error
		if all, err = titles.ListTitlesInFolder(ctx, item.LibraryID, dir); err != nil {
			e.logger.WarnContext(ctx, "titles in a folder failed; naming the pictures by the item's id",
				"item_id", item.ID, "folder", dir, "err", err)
			return nil, false
		}
		if memo != nil {
			memo.Store(dir, all)
		}
	}
	for _, t := range all {
		if t.ID != item.ID {
			others = append(others, t)
		}
	}
	return others, true
}

// filmPlace is where a film's pictures go. titles are more names of it, from the
// metadata.
//
// The folder is the film's if no other one has a file there. Or if it is called like
// the film: what else is there is a trailer, or "Making of.mkv".
func (e *Enricher) filmPlace(ctx context.Context, item *media.Item, file *media.File, titles ...string) artPlace {
	path := file.FilePath
	place := artPlace{dir: filepath.Dir(path), alike: strings.TrimSuffix(path, filepath.Ext(path))}
	if !place.ok() || e.isScanRoot(place.dir) {
		return place
	}
	folder, folderYear := cleanTitle(StripFolderIDMarkers(filepath.Base(place.dir)))
	called := func(path, title string, original *string, year *int, more ...string) bool {
		fileTitle, fileYear, _ := parseMovieFilename(path)
		names := append([]string{fileTitle, title, derefStr(original)}, more...)
		return slices.ContainsFunc(names, func(name string) bool { return name != "" && media.SameTitle(name, folder) }) &&
			(folderYear == nil || fileYear == nil || sameYear(folderYear, fileYear) || sameYear(folderYear, year))
	}
	named := called(path, item.Title, item.OriginalTitle, item.Year, titles...)
	if named && folderYear != nil {
		place.own = true // no other film is called that
		return place
	}
	others, ok := e.othersIn(ctx, item, place.dir)
	place.own = ok && (len(others) == 0 ||
		named && !slices.ContainsFunc(others, func(o media.FolderTitle) bool { return called(o.FilePath, o.Title, o.OriginalTitle, o.Year) }))
	return place
}

func sameYear(a, b *int) bool { return a != nil && b != nil && *a == *b }

// showPlace is filmPlace for a show. It may have its folder to itself although others
// have files there, if it is the only one that the folder is named after.
func (e *Enricher) showPlace(ctx context.Context, item *media.Item, file *media.File, titles ...string) artPlace {
	place := artPlace{dir: showDirFromFile(file.FilePath)}
	if !place.ok() || e.isScanRoot(place.dir) {
		return place
	}
	folder := StripFolderIDMarkers(filepath.Base(place.dir))
	names := func(path, title string, original *string) []string {
		identity, _ := parseEpisodeIdentity(path)
		return []string{identity.showTitle, title, derefStr(original)}
	}
	own := append(names(file.FilePath, item.Title, item.OriginalTitle), titles...)
	if slices.ContainsFunc(own, func(name string) bool { return media.SameShow(name, folder) }) {
		place.own = true
		return place
	}
	others, ok := e.othersIn(ctx, item, place.dir)
	place.own = ok && (len(others) == 0 || media.NamedAfter(folder, own) &&
		!slices.ContainsFunc(others, func(o media.FolderTitle) bool {
			return media.NamedAfter(folder, names(o.FilePath, o.Title, o.OriginalTitle))
		}))
	return place
}

// mangaPlace is filmPlace for a comic. It has its folder to itself if no other one has
// a file there: a series is in one folder, and that is called like it.
func (e *Enricher) mangaPlace(ctx context.Context, item *media.Item, file *media.File) artPlace {
	place := artPlace{dir: filepath.Dir(file.FilePath)}
	if place.ok() && !e.isScanRoot(place.dir) {
		others, ok := e.othersIn(ctx, item, place.dir)
		place.own = ok && len(others) == 0
	}
	return place
}

// seasonNumberRE reads the number of a season's folder: "Season 02", "season.1 (1080p)".
var seasonNumberRE = regexp.MustCompile(`(?i)^s(?:eason)?[\s._-]*(\d{1,4})(?:\D|$)`)

// seasonPlace is where a season's poster goes: into its folder, if that is a season's
// folder with its number, and the show doesn't share it with another one. file is one of
// the season's own.
func (e *Enricher) seasonPlace(ctx context.Context, show, season *media.Item, file *media.File) artPlace {
	place := artPlace{dir: filepath.Dir(file.FilePath)}
	if !place.ok() || place.dir == showDirFromFile(file.FilePath) || season.Index == nil {
		return place // among the show's own pictures
	}
	name := strings.TrimSpace(filepath.Base(place.dir))
	number := -1
	if m := seasonNumberRE.FindStringSubmatch(name); m != nil {
		number, _ = strconv.Atoi(m[1])
	} else if specialsFolderRE.MatchString(name) {
		number = 0
	}
	place.own = number == *season.Index && e.showPlace(ctx, show, file).own
	return place
}

// savePicture downloads a poster or fanart to its place and returns the file's path. A
// file that is there already stays, unless it has to go (replace): it may be one that
// somebody has put there.
func (e *Enricher) savePicture(ctx context.Context, id uuid.UUID, place artPlace, kind, url string, replace bool) (string, error) {
	poster := kind == posterKind
	switch {
	case place.own && replace && poster:
		return e.artwork.ReplaceShowPoster(ctx, id, url, place.dir)
	case place.own && replace:
		return e.artwork.ReplaceShowFanart(ctx, id, url, place.dir)
	case place.own && poster:
		return e.artwork.DownloadPoster(ctx, id, url, place.dir)
	case place.own:
		return e.artwork.DownloadFanart(ctx, id, url, place.dir)
	case replace && poster:
		return e.artwork.ReplacePoster(ctx, id, url, place.dir)
	case replace:
		return e.artwork.ReplaceFanart(ctx, id, url, place.dir)
	}
	if there := e.pictureAlike(ctx, place, kind); there != "" {
		return there, nil
	}
	if poster {
		return e.artwork.DownloadArtistPoster(ctx, id, url, place.dir)
	}
	return e.artwork.DownloadArtistFanart(ctx, id, url, place.dir)
}

// pictureAlike returns the picture beside a film that is named like its file, or "".
func (e *Enricher) pictureAlike(ctx context.Context, place artPlace, kind string) string {
	files, ok := e.artwork.(ExtraArtDownloader)
	if !ok || place.alike == "" {
		return ""
	}
	for _, ext := range []string{".jpg", ".jpeg", ".png"} {
		if path := place.alike + "-" + kind + ext; files.ArtFileExists(ctx, path) {
			return path
		}
	}
	return ""
}

// takePictures downloads a title's poster and fanart, where the provider has them, and
// puts their paths into p. replace is for Fix Match: what is there is another title's.
//
// A poster that somebody has chosen stays, also then, as a title or a text does that
// somebody has edited. But a folder of its own still gets the right poster.jpg, which
// Kodi and others show.
func (e *Enricher) takePictures(ctx context.Context, p *media.UpdateItemMetadataParams, place artPlace, posterURL, fanartURL string, replace bool) {
	if e.artwork == nil || !place.ok() {
		return
	}
	for _, picture := range []struct {
		kind, url string
		path      **string
	}{{posterKind, posterURL, &p.PosterPath}, {fanartKind, fanartURL, &p.FanartPath}} {
		if picture.url == "" {
			continue
		}
		stays := picture.kind == posterKind && e.keepsPoster(ctx, p.ID, place, replace)
		if stays && !(replace && place.own) {
			continue
		}
		path, err := e.savePicture(ctx, p.ID, place, picture.kind, picture.url, replace)
		if err != nil {
			e.logger.WarnContext(ctx, "picture download failed", "item_id", p.ID, "kind", picture.kind, "err", err)
			continue
		}
		if !stays {
			e.setRelPath(picture.path, path)
		}
	}
}

// keepsPoster reports whether somebody has chosen the poster that a title has.
//
// One that was chosen in an older version doesn't say so. But what is downloaded for a
// film, a show or a season that has a folder to itself is its poster.jpg, so one with the
// item's id in the name is such a poster. Fix Match doesn't go by that: others can have
// been in the folder until now, and then it was downloaded for the wrong title.
func (e *Enricher) keepsPoster(ctx context.Context, id uuid.UUID, place artPlace, replace bool) bool {
	item, err := e.updater.GetItem(ctx, id)
	if err != nil || item == nil {
		return false
	}
	path := e.posterFile(ctx, item)
	return path != "" && (e.artwork.IsChosen(ctx, path) ||
		!replace && place.own && item.Type != "book" && path == filepath.Join(place.dir, id.String()+"-poster.jpg"))
}

// ownFile returns a file of an item, or of one below it, and else the one that is
// given. What is done for all seasons and episodes of a show starts with the file of one
// of them; the pictures, thumbnails and NFO files of the others lie beside theirs.
func (e *Enricher) ownFile(ctx context.Context, id uuid.UUID, given *media.File) *media.File {
	files, err := e.updater.GetFiles(ctx, id)
	if err == nil {
		if i := slices.IndexFunc(files, func(f media.File) bool { return f.Status == "active" }); i >= 0 {
			return &files[i]
		}
	}
	if file := e.findDescendantFile(ctx, id); file != nil {
		return file
	}
	return given
}
