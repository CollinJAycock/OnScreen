package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
)

// chosenPoster is a title that has a poster and a backdrop from the provider at first. Then an admin chooses
// another poster.
type chosenPoster struct {
	*artLibrary
	item   uuid.UUID
	own    string // its folder, if it has that to itself
	poster string // the provider's
}

// chosenTitles are the kinds of titles that the provider knows, each in its place.
var chosenTitles = map[string]func(l *artLibrary) chosenPoster{
	"a film": func(l *artLibrary) chosenPoster {
		return chosenPoster{l, l.add("movie", "Alpha", 1, nil, "Alpha (2020)/Alpha (2020).mkv"), "Alpha (2020)", "Alpha poster"}
	},
	"a film among others": func(l *artLibrary) chosenPoster {
		l.add("movie", "Bravo", 2, nil, "Films/Bravo (2020).mkv")
		return chosenPoster{l, l.add("movie", "Alpha", 1, nil, "Films/Alpha (2020).mkv"), "", "Alpha poster"}
	},
	"a film among others, with a picture beside it": func(l *artLibrary) chosenPoster {
		l.add("movie", "Bravo", 2, nil, "Films/Bravo (2020).mkv")
		l.share("poster", "Films/Alpha (2020)-poster.jpg", "beside it")
		return chosenPoster{l, l.add("movie", "Alpha", 1, nil, "Films/Alpha (2020).mkv"), "", "beside it"}
	},
	"a show": func(l *artLibrary) chosenPoster {
		show, _ := l.show("Show", 1, map[int]string{1: "Show/Season 01/Show - S01E01.mkv"})
		return chosenPoster{l, show, "Show", "Show poster"}
	},
	"a season": func(l *artLibrary) chosenPoster {
		_, seasons := l.show("Show", 1, map[int]string{1: "Show/Season 01/Show - S01E01.mkv"})
		return chosenPoster{l, seasons[1], "Show/Season 01", "Show 1 poster"}
	},
	"a comic": func(l *artLibrary) chosenPoster {
		return chosenPoster{l, l.add("book", "Naruto", 0, nil, "Naruto/Naruto.cbz"), "Naruto", "Naruto cover"}
	},
	"a comic among others": func(l *artLibrary) chosenPoster {
		l.add("book", "One Piece", 0, nil, "Comics/One Piece.cbz")
		return chosenPoster{l, l.add("book", "Naruto", 0, nil, "Comics/Naruto.cbz"), "", "Naruto cover"}
	},
}

func newChosenPoster(t *testing.T, kind string) chosenPoster {
	l := newArtLibrary(t)
	c := chosenTitles[kind](l)
	if c.items[c.item].Type == "book" {
		l.e.SetAniListFn(func() AniListAgent { return mangaOnly{} })
		l.e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return mangaLibrary{} })
	}
	c.refresh()
	c.want("at first", c.item, "poster", c.poster)
	return c
}

// refresh is "Refresh metadata" for the title at the top, as in the apps.
func (c chosenPoster) refresh() {
	c.t.Helper()
	top := c.items[c.item]
	for top.ParentID != nil {
		top = c.items[*top.ParentID]
	}
	if err := c.e.EnrichItem(context.Background(), top.ID); err != nil {
		c.t.Fatal(err)
	}
}

