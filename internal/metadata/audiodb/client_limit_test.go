package audiodb

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onscreen/onscreen/internal/metadata"
)

// service answers each request with the next of its answers, and with the last one from
// then on. It keeps when it was asked, and what.
type service struct {
	answers []answer
	asked   []time.Time
	paths   []string
}

type answer struct {
	status int
	body   string
	err    error
}

var found = answer{200, `{"artists":[{"strArtist":"Weezer"}],"album":[{"strAlbum":"Weezer"}]}`, nil}

func (s *service) RoundTrip(r *http.Request) (*http.Response, error) {
	a := s.answers[min(len(s.asked), len(s.answers)-1)]
	s.asked, s.paths = append(s.asked, time.Now()), append(s.paths, r.URL.Path)
	if a.err != nil {
		return nil, a.err
	}
	return &http.Response{StatusCode: a.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(a.body)), Request: r}, nil
}

func clientOf(s *service) *Client {
	c := New()
	c.http = &http.Client{Transport: s}
	return c
}

// The key of the free tier is part of the address. An old one gets no answer.
func TestKey(t *testing.T) {
	s := &service{answers: []answer{found}}
	c := clientOf(s)
	if _, err := c.SearchArtist(context.Background(), "Weezer"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SearchAlbums(context.Background(), "Weezer", "Weezer"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/api/v1/json/123/search.php", "/api/v1/json/123/searchalbum.php"}; !slices.Equal(s.paths, want) {
		t.Errorf("asked %q, want %q", s.paths, want)
	}
}

// The English texts have had two names. These are parts of answers from 29 December 2026.
func TestTexts(t *testing.T) {
	c := clientOf(&service{answers: []answer{
		{200, `{"artists":[{"idArtist":"112646","strArtist":"Weezer","strBiography":"Weezer is an American alternative rock band","strBiographyFR":"Weezer est un groupe"}]}`, nil},
		{200, `{"album":[{"idAlbum":"2109615","strAlbum":"Parachutes","intYearReleased":"2000","strDescription":"Parachutes is the debut album","strDescriptionFR":"Parachutes est le premier album"}]}`, nil},
	}})
	artist, err := c.SearchArtist(context.Background(), "Weezer")
	if err != nil || artist == nil || artist.Biography != "Weezer is an American alternative rock band" {
		t.Errorf("the artist: %+v, %v", artist, err)
	}
	albums, err := c.SearchAlbums(context.Background(), "Coldplay", "Parachutes")
	if err != nil || len(albums) != 1 || albums[0].Description != "Parachutes is the debut album" {
		t.Errorf("the album: %+v, %v", albums, err)
	}
}

// mostInAMinute is the most requests that were sent within any minute.
func (s *service) mostInAMinute() int {
	most := 0
	for i, first := range s.asked {
		n := 0
		for _, at := range s.asked[i:] {
			if at.Sub(first) < time.Minute {
				n++
			}
		}
		most = max(most, n)
	}
	return most
}

// The free tier allows 30 requests a minute.
func TestLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &service{answers: []answer{found}}
		c := clientOf(s)
		// A scan doesn't wait. What it can't ask right now, it leaves.
		answered := 0
		for range 100 {
			switch _, err := c.SearchArtist(context.Background(), "Weezer"); {
			case err == nil:
				answered++
			case !errors.Is(err, metadata.ErrBusy):
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if answered != 28 || len(s.asked) != 28 {
			t.Errorf("%d answers, %d requests, want 28", answered, len(s.asked))
		}
		// Others wait for their turn.
		start := time.Now()
		for range 200 {
			if _, err := c.SearchArtist(metadata.WithPatience(context.Background()), "Weezer"); err != nil {
				t.Fatal(err)
			}
		}
		if took := time.Since(start); took > 10*time.Minute {
			t.Errorf("two hundred requests took %v", took)
		}
		if n := s.mostInAMinute(); n > 28 {
			t.Errorf("%d requests within a minute", n)
		}
	})
}

