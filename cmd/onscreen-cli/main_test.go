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

// totpServer answers the two steps of a 2FA sign-in the way the server does:
// /auth/login owes a second factor, and /auth/totp/verify reads the challenge
// from login_challenge_token (internal/api/v1/totp.go Verify). verify is what
// the code step answers when the challenge matched.
func totpServer(t *testing.T, verify func(w http.ResponseWriter, code string)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/login":
			_, _ = io.WriteString(w, `{"data":{"totp_required":true,"login_challenge_token":"challenge-1"}}`)
		case "/api/v1/auth/totp/verify":
			var body struct {
				LoginChallengeToken string `json:"login_challenge_token"`
				Code                string `json:"code"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.LoginChallengeToken != "challenge-1" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"code":"UNAUTHORIZED","message":"invalid code"}}`)
				return
			}
			verify(w, body.Code)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// loginWithCode runs `onscreen-cli login` against srv with the credentials in
// the environment and code typed at the 2FA prompt.
func loginWithCode(t *testing.T, srv *httptest.Server, code string) (string, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ONSCREEN_USERNAME", "alice")
	t.Setenv("ONSCREEN_PASSWORD", "correct horse")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, code+"\n")
	_ = w.Close()
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; _ = r.Close() })
	return captureStdout(t, func() error { return cmdLogin([]string{srv.URL}) })
}

// The 2FA step posted {"challenge_token"}, a field the server never read, so
// every 2FA sign-in from the CLI failed with 401 whatever code was typed.
func TestLogin_TwoFactorSendsTheLoginChallengeToken(t *testing.T) {
	srv := totpServer(t, func(w http.ResponseWriter, code string) {
		if code != "123456" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"UNAUTHORIZED","message":"invalid code"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"access_token":"at-1","refresh_token":"rt-1"}}`)
	})
	out, err := loginWithCode(t, srv, "123456")
	if err != nil {
		t.Fatalf("login: %v (output %q)", err, out)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccessToken != "at-1" || cfg.RefreshToken != "rt-1" {
		t.Fatalf("saved tokens %q/%q, want at-1/rt-1", cfg.AccessToken, cfg.RefreshToken)
	}
}

// Past the daily 2FA cap the server refuses even the right code with 401
// TOTP_LOCKED; its message says to use a recovery code, and the CLI has to
// show it rather than a bare status.
func TestLogin_TwoFactorLockShowsTheServersMessage(t *testing.T) {
	const msg = "too many wrong codes today; sign in with a recovery code"
	srv := totpServer(t, func(w http.ResponseWriter, _ string) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"TOTP_LOCKED","message":"`+msg+`"}}`)
	})
	_, err := loginWithCode(t, srv, "123456")
	if err == nil || !strings.Contains(err.Error(), msg) {
		t.Fatalf("err = %v, want the server's TOTP_LOCKED message", err)
	}
	if _, cerr := loadConfig(); cerr == nil {
		t.Fatal("a refused sign-in saved a config")
	}
}
