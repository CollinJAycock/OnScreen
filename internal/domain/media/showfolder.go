package media

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"golang.org/x/text/transform"
)

// A show is looked up by its title, and if that fails by its folder: Fix Match or
// TMDB has given it another title than its folder and its files have. But a
// folder can hold several shows, "incoming" as well as "Star Trek".

// ShowFiles is a show with files of its episodes, the oldest first.
type ShowFiles struct {
	ID            uuid.UUID
	Title         string
	OriginalTitle *string
	FilePaths     []string
	EpisodeIDs    []uuid.UUID // the episode that each is on; only ListShowFiles has them
}

// Titles are the show's title and original title.
func (s *ShowFiles) Titles() []string {
	if s.OriginalTitle == nil || *s.OriginalTitle == "" {
		return []string{s.Title}
	}
	return []string{s.Title, *s.OriginalTitle}
}

// findShowByFolder finds the show of a new episode by its folder.
func (s *Service) findShowByFolder(ctx context.Context, p CreateItemParams) *Item {
	shows, err := s.rw.ListShowsInFolder(ctx, p.LibraryID, p.FolderPath)
	if err != nil {
		return nil
	}
	show := scanCacheFrom(ctx).showInFolder(shows, p)
	if show == nil {
		return nil
	}
	item, err := s.liveItem(ctx, show.ID)
	if err != nil {
		return nil
	}
	return item
}

// showInFolder picks the show that p's file belongs to from those that have files
// in its folder: one of that name, or with files of that name there, or else the
// one that the folder is named after. In the folder of a season any will do, as there is no
// other show around then; a file that lies in the folder itself may be of
// another one.
func (c *ScanCache) showInFolder(shows []ShowFiles, p CreateItemParams) *ShowFiles {
	if c == nil || c.FileTitle == nil { // nothing is known of the names
		if len(shows) == 0 {
			return nil
		}
		return &shows[0]
	}
	folder := filepath.Base(filepath.Clean(p.FolderPath))
	var named, first *ShowFiles
	for i := range shows {
		show := &shows[i]
		var names []string
		own := false
		for _, path := range show.FilePaths {
			if c.isMisfiled(path) {
				continue
			}
			own = true
			if name, _ := c.FileTitle("show", path); name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		if !own {
			continue
		}
		names = append(names, show.Titles()...)
		if slices.ContainsFunc(names, func(name string) bool { return SameShow(name, p.Title) }) {
			return show
		}
		if named == nil && NamedAfter(folder, names) && !IsSpinOff(p.Title, names) {
			named = show
		}
		if first == nil {
			first = show
		}
	}
	if named != nil || p.FolderShared {
		return named
	}
	return first
}

// ShowKey is what SameShow compares: "" for a name without letters and digits.
func ShowKey(name string) string { return strings.Join(showWords(name), " ") }

// SameShow reports whether two names are the same show's. A country, a year or a
// version at the end makes no difference: "The Office" and "The Office US", or
// "One Piece" and "One Piece (Dub)", can be the names of files in one folder.
func SameShow(a, b string) bool {
	key := ShowKey(a)
	return key != "" && key == ShowKey(b)
}

// IsSpinOff reports whether a name is one of the others with something added:
// "Star Trek The Next Generation" isn't "Star Trek".
func IsSpinOff(name string, of []string) bool {
	words := showWords(name)
	return slices.ContainsFunc(of, func(o string) bool {
		base := showWords(o)
		return len(base) > 0 && len(words) > len(base) && slices.Equal(words[:len(base)], base)
	})
}

// NamedAfter reports whether a folder is named after a show that has one of these
// names, perhaps with something around it: "[Group] Mushishi [BD 1080p]".
func NamedAfter(folder string, names []string) bool {
	words := nameWords(folder)
	return slices.ContainsFunc(names, func(name string) bool {
		show := showWords(name)
		for i := 0; len(show) > 0 && i+len(show) <= len(words); i++ {
			if slices.Equal(words[i:i+len(show)], show) {
				return true
			}
		}
		return false
	})
}

// showWords are the words that tell a show's name from another: without an
// article in front, and a country, a year or a version at the end.
func showWords(name string) []string {
	words := nameWords(name)
	if len(words) > 1 && (words[0] == "the" || words[0] == "a" || words[0] == "an") {
		words = words[1:]
	}
	for len(words) > 1 && isShowQualifier(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	return words
}

func isShowQualifier(word string) bool {
	switch word {
	case "us", "uk", "gb", "au", "nz", "ca",
		"dub", "dubbed", "sub", "subbed", "dual", "audio", "multi",
		"english", "french", "german", "italian", "japanese", "spanish",
		"uncut", "uncensored", "unrated", "extended", "remastered",
		"hd", "uhd", "4k", "bd", "bluray", "dvd":
		return true
	}
	return len(word) == 4 && (strings.HasPrefix(word, "19") || strings.HasPrefix(word, "20")) &&
		strings.Trim(word, "0123456789") == ""
}

// nameWords splits a name into its words, without case, accents and punctuation.
func nameWords(name string) []string {
	if folded, _, err := transform.String(newDiacriticStripper(), name); err == nil {
		name = folded
	}
	name = strings.NewReplacer("'", "", "’", "", "&amp;", " and ", "&", " and ").Replace(strings.ToLower(name))
	return strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
