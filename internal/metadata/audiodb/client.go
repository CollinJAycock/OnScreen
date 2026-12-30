// Package audiodb implements the metadata.MusicAgent interface using
// TheAudioDB free API (https://www.theaudiodb.com). Nobody needs a key of
// their own for the free tier: it has one for all.
package audiodb

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/safehttp"
)

const (
	// freeKey is the key of the free tier. It can change: it was "2" before, which is
	// refused now. https://www.theaudiodb.com/free_music_api names the current one,
	// and the limit.
	freeKey = "123"

	baseURL = "https://www.theaudiodb.com/api/v1/json/" + freeKey
)

// The free tier allows 30 requests a minute. These are a few less, as they don't all take the
// same time to get there. A caller with patience leaves some of them to the others: a scan
// gets a cover at once, also while a long task is running.
const (
	perMinute        = 28
	perMinutePatient = 22
)

// How long nothing is sent after a request that failed: until the limit's next minute, until
// the service may be there again, and until somebody may have looked into it.
const (
	limitPause = 65 * time.Second
	awayPause  = time.Minute
	keyPause   = 12 * time.Hour
)

// Client queries TheAudioDB's free public API.
type Client struct {
	http *http.Client

	mu      sync.Mutex
	sent    []time.Time // when the requests of the last minute were sent
	paused  time.Time   // until when nothing is sent
	refused bool        // that is so because of the key
}

// New returns a TheAudioDB client. The underlying HTTP client is
// wrapped in safehttp so dial-time connections to private / loopback /
// link-local addresses are refused, the same posture every other
// public-API client uses.
func New() *Client {
	return &Client{
		http: safehttp.NewClient(safehttp.DialPolicy{}, 10*time.Second),
	}
}

// SearchArtist implements metadata.MusicAgent.
func (c *Client) SearchArtist(ctx context.Context, name string) (*metadata.ArtistResult, error) {
	var resp struct {
		Artists []struct {
			Name        string `json:"strArtist"`
			Thumb       string `json:"strArtistThumb"`
			Fanart      string `json:"strArtistFanart"`
			Biography   string `json:"strBiography"`
			BiographyEN string `json:"strBiographyEN"` // the former name
		} `json:"artists"`
	}
	if err := c.get(ctx, "/search.php?s="+url.QueryEscape(name), &resp); err != nil {
		return nil, err
	}
	if len(resp.Artists) == 0 {
		return nil, nil
	}
	a := resp.Artists[0]
	return &metadata.ArtistResult{
		Name:      a.Name,
		ThumbURL:  a.Thumb,
		FanartURL: a.Fanart,
		Biography: strings.TrimSpace(cmp.Or(a.Biography, a.BiographyEN)),
	}, nil
}

// SearchAlbums implements metadata.MusicAgent.
func (c *Client) SearchAlbums(ctx context.Context, artistName, albumName string) ([]metadata.AlbumResult, error) {
	q := "/searchalbum.php?s=" + url.QueryEscape(artistName) + "&a=" + url.QueryEscape(albumName)
	var resp struct {
		Albums []struct {
			Name          string `json:"strAlbum"`
			Thumb         string `json:"strAlbumThumb"`
			Description   string `json:"strDescription"`
			DescriptionEN string `json:"strDescriptionEN"` // the former name
			Year          string `json:"intYearReleased"`
			Genre         string `json:"strGenre"`
			// The release group, not a release.
			MusicBrainzID string `json:"strMusicBrainzID"`
		} `json:"album"`
	}
	if err := c.get(ctx, q, &resp); err != nil {
		return nil, err
	}
	var albums []metadata.AlbumResult
	for _, a := range resp.Albums {
		year, _ := strconv.Atoi(strings.TrimSpace(a.Year))
		group, _ := uuid.Parse(strings.TrimSpace(a.MusicBrainzID))
		var genres []string
		if g := strings.TrimSpace(a.Genre); g != "" {
			genres = []string{g}
		}
		albums = append(albums, metadata.AlbumResult{
			Name:           a.Name,
			ThumbURL:       a.Thumb,
			Description:    strings.TrimSpace(cmp.Or(a.Description, a.DescriptionEN)),
			Year:           year,
			Genres:         genres,
			ReleaseGroupID: group,
		})
	}
	return albums, nil
}

// get asks the service when it may be asked. A caller without patience gets ErrBusy at any
// other time.
func (c *Client) get(ctx context.Context, path string, dst any) error {
	patient, limit := metadata.HasPatience(ctx), perMinute
	if patient {
		limit = perMinutePatient
	}
	const tries = 3
	for try := 1; ; {
		wait, err := c.takeTurn(limit)
		if err != nil {
			return err
		}
		if wait > 0 {
			if !patient {
				return metadata.ErrBusy
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		err = c.fetch(ctx, path, dst)
		// Another server at this address can have used up the limit. After the pause, it
		// is this request's turn again.
		if !errors.Is(err, metadata.ErrBusy) || !patient || try == tries {
			return err
		}
		try++
	}
}

// takeTurn returns 0 if a request may be sent now, which counts it, or else how long to wait
// before asking again.
func (c *Client) takeTurn(limit int) (time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if rest := c.paused.Sub(now); rest > 0 {
		if c.refused {
			return 0, fmt.Errorf("audiodb: %w", metadata.ErrKeyRefused)
		}
		return rest, nil
	}
	c.sent = slices.DeleteFunc(c.sent, func(at time.Time) bool { return now.Sub(at) >= time.Minute })
	if over := len(c.sent) - limit; over >= 0 {
		return time.Minute - now.Sub(c.sent[over]), nil
	}
	c.sent = append(c.sent, now)
	return 0, nil
}

// pause has nothing sent for a while, and returns the reason.
func (c *Client) pause(d time.Duration, reason error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paused, c.refused = time.Now().Add(d), errors.Is(reason, metadata.ErrKeyRefused)
	return reason
}

func (c *Client) fetch(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return c.pause(awayPause, fmt.Errorf("audiodb: %w", err))
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusTooManyRequests:
		return c.pause(limitPause, metadata.ErrBusy)
	case resp.StatusCode == http.StatusNotFound && refusesKey(resp.Body):
		return c.pause(keyPause, fmt.Errorf("audiodb: %w", metadata.ErrKeyRefused))
	default:
		return c.pause(awayPause, fmt.Errorf("audiodb: HTTP %d", resp.StatusCode))
	}
	// A search or album lookup is a few KB; cap it so an endless body from
	// the upstream (or anything between) can't be decoded into memory
	// without bound.
	lr := &io.LimitedReader{R: resp.Body, N: maxResponseBytes}
	if err := json.NewDecoder(lr).Decode(dst); err != nil {
		if lr.N <= 0 {
			return fmt.Errorf("audiodb: response exceeds %d bytes", maxResponseBytes)
		}
		return err
	}
	return nil
}

// refusesKey reports whether the body of a 404 is the one for a key that isn't accepted. For
// an artist or album that the service doesn't know, it answers 200, with an empty list.
func refusesKey(body io.Reader) bool {
	var answer struct{ Message string }
	err := json.NewDecoder(io.LimitReader(body, 1<<10)).Decode(&answer)
	return err == nil && strings.EqualFold(answer.Message, "not found")
}

// maxResponseBytes caps one decoded TheAudioDB response.
const maxResponseBytes = 8 << 20