// While a long task is running, there is a turn for a scan that finds a new album.
func TestLimit_LeavesSomeToAScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &service{answers: []answer{found}}
		c := clientOf(s)
		ctx, cancel := context.WithCancel(metadata.WithPatience(context.Background()))
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				if _, err := c.SearchArtist(ctx, "Weezer"); err != nil {
					return
				}
				time.Sleep(200 * time.Millisecond)
			}
		}()
		for range 5 {
			time.Sleep(9 * time.Minute)
			for i := range 4 {
				if _, err := c.SearchAlbums(context.Background(), "Weezer", "Weezer"); err != nil {
					t.Errorf("request %d of a scan: %v", i+1, err)
				}
			}
		}
		cancel()
		<-done
		if n := s.mostInAMinute(); n > 28 {
			t.Errorf("%d requests within a minute", n)
		}
		if len(s.asked) < 20*45 {
			t.Errorf("the task sent %d requests in 45 minutes", len(s.asked))
		}
	})
}

func TestRefused(t *testing.T) {
	refused := answer{404, `{"Message":"Not found"}`, nil}
	for _, tc := range []struct {
		name    string
		answers []answer
		patient bool
		want    error // nil: it gets an answer in the end
		asked   int
		pause   time.Duration // before the next request
		others  error         // what others get until then
	}{
		{"over the limit", []answer{{429, "", nil}, found}, false, metadata.ErrBusy, 1, limitPause, metadata.ErrBusy},
		{"over the limit, with patience", []answer{{429, "", nil}, found}, true, nil, 2, 0, nil},
		{"always over the limit, with patience", []answer{{429, "", nil}, {429, "", nil}, {429, "", nil}, found}, true, metadata.ErrBusy, 3, limitPause, metadata.ErrBusy},
		{"the key", []answer{refused, found}, false, metadata.ErrKeyRefused, 1, keyPause, metadata.ErrKeyRefused},
		{"the key, with patience", []answer{refused, found}, true, metadata.ErrKeyRefused, 1, keyPause, metadata.ErrKeyRefused},
		{"a page that isn't there", []answer{{404, "<html>Not found</html>", nil}, found}, true, errAny, 1, awayPause, metadata.ErrBusy},
		{"the service is away", []answer{{503, `{"Message":"Service temporarily unavailable"}`, nil}, found}, true, errAny, 1, awayPause, metadata.ErrBusy},
		{"the network is away", []answer{{err: errors.New("no such host")}, found}, false, errAny, 1, awayPause, metadata.ErrBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &service{answers: tc.answers}
				c := clientOf(s)
				ctx := context.Background()
				if tc.patient {
					ctx = metadata.WithPatience(ctx)
				}
				_, err := c.SearchArtist(ctx, "Weezer")
				if tc.want == errAny {
					if err == nil || errors.Is(err, metadata.ErrBusy) || errors.Is(err, metadata.ErrKeyRefused) {
						t.Errorf("got %v, want an error of its own", err)
					}
				} else if !errors.Is(err, tc.want) {
					t.Errorf("got %v, want %v", err, tc.want)
				}
				if len(s.asked) != tc.asked {
					t.Errorf("%d requests, want %d", len(s.asked), tc.asked)
				}
				if tc.pause == 0 {
					return
				}
				// Nothing is sent until then.
				time.Sleep(tc.pause - time.Second)
				if _, err = c.SearchAlbums(context.Background(), "Weezer", "Weezer"); !errors.Is(err, tc.others) {
					t.Errorf("another one got %v, want %v", err, tc.others)
				}
				if len(s.asked) != tc.asked {
					t.Errorf("it was asked again after %v", tc.pause-time.Second)
				}
				time.Sleep(time.Second)
				if _, err := c.SearchArtist(context.Background(), "Weezer"); err != nil {
					t.Errorf("after the pause: %v", err)
				}
			})
		})
	}
}

var errAny = errors.New("any error")

func TestPatienceEndsWithTheContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &service{answers: []answer{{429, "", nil}, found}}
		ctx, cancel := context.WithTimeout(metadata.WithPatience(context.Background()), 10*time.Second)
		defer cancel()
		start := time.Now()
		if _, err := clientOf(s).SearchArtist(ctx, "Weezer"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v, want the end of the context", err)
		}
		if took := time.Since(start); took != 10*time.Second {
			t.Errorf("it took %v", took)
		}
	})
}
