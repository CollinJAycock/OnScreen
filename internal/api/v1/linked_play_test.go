package v1

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

func TestFailRemote(t *testing.T) {
	for want, err := range map[string]error{
		"503 LINK_OFFLINE":     fmt.Errorf("%w: gone", mediastore.ErrOffline),
		"429 LINK_BUSY":        &mediastore.RefusedError{Reason: mediastore.RefusedStreams},
		"403 PLAYBACK_STOPPED": fmt.Errorf("open: %w", &mediastore.RefusedError{Reason: mediastore.RefusedStopped}),
		"422 SOURCE_MISSING":   uncheckedSource(mediastore.ErrNotFound),
	} {
		rec := httptest.NewRecorder()
		failRemote(rec, httptest.NewRequest(http.MethodGet, "/", nil), slog.Default(), &media.File{}, err)
		code := strings.Fields(want)
		if fmt.Sprint(rec.Code) != code[0] || !strings.Contains(rec.Body.String(), `"`+code[1]+`"`) {
			t.Errorf("%v: %d %s, want %s", err, rec.Code, rec.Body, want)
		}
	}
	rec := httptest.NewRecorder()
	failRemote(rec, httptest.NewRequest(http.MethodGet, "/", nil), slog.Default(), &media.File{}, errors.New("anything else"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("anything else: %d", rec.Code)
	}
}

// Whatever another server sends, a browser never gets it as something that it would run.
func TestRemoteType(t *testing.T) {
	video := "h264"
	for container, want := range map[string]string{"matroska,webm": "video/x-matroska", "mov,mp4,m4a,3gp,3g2,mj2": "video/mp4", "text/html": "application/octet-stream", "": "application/octet-stream", "svg": "application/octet-stream"} {
		if got := remoteType(&media.File{Container: &container, VideoCodec: &video}); got != want {
			t.Errorf("%q: %s, want %s", container, got, want)
		}
	}
	m4a := "mov,mp4,m4a,3gp,3g2,mj2"
	if got := remoteType(&media.File{Container: &m4a}); got != "audio/mp4" {
		t.Errorf("music in an MP4: %s", got)
	}
	if got := remoteType(&media.File{}); got != "application/octet-stream" {
		t.Errorf("nothing known: %s", got)
	}
}
