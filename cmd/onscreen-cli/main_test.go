package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testAccessToken = "v4.local.GENERAL-ACCESS-TOKEN"

// fakeServer answers the two calls `play` makes before it starts mpv: item
// detail (with a file-bound stream token, as items.go issues one) and the
// playback decision (direct play).
func fakeServer(t *testing.T, streamToken string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/playback-decision"):
			_, _ = io.WriteString(w, `{"data":{"decision":"direct_play"}}`)
		case strings.HasPrefix(r.URL.Path, "/api/v1/items/"):
			b, _ := json.Marshal(map[string]any{"data": map[string]any{
				"id": "11111111-1111-1111-1111-111111111111", "title": "Film",
				"files": []map[string]any{{"id": "22222222-2222-2222-2222-222222222222", "stream_token": streamToken}},
			}})
			_, _ = w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// signIn writes a CLI config for srv under a temporary home directory.
func signIn(t *testing.T, srv *httptest.Server) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg := config{Server: srv.URL, AccessToken: testAccessToken, RefreshToken: "rt", Username: "alice"}
	b, _ := json.Marshal(cfg)
	if err := os.MkdirAll(filepath.Join(home, ".onscreen"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".onscreen", "cli.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	runErr := fn()
	os.Stdout = old
	_ = w.Close()
	out, _ := io.ReadAll(r)
	return string(out), runErr
}

// The general 1 h bearer used to go on mpv's command line, readable by every
// local user (ps, /proc/<pid>/cmdline) and echoed by --print-url. Direct play
// now carries the file-bound stream token in the URL instead.
func TestPlay_DirectPlayKeepsBearerOffTheCommandLine(t *testing.T) {
	srv := fakeServer(t, "v4.local.FILE-BOUND+STREAM/TOKEN")
	signIn(t, srv)

	out, err := captureStdout(t, func() error {
		return cmdPlay([]string{"11111111-1111-1111-1111-111111111111", "--print-url"})
	})
	if err != nil {
		t.Fatalf("play: %v (output %q)", err, out)
	}
	if strings.Contains(out, testAccessToken) || strings.Contains(out, "Authorization") {
		t.Fatalf("the access token reached mpv's arguments:\n%s", out)
	}
	want := "/media/stream/22222222-2222-2222-2222-222222222222?token=v4.local.FILE-BOUND%2BSTREAM%2FTOKEN"
	if !strings.Contains(out, want) {
		t.Fatalf("output lacks the stream-token URL %q:\n%s", want, out)
	}
}

// A server that issues no stream token gets a clear error, not the old
// bearer-in-argv fallback.
func TestPlay_NoStreamTokenRefusesDirectPlay(t *testing.T) {
	srv := fakeServer(t, "")
	signIn(t, srv)

	out, err := captureStdout(t, func() error {
		return cmdPlay([]string{"11111111-1111-1111-1111-111111111111", "--print-url"})
	})
	if err == nil || !strings.Contains(err.Error(), "stream token") {
		t.Fatalf("err = %v, want a no-stream-token error", err)
	}
	if strings.Contains(out, testAccessToken) {
		t.Fatalf("the access token was printed:\n%s", out)
	}
}
