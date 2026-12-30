package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/scanner"
)

// pictureKeeper notes what an item gets.
type pictureKeeper struct {
	mockPosterPicker
	err      error
	url      string
	picture  []byte
	restored uuid.UUID
}

func (k *pictureKeeper) SetItemPoster(_ context.Context, _ uuid.UUID, url string) error {
	k.url = url
	return k.err
}
func (k *pictureKeeper) ChooseItemPoster(_ context.Context, _ uuid.UUID, picture []byte) error {
	k.picture = picture
	return k.err
}
func (k *pictureKeeper) PosterFromFiles(_ context.Context, item *media.Item) error {
	k.restored = item.ID
	return k.err
}

// posterRequest sends a request as an admin, or as somebody else, through the API's body limit.
func posterRequest(t *testing.T, h http.HandlerFunc, item uuid.UUID, admin bool, kind string, body []byte) (status int, code, message string) {
	t.Helper()
	req := withItemParam(httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), "id", item.String())
	req.Header.Set("Content-Type", kind)
	if req = nonAdminClaims(req); admin {
		req = adminClaims(req)
	}
	rec := httptest.NewRecorder()
	middleware.MaxBytesBody(1<<20)(h).ServeHTTP(rec, req)
	var answer struct {
		Error struct{ Code, Message string }
	}
	if rec.Code != http.StatusNoContent {
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatalf("status %d, %q: %v", rec.Code, rec.Body, err)
		}
	}
	return rec.Code, answer.Error.Code, answer.Error.Message
}

func TestApplyPoster_Upload(t *testing.T) {
	album := &media.Item{ID: uuid.New(), Type: "album", Title: "Blue Moves"}
	form := func(field string, data []byte) (kind string, body []byte) {
		var b bytes.Buffer
		w := multipart.NewWriter(&b)
		part, err := w.CreateFormFile(field, "cover.png")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(data)
		_ = w.Close()
		return w.FormDataContentType(), b.Bytes()
	}
	noise := make([]byte, 2<<20)
	for i := range noise {
		noise[i] = byte(rand.Uint32())
	}
	picture := pngBytes(t, 1200, 1200)
	pictureForm, inForm := form("poster", picture)
	otherForm, inOther := form("file", picture)
	noiseForm, inNoise := form("poster", noise)
	for _, tc := range []struct {
		name    string
		kind    string
		body    []byte
		status  int
		code    string
		message string // a part of it
	}{
		{"as the body", "image/png", picture, http.StatusNoContent, "", ""},
		{"in a form", pictureForm, inForm, http.StatusNoContent, "", ""},
		{"in a form, under another name", otherForm, inOther, http.StatusBadRequest, "BAD_REQUEST", `"poster"`},
		{"no picture", "image/png", []byte("<html>"), http.StatusBadRequest, "BAD_REQUEST", "isn't an image"},
		{"nothing", "image/jpeg", nil, http.StatusBadRequest, "BAD_REQUEST", "isn't an image"},
		{"too large", "image/png", noise, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "1 MB"},
		{"too large, in a form", noiseForm, inNoise, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "1 MB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keeper, caches := &pictureKeeper{}, &fakeItemCaches{}
			h := newItemHandler(&mockItemMedia{item: album}).WithPosterPicker(keeper).WithCacheInvalidator(caches)
			status, code, message := posterRequest(t, h.ApplyPoster, album.ID, true, tc.kind, tc.body)
			if status != tc.status || code != tc.code || !strings.Contains(message, tc.message) {
				t.Errorf("status %d, %s: %q", status, code, message)
			}
			if taken := status == http.StatusNoContent; !taken {
				if keeper.picture != nil || caches.calls != 0 {
					t.Error("the album has got something")
				}
			} else if cfg, kind, err := image.DecodeConfig(bytes.NewReader(keeper.picture)); err != nil || kind != "jpeg" || cfg.Width != 1000 || caches.calls != 1 {
				t.Errorf("the album has got a %s of %d pixels (%v), and the cached rows were dropped %d times", kind, cfg.Width, err, caches.calls)
			}
			if status, _, _ := posterRequest(t, h.ApplyPoster, album.ID, false, tc.kind, tc.body); status != http.StatusForbidden {
				t.Errorf("without being an admin: status %d", status)
			}
		})
	}
}