// choose sets a poster by hand, and returns what is in its file. older is for one of a version that doesn't say
// so in the file.
func (c chosenPoster) choose(older bool) string {
	c.t.Helper()
	picture := coloured(c.t, "blue", 90)
	if err := c.e.ChooseItemPoster(context.Background(), c.item, picture); err != nil {
		c.t.Fatal(err)
	}
	path := filepath.Join(c.root, filepath.FromSlash(*c.items[c.item].PosterPath))
	if older {
		if err := os.WriteFile(path, picture, 0o644); err != nil {
			c.t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		c.t.Fatal(err)
	}
	if artwork.IsChosen(data) == older {
		c.t.Fatal("the picture says whether it was chosen: ", !older)
	}
	return string(data)
}

func TestChosenPoster_Refresh(t *testing.T) {
	for kind := range chosenTitles {
		for _, older := range []bool{false, true} {
			t.Run(kind+map[bool]string{false: "", true: ", chosen in an older version"}[older], func(t *testing.T) {
				c := newChosenPoster(t, kind)
				chosen := c.choose(older)
				if older && c.own == "" || older && c.items[c.item].Type == "book" {
					return // it can't be told from one that was looked up
				}
				c.want("chosen", c.item, "poster", chosen)

				// The rest is looked up again.
				item := c.items[c.item]
				if item.FanartPath != nil {
					if err := os.Remove(filepath.Join(c.root, filepath.FromSlash(*item.FanartPath))); err != nil {
						t.Fatal(err)
					}
				}
				if c.own != "" { // which isn't loaded any more
					if err := os.Remove(filepath.Join(c.root, c.own, "poster.jpg")); err != nil {
						t.Fatal(err)
					}
				}
				old := "an old text"
				item.Summary = &old
				c.items[c.item] = item
				for range 2 {
					c.refresh()
					c.want("refreshed", c.item, "poster", chosen)
				}
				now := c.items[c.item]
				if now.Summary != nil && *now.Summary == old {
					t.Error("it has the old text")
				}
				if now.FanartPath != nil {
					if _, err := os.Stat(filepath.Join(c.root, filepath.FromSlash(*now.FanartPath))); err != nil {
						t.Errorf("the backdrop wasn't loaded again: %v", err)
					}
				}

				if _, err := os.Stat(filepath.Join(c.root, c.own, "poster.jpg")); c.own != "" && err == nil {
					t.Error("the other poster was loaded again")
				}

				// If its file is gone, there is nothing to keep.
				if err := os.Remove(filepath.Join(c.root, filepath.FromSlash(*now.PosterPath))); err != nil {
					t.Fatal(err)
				}
				c.refresh()
				c.want("without the file", c.item, "poster", c.poster)
			})
		}
	}
}

// A scan looks a title up as long as it has no ID, or no backdrop. That is no reason to take the poster either.
func TestChosenPoster_BeforeTheFirstMatch(t *testing.T) {
	l := newArtLibrary(t)
	film := l.add("movie", "Alpha", 0, nil, "Alpha (2020)/Alpha (2020).mkv")
	c := chosenPoster{l, film, "Alpha (2020)", "Alpha poster"}
	chosen := c.choose(false)
	l.provider.titles[1] = "Alpha"
	l.enrich(film, "Alpha (2020)/Alpha (2020).mkv")
	c.want("matched", film, "poster", chosen)
	c.want("matched", film, "fanart", "Alpha fanart")
	if id := l.items[film].TMDBID; id == nil || *id != 1 {
		t.Errorf("it has the ID %v", id)
	}
}

// Fix Match says that a title is another one. A chosen poster stays, as an edited title does, and all else is
// the new title's. That goes for the poster.jpg in its folder as well: Kodi shows that.
func TestChosenPoster_FixMatch(t *testing.T) {
	for _, kind := range []string{"a film", "a film among others", "a show"} {
		for _, older := range []bool{false, true} {
			t.Run(kind+map[bool]string{false: "", true: ", chosen in an older version"}[older], func(t *testing.T) {
				c := newChosenPoster(t, kind)
				want := c.choose(older)
				if older {
					want = "Zulu poster" // it can be one that was downloaded for the wrong title
				}
				c.provider.titles[9] = "Zulu"
				if err := c.e.MatchItem(context.Background(), c.item, 9); err != nil {
					t.Fatal(err)
				}
				c.want("matched anew", c.item, "poster", want)
				c.want("matched anew", c.item, "fanart", "Zulu fanart")
				if title := c.items[c.item].Title; title != "Zulu" {
					t.Errorf("it is called %q", title)
				}
				if c.own != "" {
					if data, err := os.ReadFile(filepath.Join(c.root, c.own, "poster.jpg")); err != nil || string(data) != "Zulu poster" {
						t.Errorf("the poster.jpg in its folder is %q, %v", data, err)
					}
				}
			})
		}
	}
}

// Without the poster's file, or if the item can't be read, the provider's is taken.
func TestKeepsPoster(t *testing.T) {
	c := newChosenPoster(t, "a film")
	place := artPlace{dir: filepath.Join(c.root, "Alpha (2020)"), own: true}
	keeps := func() bool { return c.e.keepsPoster(context.Background(), c.item, place, false) }
	if keeps() {
		t.Error("the provider's poster passes for a chosen one")
	}
	c.choose(true)
	if !keeps() {
		t.Error("one from an older version doesn't stay")
	}
	for name, other := range map[string]artPlace{"in a folder with others": {dir: place.dir}, "in another folder": {dir: c.root, own: true}} {
		if c.e.keepsPoster(context.Background(), c.item, other, false) {
			t.Errorf("one %s passes for a chosen one", name)
		}
	}
	delete(c.items, c.item)
	if keeps() {
		t.Error("the title isn't there any more")
	}
}