// Whoever pastes an address hears what is wrong with it.
func TestApplyPoster_Address(t *testing.T) {
	album := &media.Item{ID: uuid.New(), Type: "album", Title: "Blue Moves"}
	for _, tc := range []struct {
		name    string
		body    string
		err     error
		status  int
		message string
	}{
		{"a picture", `{"url":"https://pictures.test/1.jpg"}`, nil, http.StatusNoContent, ""},
		{"a web page", `{"url":"https://pictures.test/1"}`, errors.Join(errors.New("store poster"), artwork.ErrNotAPicture), http.StatusBadRequest, "not to a webpage"},
		{"a refusal", `{"url":"https://pictures.test/1.jpg"}`, &artwork.DownloadHTTPError{StatusCode: 403}, http.StatusBadRequest, "403"},
		{"nobody there", `{"url":"https://nobody.test/1.jpg"}`, &url.Error{Op: "Get", URL: "https://nobody.test/1.jpg", Err: errors.New("no such host")}, http.StatusBadRequest, "can't load anything"},
		{"a full disk", `{"url":"https://pictures.test/1.jpg"}`, errors.New("no space left on device"), http.StatusInternalServerError, ""},
		{"none", `{}`, nil, http.StatusBadRequest, "url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keeper, caches := &pictureKeeper{err: tc.err}, &fakeItemCaches{}
			h := newItemHandler(&mockItemMedia{item: album}).WithPosterPicker(keeper).WithCacheInvalidator(caches)
			status, _, message := posterRequest(t, h.ApplyPoster, album.ID, true, "application/json", []byte(tc.body))
			if status != tc.status || !strings.Contains(message, tc.message) || strings.Contains(message, "no such host") {
				t.Errorf("status %d: %q", status, message)
			}
			if (caches.calls == 1) != (status == http.StatusNoContent) || !strings.Contains(tc.body, `"`+keeper.url+`"`) && keeper.url != "" {
				t.Errorf("the cached rows were dropped %d times; loaded %q", caches.calls, keeper.url)
			}
		})
	}
}

func TestResetPoster(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		err     error
		status  int
		code    string
		message string
	}{
		{"an album", "album", nil, http.StatusNoContent, "", ""},
		{"an artist", "artist", nil, http.StatusNoContent, "", ""},
		{"an album without one", "album", scanner.ErrNoPictureInFiles, http.StatusConflict, "NO_PICTURE_IN_FILES", "songs"},
		{"an artist without one", "artist", scanner.ErrNoPictureInFiles, http.StatusConflict, "NO_PICTURE_IN_FILES", "artist.jpg"},
		{"a full disk", "album", errors.New("no space left on device"), http.StatusInternalServerError, "INTERNAL", ""},
		{"a film", "movie", nil, http.StatusBadRequest, "BAD_REQUEST", "only albums and artists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := &media.Item{ID: uuid.New(), Type: tc.kind, Title: "Blue Moves"}
			keeper, caches := &pictureKeeper{err: tc.err}, &fakeItemCaches{}
			h := newItemHandler(&mockItemMedia{item: item}).WithFilePictures(keeper).WithCacheInvalidator(caches)
			if status, _, _ := posterRequest(t, h.ResetPoster, item.ID, false, "", nil); status != http.StatusForbidden || keeper.restored != uuid.Nil {
				t.Fatalf("without being an admin: status %d, and it was done for %s", status, keeper.restored)
			}
			status, code, message := posterRequest(t, h.ResetPoster, item.ID, true, "", nil)
			if status != tc.status || code != tc.code || !strings.Contains(message, tc.message) {
				t.Errorf("status %d, %s: %q", status, code, message)
			}
			if asked := keeper.restored == item.ID; asked != (tc.kind != "movie") || (caches.calls == 1) != (status == http.StatusNoContent) {
				t.Errorf("asked the scanner: %v; the cached rows were dropped %d times", asked, caches.calls)
			}
		})
	}
	gone := newItemHandler(&mockItemMedia{itemErr: media.ErrNotFound}).WithFilePictures(&pictureKeeper{}).WithPosterPicker(&pictureKeeper{})
	for name, handler := range map[string]http.HandlerFunc{"reset": gone.ResetPoster, "apply": gone.ApplyPoster} {
		if status, _, _ := posterRequest(t, handler, uuid.New(), true, "image/png", pngBytes(t, 4, 4)); status != http.StatusNotFound {
			t.Errorf("%s an item that isn't there: status %d", name, status)
		}
	}
}
